package server

import (
	"context"
	"encoding/json"
	"media-decision/internal/decision"
	"media-decision/internal/jobs"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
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
	plan, err := decision.RequestGenerateRulePlan(r.Context(), s.client(), endpoint, model, key, req.Brief)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error(), "generation_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"checks": plan.Checks, "routing_mode": plan.RoutingMode, "raw_response": plan.RawResponse,
	})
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

func isScorePreservingRuleUpdate(prev, next *protocol.RuleSet) bool {
	if prev == nil || next == nil {
		return false
	}
	if strings.TrimSpace(prev.Brief) != strings.TrimSpace(next.Brief) {
		return false
	}
	prevBy := make(map[string]protocol.Check, len(prev.Checks))
	for _, c := range prev.Checks {
		prevBy[strings.TrimSpace(c.Name)] = c
	}
	for _, c := range next.Checks {
		if !c.Enabled {
			continue
		}
		old, ok := prevBy[strings.TrimSpace(c.Name)]
		if !ok {
			return false
		}
		if strings.TrimSpace(old.Label) != strings.TrimSpace(c.Label) ||
			strings.TrimSpace(old.Type) != strings.TrimSpace(c.Type) {
			return false
		}
	}
	return true
}

func clearActiveRuleCalibration(rs *protocol.RuleSet) {
	if rs == nil || rs.Routing == nil {
		return
	}
	rs.Routing.Calibration = nil
}

func (s *Server) syncRunnerActiveRouting(ctx context.Context, oldSig string, rs *protocol.RuleSet) error {
	if s.Runner == nil || rs == nil || oldSig == "" || oldSig == rs.Signature {
		return nil
	}
	return s.Runner.SyncActiveRouting(ctx, oldSig, *rs)
}

