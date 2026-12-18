package server

import (
	"encoding/json"
	"media-decision/internal/media"
	"media-decision/internal/protocol"
	"net/http"
	"os"
	"strconv"
	"strings"
)

func parseFloatQuery(r *http.Request, key string) (*float64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return nil, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (s *Server) resolveRuleSetQuery(r *http.Request) (*protocol.RuleSet, error) {
	if id := strings.TrimSpace(r.URL.Query().Get("rule_set_id")); id != "" {
		return s.Store.GetRuleSet(r.Context(), id)
	}
	return nil, nil
}

func (s *Server) handleListAssets(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	source := strings.TrimSpace(q.Get("source_id"))
	if source == "" {
		writeError(w, http.StatusBadRequest, "source_id is required", "invalid_argument")
		return
	}
	aq := protocol.AssetQuery{
		SourceID:      source,
		Status:        q.Get("status"),
		State:         q.Get("state"),
		Folder:        q.Get("folder"),
		MediaType:     q.Get("media_type"),
		Query:         q.Get("q"),
		CheckName:     q.Get("check_name"),
		Sort:          q.Get("sort"),
		Order:         q.Get("order"),
		RuleSignature: q.Get("rule_signature"),
	}
	if id := strings.TrimSpace(q.Get("rule_set_id")); id != "" {
		rs, err := s.Store.GetRuleSet(r.Context(), id)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		aq.RuleSetID = rs.ID
		aq.RuleSignature = rs.Signature
	} else if aq.RuleSignature == "" {
		if rs, err := s.getDefaultRuleSet(r); err == nil {
			aq.RuleSetID = rs.ID
			aq.RuleSignature = rs.Signature
		}
	}
	if v := q.Get("page"); v != "" {
		aq.Page, _ = strconv.Atoi(v)
	}
	if v := q.Get("page_size"); v != "" {
		aq.PageSize, _ = strconv.Atoi(v)
	}
	if v := q.Get("since_days"); v != "" {
		aq.SinceDays, _ = strconv.Atoi(v)
	}
	if v := q.Get("taken_after"); v != "" {
		aq.TakenAfter, _ = strconv.ParseInt(v, 10, 64)
	}
	if v := q.Get("taken_before"); v != "" {
		aq.TakenBefore, _ = strconv.ParseInt(v, 10, 64)
	}
	min, err := parseFloatQuery(r, "check_min")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid check_min", "invalid_argument")
		return
	}
	max, err := parseFloatQuery(r, "check_max")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid check_max", "invalid_argument")
		return
	}
	aq.CheckMin, aq.CheckMax = min, max
	page, err := s.Store.ListAssets(r.Context(), aq)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleGetAsset(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
		return
	}
	asset, err := s.Store.GetAsset(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var rs *protocol.RuleSet
	if rs, err = s.resolveRuleSetQuery(r); err != nil {
		writeStoreError(w, err)
		return
	}
	if rs == nil {
		sig := strings.TrimSpace(r.URL.Query().Get("rule_signature"))
		if sig != "" {
			rs, _ = s.Store.GetRuleSetBySignature(r.Context(), sig)
		}
	}
	if rs == nil {
		if def, err := s.getDefaultRuleSet(r); err == nil {
			rs = def
		}
	}
	if rs != nil {
		if d, err := s.Store.GetDecision(r.Context(), asset.ID, rs.Signature); err == nil {
			asset.Decision = d
			asset.Status = d.Status
			asset.MatchScore = d.MatchScore
			asset.ReasonTag = d.ReasonTag
			asset.Scores = d.Scores
			asset.ManualOverride = d.ManualOverride
			asset.LatencyMs = d.LatencyMs
			asset.OutputTokens = 0
			asset.ErrorMsg = d.ErrorMsg
			asset.DecisionID = d.ID
		} else {
			asset.Status = protocol.StatusPending
		}
	}
	if src, err := s.Store.GetSource(r.Context(), asset.SourceID); err == nil {
		switch src.Kind {
		case protocol.SourceKindLocal:
			if asset.AbsPath != "" {
				if st, err := os.Stat(asset.AbsPath); err == nil && !st.IsDir() {
					asset.MediaCached = true
				}
			}
		case protocol.SourceKindMobile:
			if cache := s.mediaCache(); cache != nil {
				key := media.MediaCacheKey(asset.SourceID, asset.AssetKey, asset.Fingerprint)
				if _, _, ok := cache.Get(key); ok {
					asset.MediaCached = true
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, asset)
}

func (s *Server) handleOverrideAsset(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
		return
	}
	asset, err := s.Store.GetAsset(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var req struct {
		Status    string `json:"status"`
		Reason    string `json:"reason"`
		RuleSetID string `json:"rule_set_id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	switch req.Status {
	case protocol.StatusKept, protocol.StatusReview, protocol.StatusFiltered:
	default:
		writeError(w, http.StatusBadRequest, "status must be kept|review|filtered", "invalid_argument")
		return
	}
	var rs *protocol.RuleSet
	if req.RuleSetID != "" {
		rs, err = s.Store.GetRuleSet(r.Context(), req.RuleSetID)
	} else {
		rs, err = s.getDefaultRuleSet(r)
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if err := s.Store.OverrideDecision(r.Context(), asset.ID, asset.SourceID, rs.ID, rs.Signature, asset.Fingerprint, req.Status, req.Reason); err != nil {
		writeStoreError(w, err)
		return
	}
	d, err := s.Store.GetDecision(r.Context(), asset.ID, rs.Signature)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.publish(protocol.SSEEvent{Type: "decision.updated", SourceID: asset.SourceID, AssetID: asset.ID, Decision: d})
	data, _ := json.Marshal(d)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "decision": d, "data": json.RawMessage(data)})
}
