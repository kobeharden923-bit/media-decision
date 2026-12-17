package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"media-decision/internal/decision"
	"media-decision/internal/protocol"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/skip2/go-qrcode"
)

func lanURLs(r *http.Request) []string {
	port := "8787"
	host := r.Host
	if h, p, err := net.SplitHostPort(host); err == nil {
		_ = h
		if p != "" {
			port = p
		}
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return []string{}
	}
	seen := map[string]bool{}
	out := []string{}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() {
				continue
			}
			v4 := ip.To4()
			if v4 == nil || v4.IsLinkLocalUnicast() {
				continue
			}
			ipStr := v4.String()
			if seen[ipStr] {
				continue
			}
			seen[ipStr] = true
			out = append(out, "http://"+net.JoinHostPort(ipStr, port))
		}
	}
	sort.Strings(out)
	return out
}

func (s *Server) settingsResponse(r *http.Request, cfg protocol.Settings) map[string]any {
	raw, _ := json.Marshal(cfg)
	m := map[string]any{}
	_ = json.Unmarshal(raw, &m)
	m["lan_urls"] = lanURLs(r)
	return m
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.Store.GetSettings(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.settingsResponse(r, cfg))
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.Store.GetSettings(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if err := decodeJSON(r, &cfg); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	if err := s.Store.SaveSettings(r.Context(), cfg); err != nil {
		writeStoreError(w, err)
		return
	}
	if s.Previewer != nil && cfg.PreviewCacheMaxMB > 0 {
		s.Previewer.MaxMB = cfg.PreviewCacheMaxMB
	}
	if fresh, err := s.Store.GetSettings(r.Context()); err == nil {
		cfg = fresh
	}
	writeJSON(w, http.StatusOK, s.settingsResponse(r, cfg))
}

func (s *Server) handlePairingQR(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.Store.GetSettings(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	hubURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if hubURL == "" {
		urls := lanURLs(r)
		if len(urls) > 0 {
			hubURL = urls[0]
		} else if host := strings.TrimSpace(r.Host); host != "" {
			hubURL = "http://" + host
		} else {
			writeError(w, http.StatusBadRequest, "missing hub url", "invalid_argument")
			return
		}
	}
	parsed, err := url.Parse(hubURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || strings.TrimSpace(parsed.Host) == "" {
		writeError(w, http.StatusBadRequest, "invalid hub url scheme or host", "invalid_argument")
		return
	}
	uri := protocol.BuildPairingURI(hubURL, cfg.AuthToken)
	pngBytes, err := qrcode.Encode(uri, qrcode.Medium, 280)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), "qr_encode_failed")
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pngBytes)
}

func (s *Server) handleTestDecision(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Protocol string `json:"protocol"`
		Endpoint string `json:"endpoint"`
		Model    string `json:"model"`
		APIKey   string `json:"api_key"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	cfg, err := s.Store.GetSettings(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	proto := strings.TrimSpace(req.Protocol)
	if proto == "" {
		proto = cfg.Protocol
	}
	endpoint := strings.TrimSpace(req.Endpoint)
	if endpoint == "" {
		endpoint = cfg.Endpoint
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = cfg.Model
	}
	key := strings.TrimSpace(req.APIKey)
	if key == "" {
		key = cfg.APIKey
	}
	if endpoint == "" {
		writeError(w, http.StatusBadRequest, "endpoint is required", "invalid_argument")
		return
	}
	url := decision.ResolveEndpoint(endpoint, proto)
	client := s.client()
	if proto == protocol.ProtocolNativeDecision {
		payload, _ := json.Marshal(map[string]any{
			"model": model,
			"state": "连接测试",
			"questions": map[string]any{
				"connection_ok": map[string]any{"type": "noul", "instructions": "这是连接测试，请回答 true。"},
			},
		})
		httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, url, bytes.NewReader(payload))
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
			return
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if key != "" {
			httpReq.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := client.Do(httpReq)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error(), "upstream_error")
			return
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			writeError(w, http.StatusBadGateway, "HTTP "+strconv.Itoa(resp.StatusCode)+": "+strings.TrimSpace(string(body)), "upstream_error")
			return
		}
		var data struct {
			Model   string         `json:"model"`
			Answers map[string]any `json:"answers"`
			Usage   struct {
				Output     int `json:"output_tokens"`
				Completion int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(body, &data); err != nil {
			writeError(w, http.StatusBadGateway, err.Error(), "upstream_error")
			return
		}
		if data.Answers == nil {
			writeError(w, http.StatusBadGateway, "响应中缺少 answers 字段（请确认协议为 mlx-serve Native Decision API）", "upstream_error")
			return
		}
		tokens := data.Usage.Output
		if tokens == 0 {
			tokens = data.Usage.Completion
		}
		usedModel := data.Model
		if usedModel == "" {
			usedModel = model
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "protocol": proto, "endpoint": url, "status": resp.StatusCode,
			"model": usedModel, "output_tokens": tokens, "answers": data.Answers,
		})
		return
	}
	// OpenAI-compatible protocol: lightweight OPTIONS probe with GET fallback.
	probe := func(method string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(r.Context(), method, url, nil)
		if err != nil {
			return nil, err
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		return client.Do(req)
	}
	resp, err := probe(http.MethodOptions)
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp != nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		resp, err = probe(http.MethodGet)
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error(), "upstream_error")
		return
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = errors.New("upstream error").Error()
		}
		writeError(w, http.StatusBadGateway, "HTTP "+strconv.Itoa(resp.StatusCode)+": "+msg, "upstream_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "protocol": proto, "endpoint": url, "status": resp.StatusCode, "model": model,
	})
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/proxy")
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(path, "/v1/") {
		writeError(w, http.StatusForbidden, "proxy only forwards /v1/* paths", "permission_error")
		return
	}
	target := strings.TrimRight(s.MagpieBase, "/") + path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_request")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error(), "upstream_error")
		return
	}
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	req.Header.Set("Content-Type", ct)
	accept := r.Header.Get("Accept")
	if accept == "" {
		accept = "application/json"
	}
	req.Header.Set("Accept", accept)
	if auth := r.Header.Get("Authorization"); auth != "" {
		req.Header.Set("Authorization", auth)
	} else if xapi := r.Header.Get("X-Api-Key"); xapi != "" {
		req.Header.Set("x-api-key", xapi)
	} else if s.MagpieToken != "" {
		req.Header.Set("Authorization", "Bearer "+s.MagpieToken)
	}
	for _, k := range []string{"X-Magpie-Model", "X-Magpie-Provider"} {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := s.client().Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "无法连接 magpie ("+s.MagpieBase+"): "+err.Error(), "upstream_error")
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error(), "upstream_error")
		return
	}
	respCT := resp.Header.Get("Content-Type")
	if respCT == "" {
		respCT = "application/json; charset=utf-8"
	}
	w.Header().Set("Content-Type", respCT)
	for _, k := range []string{"X-Magpie-Model", "X-Magpie-Provider"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}