func (s *Server) handlePutActiveRule(w http.ResponseWriter, r *http.Request) {
	prev, err := s.Store.GetActiveRule(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var rs protocol.RuleSet
	if err := decodeJSON(r, &rs); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	if strings.TrimSpace(rs.Name) == "" {
		rs.Name = "当前筛选规则"
	}
	rs.ID = store.ActiveRuleSetID
	if err := store.NormalizeRuleSet(&rs); err != nil {
		writeStoreError(w, err)
		return
	}
	preserving := isScorePreservingRuleUpdate(prev, &rs)
	if !preserving {
		clearActiveRuleCalibration(&rs)
		if err := store.NormalizeRuleSet(&rs); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	if err := s.Store.SaveActiveRule(r.Context(), &rs); err != nil {
		writeStoreError(w, err)
		return
	}
	if preserving {
		if err := s.syncRunnerActiveRouting(r.Context(), prev.Signature, &rs); err != nil {
			writeStoreError(w, err)
			return
		}
		if err := s.Store.RerouteByRuleSet(r.Context(), prev.Signature, rs); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	data, _ := json.Marshal(map[string]any{
		"rule_set_id": rs.ID, "rule_signature": rs.Signature, "signature": rs.Signature,
	})
	s.publish(protocol.SSEEvent{Type: "active_rule.updated", Data: data})
	if preserving {
		rerouteData, _ := json.Marshal(map[string]any{
			"rule_set_id": rs.ID, "rule_signature": rs.Signature, "signature": rs.Signature,
		})
		s.publish(protocol.SSEEvent{Type: "ruleset.rerouted", Data: rerouteData})
	}
	writeJSON(w, http.StatusOK, rs)
}

type activeRerouteRequest struct {
	KeepThreshold    *int    `json:"keep_threshold"`
	RejectThreshold  *int    `json:"reject_threshold"`
	ExcludeThreshold *int    `json:"exclude_threshold"`
	RoutingMode      *string `json:"routing_mode"`
	ClearCalibration bool    `json:"clear_calibration"`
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
	if req.RoutingMode != nil {
		if rs.Routing == nil {
			rs.Routing = &protocol.RoutingConfig{}
		}
		rs.Routing.Mode = *req.RoutingMode
	}
	if req.ClearCalibration {
		clearActiveRuleCalibration(rs)
	}
	if err := s.Store.SaveActiveRule(r.Context(), rs); err != nil {
		writeStoreError(w, err)
		return
	}
	if err := s.syncRunnerActiveRouting(r.Context(), oldSig, rs); err != nil {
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

func (s *Server) loadCalibrationInput(w http.ResponseWriter, r *http.Request) (string, *protocol.RuleSet, []protocol.Decision, bool) {
	var req struct {
		SourceID string `json:"source_id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return "", nil, nil, false
	}
	sourceID := strings.TrimSpace(req.SourceID)
	if sourceID == "" {
		writeError(w, http.StatusBadRequest, "source_id is required", "invalid_argument")
		return "", nil, nil, false
	}
	if _, err := s.Store.GetSource(r.Context(), sourceID); err != nil {
		writeStoreError(w, err)
		return "", nil, nil, false
	}
	rs, err := s.Store.GetActiveRule(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return "", nil, nil, false
	}
	decisions, err := s.Store.ListDecisionsBySourceAndSignature(r.Context(), sourceID, rs.Signature)
	if err != nil {
		writeStoreError(w, err)
		return "", nil, nil, false
	}
	return sourceID, rs, decisions, true
}

func (s *Server) enrichCalibrationSamples(r *http.Request, preview *decision.CalibrationPreview) {
	if preview == nil || len(preview.SampleChanges) == 0 {
		return
	}
	ids := make([]int64, 0, len(preview.SampleChanges))
	seen := map[int64]bool{}
	for _, sc := range preview.SampleChanges {
		if sc.AssetID > 0 && !seen[sc.AssetID] {
			seen[sc.AssetID] = true
			ids = append(ids, sc.AssetID)
		}
	}
	assets, err := s.Store.GetAssetsByIDs(r.Context(), ids)
	if err != nil {
		return
	}
	for i := range preview.SampleChanges {
		a, ok := assets[preview.SampleChanges[i].AssetID]
		if !ok {
			continue
		}
		preview.SampleChanges[i].Filename = a.Filename
		preview.SampleChanges[i].MediaType = a.MediaType
	}
}

func (s *Server) handleCalibrationPreview(w http.ResponseWriter, r *http.Request) {
	_, rs, decisions, ok := s.loadCalibrationInput(w, r)
	if !ok {
		return
	}
	preview := decision.CalibrateFromDecisions(*rs, decisions)
	s.enrichCalibrationSamples(r, &preview)
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleCalibrationApply(w http.ResponseWriter, r *http.Request) {
	_, rs, decisions, ok := s.loadCalibrationInput(w, r)
	if !ok {
		return
	}
	preview := decision.CalibrateFromDecisions(*rs, decisions)
	if !preview.Ready || preview.ProposedCalibration == nil {
		writeError(w, http.StatusConflict, "没有足够的人工校正样本或校准未通过一致性校验", "calibration_not_ready")
		return
	}
	oldSig := rs.Signature
	if rs.Routing == nil {
		rs.Routing = &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted}
	}
	rs.Routing.Calibration = preview.ProposedCalibration
	rs.Routing.Calibration.UpdatedAt = protocol.NowISO()
	if err := s.Store.SaveActiveRule(r.Context(), rs); err != nil {
		writeStoreError(w, err)
		return
	}
	if err := s.syncRunnerActiveRouting(r.Context(), oldSig, rs); err != nil {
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
		"ok":            true,
		"rule_set":      rs,
		"changed_total": preview.ChangedTotal,
		"transitions":   preview.Transitions,
		"summary":       preview.Summary,
	})
}

func (s *Server) handleCalibrationReset(w http.ResponseWriter, r *http.Request) {
	_, rs, _, ok := s.loadCalibrationInput(w, r)
	if !ok {
		return
	}
	oldSig := rs.Signature
	clearActiveRuleCalibration(rs)
	if err := s.Store.SaveActiveRule(r.Context(), rs); err != nil {
		writeStoreError(w, err)
		return
	}
	if err := s.syncRunnerActiveRouting(r.Context(), oldSig, rs); err != nil {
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
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "rule_set": rs})
}

type rulePreviewResponseItem struct {
	jobs.DryRunItemResult
	CurrentStatus    string `json:"current_status"`
	CurrentScore     *int   `json:"current_score"`
	CurrentReasonTag string `json:"current_reason_tag"`
	Changed          bool   `json:"changed"`
}

func pickDryRunAssets(pool []protocol.Asset, seen map[int64]bool, limit int, preferPreview bool, out *[]protocol.Asset) {
	if limit <= 0 {
		return
	}
	take := func(requirePreview bool) {
		for i := range pool {
			if limit <= 0 {
				return
			}
			a := pool[i]
			if seen[a.ID] || a.State != protocol.AssetStateActive {
				continue
			}
			if requirePreview && strings.TrimSpace(a.PreviewKey) == "" {
				continue
			}
			seen[a.ID] = true
			*out = append(*out, a)
			limit--
		}
	}
	if preferPreview {
		take(true)
		// If fewer than the requested number have preview keys, fall back to
		// any remaining active assets in gallery order.
		take(false)
	} else {
		take(false)
	}
}

func (s *Server) sampleDryRunAssets(ctx context.Context, src *protocol.Source, activeRule *protocol.RuleSet, sampleCount int) ([]protocol.Asset, error) {
	seen := map[int64]bool{}
	out := []protocol.Asset{}
	preferPreview := src.Kind == protocol.SourceKindMobile
	// Stratified priority: review, kept, filtered (up to 2 each).
	for _, status := range []string{protocol.StatusReview, protocol.StatusKept, protocol.StatusFiltered} {
		if len(out) >= sampleCount {
			break
		}
		limit := 2
		if remain := sampleCount - len(out); remain < limit {
			limit = remain
		}
		if limit <= 0 {
			continue
		}
		page, err := s.Store.ListAssets(ctx, protocol.AssetQuery{
			SourceID: src.ID, RuleSignature: activeRule.Signature,
			Status: status, Page: 1, PageSize: 50, Sort: "",
		})
		if err != nil {
			return nil, err
		}
		pickDryRunAssets(page.Items, seen, limit, preferPreview, &out)
	}
	if len(out) < sampleCount {
		for pageNo := 1; len(out) < sampleCount; pageNo++ {
			if pageNo > 20 {
				break
			}
			page, err := s.Store.ListAssets(ctx, protocol.AssetQuery{
				SourceID: src.ID, RuleSignature: activeRule.Signature,
				Page: pageNo, PageSize: 100, Sort: "",
			})
			if err != nil {
				return nil, err
			}
			if len(page.Items) == 0 {
				break
			}
			pickDryRunAssets(page.Items, seen, sampleCount-len(out), preferPreview, &out)
			if pageNo*page.PageSize >= page.Total {
				break
			}
		}
	}
	return out, nil
}

func (s *Server) handleRulePreview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SourceID    string            `json:"source_id"`
		Rule        *protocol.RuleSet `json:"rule"`
		AssetIDs    []int64           `json:"asset_ids"`
		SampleCount int               `json:"sample_count"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	sourceID := strings.TrimSpace(req.SourceID)
	if sourceID == "" {
		writeError(w, http.StatusBadRequest, "source_id is required", "invalid_argument")
		return
	}
	ctx := r.Context()
	src, err := s.Store.GetSource(ctx, sourceID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if req.Rule == nil {
		writeError(w, http.StatusBadRequest, "rule is required", "invalid_argument")
		return
	}
	rs := *req.Rule
	rs.ID = store.ActiveRuleSetID
	if strings.TrimSpace(rs.Name) == "" {
		rs.Name = "当前筛选规则"
	}
	if err := store.NormalizeRuleSet(&rs); err != nil {
		writeStoreError(w, err)
		return
	}
	if s.Runner == nil {
		writeError(w, http.StatusInternalServerError, "runner unavailable", "internal_error")
		return
	}
	activeRule, err := s.Store.GetActiveRule(ctx)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	sampleCount := req.SampleCount
	if sampleCount <= 0 {
		sampleCount = 6
	}
	if sampleCount > 8 {
		sampleCount = 8
	}

	var assets []protocol.Asset
	if len(req.AssetIDs) > 0 {
		ids := make([]int64, 0, len(req.AssetIDs))
		seen := map[int64]bool{}
		for _, id := range req.AssetIDs {
			if id <= 0 || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
		loaded, err := s.Store.GetAssetsByIDs(ctx, ids)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		for _, id := range ids {
			a, ok := loaded[id]
			if !ok || a.SourceID != sourceID || a.State != protocol.AssetStateActive {
				continue
			}
			assets = append(assets, a)
			if len(assets) >= 8 {
				break
			}
		}
		if len(assets) == 0 {
			writeError(w, http.StatusBadRequest, "所选素材中没有属于当前媒体源的有效素材", "invalid_argument")
			return
		}
	} else {
		assets, err = s.sampleDryRunAssets(ctx, src, activeRule, sampleCount)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if len(assets) == 0 {
			writeError(w, http.StatusBadRequest, "当前媒体源暂无可试跑的素材", "invalid_argument")
			return
		}
	}

	cfg, err := s.Store.GetSettings(ctx)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	results := s.Runner.EvaluateDryRun(ctx, src, rs, assets, cfg)

	type currentInfo struct {
		status string
		score  *int
		reason string
	}
	currentByAsset := make(map[int64]currentInfo, len(assets))
	for _, a := range assets {
		ci := currentInfo{status: protocol.StatusPending}
		if d, err := s.Store.GetDecision(ctx, a.ID, activeRule.Signature); err == nil {
			if d.Status != "" {
				ci.status = d.Status
			}
			ci.score = d.MatchScore
			ci.reason = d.ReasonTag
		}
		currentByAsset[a.ID] = ci
	}

	items := make([]rulePreviewResponseItem, 0, len(assets))
	summary := map[string]int{"kept": 0, "review": 0, "filtered": 0, "error": 0}
	changedCount := 0
	totalLatency := 0
	for i, a := range assets {
		var r jobs.DryRunItemResult
		if i < len(results) {
			r = results[i]
		}
		if r.AssetID == 0 {
			r.AssetID = a.ID
			r.Filename = a.Filename
			r.MediaType = a.MediaType
			r.PreviewKey = a.PreviewKey
			if r.Scores == nil {
				r.Scores = map[string]float64{}
			}
		}
		ci := currentByAsset[a.ID]
		changed := r.PreviewStatus != ci.status
		if changed {
			changedCount++
		}
		switch r.PreviewStatus {
		case protocol.StatusKept:
			summary["kept"]++
		case protocol.StatusReview:
			summary["review"]++
		case protocol.StatusFiltered:
			summary["filtered"]++
		case protocol.StatusError:
			summary["error"]++
		}
		totalLatency += r.LatencyMs
		items = append(items, rulePreviewResponseItem{
			DryRunItemResult: r,
			CurrentStatus:    ci.status,
			CurrentScore:     ci.score,
			CurrentReasonTag: ci.reason,
			Changed:          changed,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"source_id":        sourceID,
		"items":            items,
		"sample_count":     len(items),
		"changed_count":    changedCount,
		"total_latency_ms": totalLatency,
		"summary":          summary,
	})
}
