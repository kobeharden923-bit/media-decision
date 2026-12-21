package server

import (
	"media-decision/internal/embed"
	"media-decision/internal/protocol"
	"media-decision/internal/vision"
	"net/http"
	"strings"
)

func (s *Server) getEmbedStatus(r *http.Request, sourceID string) protocol.EmbedStatus {
	if s.EmbedIndexer != nil {
		return s.EmbedIndexer.Status(r.Context(), sourceID)
	}
	st := protocol.EmbedStatus{ModelID: embed.DefaultModelID}
	if s.Embedder != nil {
		st.Available = s.Embedder.Available()
		if mid := s.Embedder.ModelID(); mid != "" {
			st.ModelID = mid
		}
		if st.Available {
			if info, err := s.Embedder.ModelInfo(r.Context()); err == nil {
				if info.ModelID != "" {
					st.ModelID = info.ModelID
				}
				st.Device = info.Device
				st.Dim = info.Dim
			} else {
				st.LastError = err.Error()
			}
		}
	}
	if s.Store != nil && sourceID != "" {
		if counts, err := s.Store.GetEmbeddingStats(r.Context(), sourceID, st.ModelID); err == nil {
			st.Indexed = counts.Indexed
			st.Total = counts.Total
		} else {
			st.LastError = err.Error()
		}
	}
	return st
}

func (s *Server) enqueueEmbedSource(sourceID string) {
	if s == nil || s.EmbedIndexer == nil || strings.TrimSpace(sourceID) == "" {
		return
	}
	s.EmbedIndexer.EnqueueSource(sourceID)
}

func (s *Server) handleEmbedStatus(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("id")
	if _, err := s.Store.GetSource(r.Context(), sourceID); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.getEmbedStatus(r, sourceID))
}

func (s *Server) handleEmbedReindex(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("id")
	if _, err := s.Store.GetSource(r.Context(), sourceID); err != nil {
		writeStoreError(w, err)
		return
	}
	if s.EmbedIndexer == nil {
		writeError(w, http.StatusServiceUnavailable, "本地 SigLIP 2 图文向量索引不可用（请确认本地 venv 与模型已安装）", "embed_unavailable")
		return
	}
	status := s.EmbedIndexer.Status(r.Context(), sourceID)
	if !status.Available {
		writeError(w, http.StatusServiceUnavailable, "本地 SigLIP 2 图文向量索引不可用（请确认本地 venv 与模型已安装）", "embed_unavailable")
		return
	}
	s.EmbedIndexer.EnqueueSource(sourceID)
	writeJSON(w, http.StatusOK, s.EmbedIndexer.Status(r.Context(), sourceID))
}

type semanticSearchRequest struct {
	SourceID string `json:"source_id"`
	Query    string `json:"query"`
	Limit    int    `json:"limit"`
	Status   string `json:"status"`
}

type semanticSearchItem struct {
	protocol.Asset
	SemanticSimilarity float64 `json:"semantic_similarity"`
	SemanticScore      float64 `json:"semantic_score"`
}

func attachActiveDecision(asset *protocol.Asset, d protocol.Decision, ok bool) {
	if asset == nil {
		return
	}
	if !ok {
		asset.Status = protocol.StatusPending
		return
	}
	cp := d
	asset.Status = d.Status
	asset.MatchScore = d.MatchScore
	asset.ReasonTag = d.ReasonTag
	asset.Scores = d.Scores
	asset.ManualOverride = d.ManualOverride
	asset.LatencyMs = d.LatencyMs
	asset.OutputTokens = d.OutputTokens
	asset.ErrorMsg = d.ErrorMsg
	asset.DecisionID = d.ID
	asset.Decision = &cp
}

