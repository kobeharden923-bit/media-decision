package server

import (
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"media-decision/internal/vision"
	"net/http"
	"strings"
)

func (s *Server) getVisionStatus(r *http.Request, sourceID string) protocol.VisionStatus {
	if s.VisionIndexer != nil {
		return s.VisionIndexer.Status(r.Context(), sourceID)
	}
	st := protocol.VisionStatus{Available: false}
	if s.Store != nil {
		if counts, err := s.Store.GetVisionStats(r.Context(), sourceID); err == nil {
			st.Indexed = counts.Indexed
			st.Total = counts.Total
			st.WithPeople = counts.WithPeople
			st.WithText = counts.WithText
		}
	}
	return st
}

func (s *Server) enqueueVisionSource(sourceID string) {
	if s == nil || s.VisionIndexer == nil || strings.TrimSpace(sourceID) == "" {
		return
	}
	s.VisionIndexer.EnqueueSource(sourceID)
}

func (s *Server) handleVisionStatus(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("id")
	if _, err := s.Store.GetSource(r.Context(), sourceID); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.getVisionStatus(r, sourceID))
}

func (s *Server) handleVisionReindex(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("id")
	if _, err := s.Store.GetSource(r.Context(), sourceID); err != nil {
		writeStoreError(w, err)
		return
	}
	if s.VisionIndexer == nil {
		writeError(w, http.StatusServiceUnavailable, "Apple Vision 本机索引不可用（请确认 macOS 且已构建 bin/vision-helper）", "vision_unavailable")
		return
	}
	status := s.VisionIndexer.Status(r.Context(), sourceID)
	if !status.Available {
		writeError(w, http.StatusServiceUnavailable, "Apple Vision 本机索引不可用（请确认 macOS 且已构建 bin/vision-helper）", "vision_unavailable")
		return
	}
	s.VisionIndexer.EnqueueSource(sourceID)
	writeJSON(w, http.StatusOK, s.VisionIndexer.Status(r.Context(), sourceID))
}

func decodeEmbeddings(embs []store.SourceEmbedding) map[int64][]float32 {
	out := make(map[int64][]float32, len(embs))
	for _, e := range embs {
		vec := vision.DecodeFloat32s(e.Vector)
		if len(vec) > 0 {
			out[e.AssetID] = vec
		}
	}
	return out
}

