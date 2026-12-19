package server

import (
	"encoding/json"
	"media-decision/internal/decision"
	"media-decision/internal/protocol"
	"net/http"
	"strings"
)

func (s *Server) handleListRuleSets(w http.ResponseWriter, r *http.Request) {
	list, err := s.Store.ListRuleSets(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if list == nil {
		list = []protocol.RuleSet{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleCreateRuleSet(w http.ResponseWriter, r *http.Request) {
	var rs protocol.RuleSet
	if err := decodeJSON(r, &rs); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	if err := s.Store.CreateRuleSet(r.Context(), &rs); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, rs)
}

func (s *Server) handleGetRuleSet(w http.ResponseWriter, r *http.Request) {
	rs, err := s.Store.GetRuleSet(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rs)
}

func (s *Server) handleUpdateRuleSet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rs, err := s.Store.GetRuleSet(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if rs.IsBuiltin {
		writeError(w, http.StatusConflict, "内置模板不可修改，请修改当前筛选规则或另存为新模板", "conflict")
		return
	}
	if err := decodeJSON(r, rs); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	rs.ID = id
	if err := s.Store.UpdateRuleSet(r.Context(), rs); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rs)
}

func (s *Server) handleDeleteRuleSet(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteRuleSet(r.Context(), r.PathValue("id")); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleGenerateRuleSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Brief    string `json:"brief"`
		Endpoint string `json:"endpoint"`
		Model    string `json:"model"`
		APIKey   string `json:"api_key"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	req.Brief = strings.TrimSpace(req.Brief)
	if req.Brief == "" {
		writeError(w, http.StatusBadRequest, "brief is required", "invalid_argument")
		return
	}
	cfg, err := s.Store.GetSettings(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	endpoint := strings.TrimSpace(req.Endpoint)
	if endpoint == "" {
		endpoint = strings.TrimSpace(cfg.GeneratorEndpoint)
	}
	if endpoint == "" {
		endpoint = strings.TrimRight(s.MagpieBase, "/") + "/v1/chat/completions"
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(cfg.GeneratorModel)
	}
	key := strings.TrimSpace(req.APIKey)
	if key == "" {
		key = strings.TrimSpace(cfg.GeneratorAPIKey)
	}
	if key == "" && (strings.TrimSpace(cfg.GeneratorEndpoint) == "" || strings.Contains(endpoint, "/proxy/") || strings.Contains(endpoint, ":8787")) {
		key = s.MagpieToken
	}
	if endpoint == "" {
		writeError(w, http.StatusBadRequest, "generator endpoint is not configured", "invalid_argument")
		return
	}
	checks, raw, err := decision.RequestGenerateChecks(r.Context(), s.client(), endpoint, model, key, req.Brief)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error(), "generation_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"checks": checks, "raw_response": raw})
}

func (s *Server) handleRerouteRuleSet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rs, err := s.Store.GetRuleSet(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if rs.IsBuiltin {
		writeError(w, http.StatusConflict, "内置模板不可修改，请修改当前筛选规则或另存为新模板", "conflict")
		return
	}
	oldSig := rs.Signature
	var req struct {
		KeepThreshold    *int `json:"keep_threshold"`
		RejectThreshold  *int `json:"reject_threshold"`
		ExcludeThreshold *int `json:"exclude_threshold"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	changed := false
	if req.KeepThreshold != nil {
		rs.KeepThreshold = *req.KeepThreshold
		changed = true
	}
	if req.RejectThreshold != nil {
		rs.RejectThreshold = *req.RejectThreshold
		changed = true
	}
	if req.ExcludeThreshold != nil {
		rs.ExcludeThreshold = *req.ExcludeThreshold
		changed = true
	}
	if changed {
		if err := s.Store.UpdateRuleSet(r.Context(), rs); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	if err := s.Store.RerouteByRuleSet(r.Context(), oldSig, *rs); err != nil {
		writeStoreError(w, err)
		return
	}
	data, _ := json.Marshal(map[string]any{"rule_set_id": rs.ID, "rule_signature": rs.Signature})
	s.publish(protocol.SSEEvent{Type: "ruleset.rerouted", Data: data})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "rule_set": rs, "rule_set_id": rs.ID, "signature": rs.Signature})
}

func (s *Server) handleGetActiveRule(w http.ResponseWriter, r *http.Request) {
	rs, err := s.Store.GetActiveRule(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rs)
}

func (s *Server) handlePutActiveRule(w http.ResponseWriter, r *http.Request) {
	var rs protocol.RuleSet
	if err := decodeJSON(r, &rs); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	if err := s.Store.SaveActiveRule(r.Context(), &rs); err != nil {
		writeStoreError(w, err)
		return
	}
	data, _ := json.Marshal(map[string]any{
		"rule_set_id": rs.ID, "rule_signature": rs.Signature, "signature": rs.Signature,
	})
	s.publish(protocol.SSEEvent{Type: "active_rule.updated", Data: data})
	writeJSON(w, http.StatusOK, rs)
}

type activeRerouteRequest struct {
	KeepThreshold    *int `json:"keep_threshold"`
	RejectThreshold  *int `json:"reject_threshold"`
	ExcludeThreshold *int `json:"exclude_threshold"`
}

func (s *Server) handleRerouteActiveRule(w http.ResponseWriter, r *http.Request) {
	rs, err := s.Store.GetActiveRule(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	oldSig := rs.Signature
	var req activeRerouteRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	if req.KeepThreshold != nil {
		rs.KeepThreshold = *req.KeepThreshold
	}
	if req.RejectThreshold != nil {
		rs.RejectThreshold = *req.RejectThreshold
	}
	if req.ExcludeThreshold != nil {
		rs.ExcludeThreshold = *req.ExcludeThreshold
	}
	if err := s.Store.SaveActiveRule(r.Context(), rs); err != nil {
		writeStoreError(w, err)
		return
	}
	if err := s.Store.RerouteByRuleSet(r.Context(), oldSig, *rs); err != nil {
		writeStoreError(w, err)
		return
	}
	data, _ := json.Marshal(map[string]any{
		"rule_set_id": rs.ID, "rule_signature": rs.Signature, "signature": rs.Signature,
	})
	s.publish(protocol.SSEEvent{Type: "ruleset.rerouted", Data: data})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "rule_set": rs, "rule_set_id": rs.ID, "signature": rs.Signature,
	})
}
