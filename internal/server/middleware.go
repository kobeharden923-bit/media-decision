package server

import (
	"crypto/subtle"
	"net"
	"net/http"
	"strings"
)

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Api-Key")
		h.Set("Access-Control-Max-Age", "600")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if s.authRequired(r) {
			if !s.authorized(r) {
				writeError(w, http.StatusUnauthorized, "unauthorized", "unauthorized")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authRequired(r *http.Request) bool {
	p := r.URL.Path
	if !(strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/proxy/") || p == "/proxy") {
		return false
	}
	// /health is not under /api, but keep explicit exemption anyway.
	if p == "/health" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	host = strings.Trim(host, "[]")
	loopback := host == "127.0.0.1" || host == "::1" || host == "localhost"
	if loopback && !s.RequireAuthOnLocalhost {
		return false
	}
	return true
}

func (s *Server) authorized(r *http.Request) bool {
	token, ok, err := s.Store.GetSetting(r.Context(), "auth_token")
	if err != nil || !ok || token == "" {
		return false
	}
	provided := ""
	if auth := r.Header.Get("Authorization"); auth != "" {
		parts := strings.SplitN(auth, " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			provided = strings.TrimSpace(parts[1])
		}
	}
	if provided == "" {
		provided = r.URL.Query().Get("token")
	}
	if provided == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(token)) == 1
}