func (s *Server) handleSimilarRescue(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SourceID        string   `json:"source_id"`
		SeedAssetIDs    []int64  `json:"seed_asset_ids"`
		Limit           int      `json:"limit"`
		MinSimilarity   float64  `json:"min_similarity"`
		IncludeStatuses []string `json:"include_statuses"`
		Engine          string   `json:"engine"`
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
	if _, err := s.Store.GetSource(r.Context(), sourceID); err != nil {
		writeStoreError(w, err)
		return
	}
	engineReq := strings.ToLower(strings.TrimSpace(req.Engine))
	if engineReq == "" {
		engineReq = "auto"
	}
	switch engineReq {
	case "auto", "siglip2", "vision":
	default:
		writeError(w, http.StatusBadRequest, "engine must be auto|siglip2|vision", "invalid_argument")
		return
	}
	rs, err := s.Store.GetActiveRule(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 40
	}
	if limit > 500 {
		limit = 500
	}
	minSim := req.MinSimilarity
	if minSim <= 0 {
		minSim = 0.78
	}
	include := map[string]bool{}
	if len(req.IncludeStatuses) == 0 {
		include[protocol.StatusReview] = true
		include[protocol.StatusFiltered] = true
		include[protocol.StatusPending] = true
	} else {
		for _, st := range req.IncludeStatuses {
			st = strings.ToLower(strings.TrimSpace(st))
			if st != "" {
				include[st] = true
			}
		}
	}

	seedIDs := req.SeedAssetIDs
	if len(seedIDs) == 0 {
		seedIDs, err = s.Store.ListManualKeptAssetIDs(r.Context(), sourceID, rs.Signature)
		if err != nil {
			writeStoreError(w, err)
			return
		}
	}

	// Select the vector engine: explicit siglip2/vision or auto preferring
	// SigLIP 2 embeddings when any seed has one, falling back to Vision Print.
	selectedEngine := "vision"
	useSiglip := false
	var siglipList []store.SourceEmbedding
	vecByAsset := map[int64][]float32{}
	if engineReq != "vision" {
		if s.Embedder == nil || !s.Embedder.Available() {
			if engineReq == "siglip2" {
				writeError(w, http.StatusServiceUnavailable, "本地 SigLIP 2 图文向量不可用（请确认本地 venv 与模型已安装）", "embed_unavailable")
				return
			}
		} else {
			siglipList, err = s.Store.ListSourceEmbeddings(r.Context(), sourceID, s.embedModelID())
			if err != nil {
				writeStoreError(w, err)
				return
			}
			vecByAsset = decodeEmbeddings(siglipList)
			if engineReq == "siglip2" {
				useSiglip = true
				selectedEngine = "siglip2"
			} else {
				for _, id := range seedIDs {
					if len(vecByAsset[id]) > 0 {
						useSiglip = true
						selectedEngine = "siglip2"
						break
					}
				}
			}
		}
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
	exclude := map[int64]bool{}
	seedVecs := make([][]float32, 0, len(seedIDs))
	seenSeed := map[int64]bool{}
	embByID := map[int64]store.VisionEmbedding{}
	candidates := make([]vision.EmbeddingCandidate, 0)
	typeIdSet := map[int64]bool{}

	if useSiglip {
		for _, id := range seedIDs {
			if id <= 0 || seenSeed[id] {
				continue
			}
			seenSeed[id] = true
			exclude[id] = true
			if vec := vecByAsset[id]; len(vec) > 0 {
				seedVecs = append(seedVecs, vec)
			}
		}
		for _, emb := range siglipList {
			if exclude[emb.AssetID] || typeIdSet[emb.AssetID] {
				continue
			}
			status := protocol.StatusPending
			if d, ok := decisionByAsset[emb.AssetID]; ok && d.Status != "" {
				status = d.Status
			}
			if !include[status] {
				continue
			}
			vec := vecByAsset[emb.AssetID]
			if len(vec) == 0 {
				continue
			}
			typeIdSet[emb.AssetID] = true
			candidates = append(candidates, vision.EmbeddingCandidate{AssetID: emb.AssetID, Vec: vec})
		}
	} else {
		embeddings, err := s.Store.ListVisionEmbeddings(r.Context(), sourceID)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		for _, e := range embeddings {
			embByID[e.AssetID] = e
		}
		for _, id := range seedIDs {
			if id <= 0 || seenSeed[id] {
				continue
			}
			seenSeed[id] = true
			exclude[id] = true
			if view, ok := embByID[id]; ok {
				vec := vision.DecodeFloat32s(view.FeatureVec)
				if len(vec) > 0 {
					seedVecs = append(seedVecs, vec)
				}
			}
		}
		for _, emb := range embeddings {
			if exclude[emb.AssetID] {
				continue
			}
			status := protocol.StatusPending
			if d, ok := decisionByAsset[emb.AssetID]; ok && d.Status != "" {
				status = d.Status
			}
			if !include[status] {
				continue
			}
			vec := vision.DecodeFloat32s(emb.FeatureVec)
			if len(vec) == 0 {
				continue
			}
			candidates = append(candidates, vision.EmbeddingCandidate{AssetID: emb.AssetID, Vec: vec})
		}
	}

	matches := vision.RankSimilarAssets(seedVecs, candidates, exclude, minSim, limit)
	matchIDs := make([]int64, 0, len(matches))
	for _, m := range matches {
		matchIDs = append(matchIDs, m.AssetID)
	}
	assets, err := s.Store.GetAssetsByIDs(r.Context(), matchIDs)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	type rescueMatch struct {
		AssetID     int64   `json:"asset_id"`
		Filename    string  `json:"filename"`
		MediaType   string  `json:"media_type"`
		Status      string  `json:"status"`
		MatchScore  *int    `json:"match_score"`
		Similarity  float64 `json:"similarity"`
		PersonCount int     `json:"person_count"`
		OCRText     string  `json:"ocr_text"`
	}
	outMatches := make([]rescueMatch, 0, len(matches))
	for _, m := range matches {
		a := assets[m.AssetID]
		status := protocol.StatusPending
		var matchScore *int
		if d, ok := decisionByAsset[m.AssetID]; ok {
			if d.Status != "" {
				status = d.Status
			}
			matchScore = d.MatchScore
		}
		emb := embByID[m.AssetID]
		outMatches = append(outMatches, rescueMatch{
			AssetID: m.AssetID, Filename: a.Filename, MediaType: a.MediaType,
			Status: status, MatchScore: matchScore, Similarity: m.Similarity,
			PersonCount: emb.PersonCount, OCRText: emb.OCRText,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"seeds_count": len(seedVecs),
		"matches":     outMatches,
		"engine":      selectedEngine,
	})
}