func (s *Server) handleSemanticSearch(w http.ResponseWriter, r *http.Request) {
	var req semanticSearchRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	sourceID := strings.TrimSpace(req.SourceID)
	if sourceID == "" {
		writeError(w, http.StatusBadRequest, "source_id is required", "invalid_argument")
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		writeError(w, http.StatusBadRequest, "query is required", "invalid_argument")
		return
	}
	statusFilter := strings.ToLower(strings.TrimSpace(req.Status))
	switch statusFilter {
	case "", "all", protocol.StatusKept, protocol.StatusReview, protocol.StatusFiltered, protocol.StatusPending:
	default:
		writeError(w, http.StatusBadRequest, "status must be all|kept|review|filtered|pending", "invalid_argument")
		return
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 60
	}
	if limit > 500 {
		limit = 500
	}
	if _, err := s.Store.GetSource(r.Context(), sourceID); err != nil {
		writeStoreError(w, err)
		return
	}
	if s.Embedder == nil || !s.Embedder.Available() {
		writeError(w, http.StatusServiceUnavailable, "本地 SigLIP 2 图文向量不可用（请确认本地 venv 与模型已安装）", "embed_unavailable")
		return
	}
	rs, err := s.Store.GetActiveRule(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	modelID := s.Embedder.ModelID()
	if modelID == "" {
		modelID = embed.DefaultModelID
	}
	embeddings, err := s.Store.ListSourceEmbeddings(r.Context(), sourceID, modelID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	decisions, err := s.Store.ListDecisionsBySourceAndSignature(r.Context(), sourceID, rs.Signature)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	decisionByAsset := make(map[int64]protocol.Decision, len(decisions))
	for _, d := range decisions {
		decisionByAsset[d.AssetID] = d
	}
	indexedCount := len(embeddings)
	vectorItems := make([]embed.VectorItem, 0, len(embeddings))
	for _, e := range embeddings {
		status := protocol.StatusPending
		if d, ok := decisionByAsset[e.AssetID]; ok && d.Status != "" {
			status = d.Status
		}
		if statusFilter != "" && statusFilter != "all" && status != statusFilter {
			continue
		}
		vec := vision.DecodeFloat32s(e.Vector)
		if len(vec) == 0 {
			continue
		}
		vectorItems = append(vectorItems, embed.VectorItem{AssetID: e.AssetID, Vec: vec})
	}
	if len(vectorItems) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"query": query, "model_id": modelID, "indexed_count": indexedCount, "total": 0,
			"items": []semanticSearchItem{},
		})
		return
	}
	textVecs, info, err := s.Embedder.EmbedTexts(r.Context(), []string{query})
	if err != nil {
		if !s.Embedder.Available() {
			writeError(w, http.StatusServiceUnavailable, "本地 SigLIP 2 图文向量不可用（请确认本地 venv 与模型已安装）", "embed_unavailable")
			return
		}
		writeError(w, http.StatusInternalServerError, "语义向量计算失败: "+err.Error(), "embed_error")
		return
	}
	if len(textVecs) == 0 || len(textVecs[0]) == 0 {
		writeError(w, http.StatusInternalServerError, "语义向量计算失败：返回空向量", "embed_error")
		return
	}
	if info.ModelID != "" {
		modelID = info.ModelID
	}
	ranked := embed.RankByText(textVecs[0], vectorItems, info.LogitScale, info.LogitBias, len(vectorItems))
	total := len(ranked)
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	ids := make([]int64, 0, len(ranked))
	for _, m := range ranked {
		ids = append(ids, m.AssetID)
	}
	assets, err := s.Store.GetAssetsByIDs(r.Context(), ids)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	items := make([]semanticSearchItem, 0, len(ranked))
	for _, m := range ranked {
		a, ok := assets[m.AssetID]
		if !ok {
			continue
		}
		d, hasDecision := decisionByAsset[m.AssetID]
		attachActiveDecision(&a, d, hasDecision)
		items = append(items, semanticSearchItem{
			Asset: a, SemanticSimilarity: m.Similarity, SemanticScore: m.Score,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"query": query, "model_id": modelID, "indexed_count": indexedCount, "total": total, "items": items,
	})
}

func (s *Server) embedModelID() string {
	if s.Embedder != nil {
		if mid := strings.TrimSpace(s.Embedder.ModelID()); mid != "" {
			return mid
		}
	}
	return embed.DefaultModelID
}
