package bridge

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
)

type emptyFS struct{}

func (emptyFS) Open(string) (fs.File, error) { return nil, fs.ErrNotExist }

// HubProxy serves the standalone mobile UI, the /_mobile/* local bridge API, and
// transparently proxies /api/*, /health and /proxy/* to the configured Hub.
// Everything is same-origin from the WebView's point of view.
type HubProxy struct {
	bridge   *Bridge
	staticFS fs.FS
}

// NewHubProxy creates the unified handler.
func NewHubProxy(b *Bridge, staticFS fs.FS) *HubProxy {
	if staticFS == nil {
		staticFS = emptyFS{}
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
	case r.URL.Path == "/_mobile/foreground":
		if r.Method != http.MethodPost {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		p.bridge.OnAppForeground()
		writeJSONResp(w, http.StatusOK, p.bridge.Status(r.Context()))
	case r.URL.Path == "/_mobile/network/check":
		if r.Method != http.MethodPost {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		var req struct {
			Probe bool `json:"probe"`
		}
		if err := decodeOptionalJSON(r, &req); err != nil {
			writeErrResp(w, http.StatusBadRequest, err.Error(), "invalid_json")
			return
		}
		st, err := p.bridge.CheckNetworkPermission(r.Context(), req.Probe)
		if err != nil {
			writeErrResp(w, http.StatusInternalServerError, err.Error(), "network_check_failed")
			return
		}
		cfg := p.bridge.Config()
		if st.Status == "ok" && strings.TrimSpace(cfg.HubURL) != "" && !p.bridge.isEventConnected() {
			p.bridge.notifyEventLoop()
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"network_permission": st})
	case r.URL.Path == "/_mobile/network/open-settings":
		if r.Method != http.MethodPost {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		if err := p.bridge.OpenAppSettings(r.Context()); err != nil {
			writeErrResp(w, http.StatusInternalServerError, err.Error(), "open_settings_failed")
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
	case r.URL.Path == "/_mobile/keepalive/battery-opt":
		if r.Method != http.MethodPost {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		supported, err := p.bridge.RequestIgnoreBatteryOptimizations(r.Context())
		if err != nil {
			writeErrResp(w, http.StatusInternalServerError, err.Error(), "battery_opt_failed")
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "supported": supported})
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
	case r.URL.Path == "/_mobile/permission":
		if r.Method != http.MethodPost {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		perm, err := p.bridge.RequestPermission(r.Context())
		if err != nil {
			writeErrResp(w, http.StatusInternalServerError, err.Error(), "permission_failed")
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"status": perm})
	case r.URL.Path == "/_mobile/local/albums":
		if r.Method != http.MethodGet {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		resp, err := p.bridge.ListLocalAlbums(r.Context())
		if err != nil {
			writeErrResp(w, http.StatusInternalServerError, err.Error(), "albums_failed")
			return
		}
		writeJSONResp(w, http.StatusOK, resp)
	case r.URL.Path == "/_mobile/local/assets":
		if r.Method != http.MethodGet {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		q := r.URL.Query()
		album := q.Get("album")
		allParam := q.Get("all")
		allAlbums := allParam == "1" || allParam == "true" || (!q.Has("album") && allParam == "")
		offset, _ := strconv.Atoi(q.Get("offset"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		resp, err := p.bridge.ListLocalAssets(r.Context(), album, allAlbums, offset, limit)
		if err != nil {
			writeErrResp(w, http.StatusInternalServerError, err.Error(), "assets_failed")
			return
		}
		writeJSONResp(w, http.StatusOK, resp)
	case r.URL.Path == "/_mobile/local/thumb":
		if r.Method != http.MethodGet {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		q := r.URL.Query()
		id := q.Get("id")
		if strings.TrimSpace(id) == "" {
			writeErrResp(w, http.StatusBadRequest, "missing id parameter", "invalid_argument")
			return
		}
		width, _ := strconv.Atoi(q.Get("w"))
		data, err := p.bridge.GetLocalThumb(r.Context(), id, q.Get("type"), width)
		if err != nil {
			writeErrResp(w, http.StatusNotFound, err.Error(), "thumb_failed")
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "private, max-age=3600")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	case r.URL.Path == "/_mobile/local/media-endpoint":
		if r.Method != http.MethodGet {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		if _, ok := p.bridge.lib.(MediaStreamProvider); !ok {
			writeJSONResp(w, http.StatusOK, map[string]any{"ok": false})
			return
		}
		ep, err := p.bridge.ensureMediaServer(r.Context())
		if err != nil {
			writeErrResp(w, http.StatusBadGateway, err.Error(), "media_server_failed")
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{
			"ok": true, "base_url": ep.BaseURL, "token": ep.Token,
		})
	case r.URL.Path == "/_mobile/local/media":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		q := r.URL.Query()
		id := strings.TrimSpace(q.Get("id"))
		if id == "" {
			writeErrResp(w, http.StatusBadRequest, "missing id parameter", "invalid_argument")
			return
		}
		if _, ok := p.bridge.lib.(MediaStreamProvider); !ok {
			data, err := p.bridge.GetLocalThumb(r.Context(), id, q.Get("type"), 720)
			if err != nil {
				writeErrResp(w, http.StatusNotFound, err.Error(), "thumb_failed")
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Cache-Control", "private, max-age=3600")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(data)
			}
			return
		}
		ep, err := p.bridge.ensureMediaServer(r.Context())
		if err != nil {
			writeErrResp(w, http.StatusBadGateway, err.Error(), "media_server_failed")
			return
		}
		target := strings.TrimRight(ep.BaseURL, "/") + "/media?localId=" + url.QueryEscape(id)
		upReq, err := http.NewRequestWithContext(r.Context(), r.Method, target, nil)
		if err != nil {
			writeErrResp(w, http.StatusBadGateway, err.Error(), "media_request_failed")
			return
		}
		upReq.Header.Set("X-Stream-Token", ep.Token)
		if rg := r.Header.Get("Range"); rg != "" {
			upReq.Header.Set("Range", rg)
		}
		resp, err := loopbackStreamClient.Do(upReq)
		if err != nil {
			writeErrResp(w, http.StatusBadGateway, err.Error(), "media_stream_failed")
			return
		}
		defer resp.Body.Close()
		for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges"} {
			if v := resp.Header.Get(h); v != "" {
				w.Header().Set(h, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, resp.Body)
		}
	case r.URL.Path == "/_mobile/qr/decode":
		if r.Method != http.MethodPost {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		imgBytes, err := readUploadedImage(r)
		if err != nil {
			writeErrResp(w, http.StatusBadRequest, err.Error(), "invalid_image")
			return
		}
		info, found, err := DecodePairingQR(imgBytes)
		if err != nil {
			writeErrResp(w, http.StatusBadRequest, err.Error(), "invalid_qr")
			return
		}
		if !found {
			writeJSONResp(w, http.StatusOK, map[string]any{"ok": false, "found": false})
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{
			"ok":         true,
			"found":      true,
			"hub_url":    info.HubURL,
			"auth_token": info.AuthToken,
			"raw":        info.Raw,
		})
	case r.URL.Path == "/_mobile/pair/parse":
		if r.Method != http.MethodPost {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		var req struct {
			Text string `json:"text"`
		}
		if err := decodeOptionalJSON(r, &req); err != nil {
			writeErrResp(w, http.StatusBadRequest, err.Error(), "invalid_json")
			return
		}
		info, err := ParsePairingPayload(req.Text)
		if err != nil {
			writeErrResp(w, http.StatusBadRequest, err.Error(), "invalid_pairing_payload")
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{
			"ok":         true,
			"found":      true,
			"hub_url":    info.HubURL,
			"auth_token": info.AuthToken,
			"raw":        info.Raw,
		})
	case r.URL.Path == "/_mobile/sync/start":
		if r.Method != http.MethodPost {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		var req struct {
			SinceDays *int     `json:"since_days"`
			Albums    []string `json:"albums"`
		}
		if err := decodeOptionalJSON(r, &req); err != nil {
			writeErrResp(w, http.StatusBadRequest, err.Error(), "invalid_json")
			return
		}
		st, err := p.bridge.StartSync(SyncOptions{SinceDays: req.SinceDays, Albums: req.Albums})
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
	case r.URL.Path == "/_mobile/deletes/cancel":
		if r.Method != http.MethodPost {
			writeErrResp(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
			return
		}
		var payload struct {
			IntentID int64 `json:"intent_id"`
		}
		bodyErr := decodeOptionalJSON(r, &payload)
		intentID := payload.IntentID
		if intentID <= 0 {
			if raw := strings.TrimSpace(r.URL.Query().Get("intent_id")); raw != "" {
				if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
					intentID = n
				}
			}
		}
		if intentID <= 0 {
			if bodyErr != nil {
				writeErrResp(w, http.StatusBadRequest, bodyErr.Error(), "invalid_json")
				return
			}
			writeErrResp(w, http.StatusBadRequest, "missing or invalid intent_id", "invalid_argument")
			return
		}
		res, err := p.bridge.CancelPendingDelete(r.Context(), intentID)
		if err != nil {
			if he, ok := errors.AsType[*hubHTTPError](err); ok {
				switch he.Status {
				case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusBadGateway:
					typ := he.Type
					if typ == "" {
						typ = "hub_error"
					}
					writeErrResp(w, he.Status, he.Message, typ)
					return
				}
			}
			writeErrResp(w, http.StatusBadGateway, err.Error(), "hub_error")
			return
		}
		writeJSONResp(w, http.StatusOK, res)
	default:
		writeErrResp(w, http.StatusNotFound, "not found", "not_found")
	}
}

const (
	maxUploadedImageBytes    = 4 << 20
	maxJSONUploadRequestSize = 6 << 20
)

func readUploadedImage(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, errors.New("empty request body")
	}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(maxUploadedImageBytes); err != nil {
			return nil, err
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			return nil, err
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, maxUploadedImageBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) == 0 {
			return nil, errors.New("empty image file")
		}
		if len(data) > maxUploadedImageBytes {
			return nil, fmt.Errorf("image too large: exceeds %d bytes limit", maxUploadedImageBytes)
		}
		return data, nil
	}
	if strings.HasPrefix(ct, "application/json") {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxJSONUploadRequestSize))
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(body)) == 0 {
			return nil, errors.New("empty image body")
		}
		var payload struct {
			ImageBase64 string `json:"image_base64"`
			MimeType    string `json:"mime_type"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, err
		}
		raw := strings.TrimSpace(payload.ImageBase64)
		if strings.HasPrefix(strings.ToLower(raw), "data:") {
			if idx := strings.Index(raw, ","); idx >= 0 {
				raw = raw[idx+1:]
			}
		}
		// Tolerate whitespace/newlines inside base64 payloads.
		raw = strings.Join(strings.Fields(raw), "")
		if raw == "" {
			return nil, errors.New("empty image body")
		}
		data, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			data, err = base64.RawStdEncoding.DecodeString(raw)
		}
		if err != nil {
			return nil, errors.New("invalid base64 image data")
		}
		if len(data) == 0 {
			return nil, errors.New("empty image body")
		}
		if len(data) > maxUploadedImageBytes {
			return nil, fmt.Errorf("image too large: %d bytes exceeds %d bytes limit", len(data), maxUploadedImageBytes)
		}
		return data, nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxUploadedImageBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("empty image body")
	}
	if len(data) > maxUploadedImageBytes {
		return nil, fmt.Errorf("image too large: exceeds %d bytes limit", maxUploadedImageBytes)
	}
	return data, nil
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
		msg := "Hub 请求失败: " + err.Error()
		if hint := p.bridge.NetworkPermissionErrorHint(r.Context(), err); hint != "" {
			msg += "；" + hint
		}
		writeErrResp(w, http.StatusBadGateway, msg, "upstream_error")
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
		for part := range strings.SplitSeq(v, ",") {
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
