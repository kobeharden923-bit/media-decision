package bridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"media-decision/web"
)

// HubProxy serves the Phase 1 frontend, the /_mobile/* local bridge API, and
// transparently proxies /api/*, /health and /proxy/* to the configured Hub.
// Everything is same-origin from the WebView's point of view.
type HubProxy struct {
	bridge   *Bridge
	staticFS fs.FS
}

// NewHubProxy creates the unified handler. If staticFS is nil, web.StaticFS()
// is used.
func NewHubProxy(b *Bridge, staticFS fs.FS) *HubProxy {
	if staticFS == nil {
		staticFS = web.StaticFS()
	}
	return &HubProxy{bridge: b, staticFS: staticFS}
}

var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

func writeJSONResp(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErrResp(w http.ResponseWriter, code int, message, typ string) {
	if typ == "" {
		typ = "error"
	}
	writeJSONResp(w, code, map[string]any{"error": map[string]string{"message": message, "type": typ}})
}

func decodeOptionalJSON(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// ServeHTTP routes requests.
func (p *HubProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if strings.HasPrefix(path, "/_mobile/") || path == "/_mobile" {
		p.serveMobile(w, r)
		return
	}
	if path == "/health" || strings.HasPrefix(path, "/api/") || path == "/proxy" || strings.HasPrefix(path, "/proxy/") {
		p.proxy(w, r)
		return
	}
	p.serveStatic(w, r)
}

func (p *HubProxy) serveMobile(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/_mobile/status":
		if r.Method != http.MethodGet {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		writeJSONResp(w, http.StatusOK, p.bridge.Status(r.Context()))
	case r.URL.Path == "/_mobile/config":
		if r.Method != http.MethodPut {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		var patch ConfigPatch
		if err := decodeOptionalJSON(r, &patch); err != nil {
			writeErrResp(w, http.StatusBadRequest, err.Error(), "invalid_json")
			return
		}
		if _, err := p.bridge.UpdateConfig(patch); err != nil {
			writeErrResp(w, http.StatusInternalServerError, err.Error(), "config_save_failed")
			return
		}
		writeJSONResp(w, http.StatusOK, p.bridge.Status(r.Context()))
	case r.URL.Path == "/_mobile/test-hub":
		if r.Method != http.MethodPost {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		var patch ConfigPatch
		if err := decodeOptionalJSON(r, &patch); err != nil {
			writeErrResp(w, http.StatusBadRequest, err.Error(), "invalid_json")
			return
		}
		res, err := p.bridge.TestHub(r.Context(), &patch)
		if err != nil {
			writeJSONResp(w, http.StatusBadGateway, map[string]any{
				"ok": false, "error": map[string]string{"message": err.Error(), "type": "hub_unreachable"},
			})
			return
		}
		writeJSONResp(w, http.StatusOK, res)
	case r.URL.Path == "/_mobile/sync/start":
		if r.Method != http.MethodPost {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		var req struct {
			SinceDays *int `json:"since_days"`
		}
		if err := decodeOptionalJSON(r, &req); err != nil {
			writeErrResp(w, http.StatusBadRequest, err.Error(), "invalid_json")
			return
		}
		st, err := p.bridge.StartSync(SyncOptions{SinceDays: req.SinceDays})
		if err != nil {
			if errors.Is(err, ErrSyncRunning) {
				writeJSONResp(w, http.StatusConflict, map[string]any{
					"error": map[string]string{"message": err.Error(), "type": "sync_running"},
					"sync":  st,
				})
				return
			}
			writeErrResp(w, http.StatusInternalServerError, err.Error(), "sync_start_failed")
			return
		}
		writeJSONResp(w, http.StatusOK, st)
	case r.URL.Path == "/_mobile/sync/cancel":
		if r.Method != http.MethodPost {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		writeJSONResp(w, http.StatusOK, p.bridge.CancelSync())
	case r.URL.Path == "/_mobile/deletes/pending":
		if r.Method != http.MethodGet {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		pending, err := p.bridge.GetPendingDeletes(r.Context())
		if err != nil {
			writeErrResp(w, http.StatusBadGateway, err.Error(), "hub_error")
			return
		}
		writeJSONResp(w, http.StatusOK, pending)
	case r.URL.Path == "/_mobile/deletes/execute":
		if r.Method != http.MethodPost {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		res, err := p.bridge.ExecutePendingDeletes(r.Context())
		if err != nil {
			writeErrResp(w, http.StatusBadGateway, err.Error(), "hub_error")
			return
		}
		writeJSONResp(w, http.StatusOK, res)
	default:
		writeErrResp(w, http.StatusNotFound, "not found", "not_found")
	}
}

func (p *HubProxy) proxy(w http.ResponseWriter, r *http.Request) {
	cfg := p.bridge.cfgStore.Get()
	base := strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
	if base == "" {
		writeErrResp(w, http.StatusBadGateway, "尚未配置 Hub 地址", "hub_not_configured")
		return
	}
	target := base + r.URL.RequestURI()
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
	if err != nil {
		writeErrResp(w, http.StatusBadGateway, err.Error(), "proxy_build_failed")
		return
	}
	copyRequestHeaders(req.Header, r.Header)
	if r.ContentLength >= 0 && r.Body != nil && r.ContentLength > 0 {
		req.ContentLength = r.ContentLength
	}
	if cfg.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	} else if r.Header.Get("Authorization") != "" {
		req.Header.Set("Authorization", r.Header.Get("Authorization"))
	}
	resp, err := p.bridge.proxyHTTPClient().Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		writeErrResp(w, http.StatusBadGateway, "Hub 请求失败: "+err.Error(), "upstream_error")
		return
	}
	defer resp.Body.Close()
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	flusher, canFlush := w.(http.Flusher)
	if r.URL.Path == "/api/v1/events" {
		if canFlush {
			flusher.Flush()
		}
		buf := make([]byte, 4096)
		for {
			n, er := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return
				}
				if canFlush {
					flusher.Flush()
				}
			}
			if er != nil {
				return
			}
		}
	}
	flusher, _ = w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, er := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil && resp.ContentLength < 0 {
				flusher.Flush()
			}
		}
		if er != nil {
			return
		}
	}
}

func copyRequestHeaders(dst, src http.Header) {
	connection := src.Values("Connection")
	for k, vals := range src {
		if hopByHopHeaders[http.CanonicalHeaderKey(k)] || headerListed(k, connection) {
			continue
		}
		if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func copyResponseHeaders(dst, src http.Header) {
	connection := src.Values("Connection")
	for k, vals := range src {
		if hopByHopHeaders[http.CanonicalHeaderKey(k)] || headerListed(k, connection) {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func headerListed(key string, list []string) bool {
	for _, v := range list {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), key) {
				return true
			}
		}
	}
	return false
}

func (p *HubProxy) serveStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
		return
	}
	path := r.URL.Path
	if path == "/" {
		path = "/index.html"
	}
	clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(path)), "/")
	if clean == "" || strings.HasPrefix(clean, "..") || clean == "." {
		writeErrResp(w, http.StatusNotFound, "not found", "not_found")
		return
	}
	data, err := fs.ReadFile(p.staticFS, clean)
	if err != nil {
		if clean == "index.html" {
			writeErrResp(w, http.StatusInternalServerError, "embedded frontend unavailable", "internal_error")
			return
		}
		writeErrResp(w, http.StatusNotFound, "not found", "not_found")
		return
	}
	ctype := mime.TypeByExtension(filepath.Ext(clean))
	if ctype == "" {
		if strings.HasSuffix(clean, ".html") {
			ctype = "text/html; charset=utf-8"
		} else {
			ctype = "application/octet-stream"
		}
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}
