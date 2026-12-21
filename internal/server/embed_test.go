package server

import (
	"context"
	"errors"
	"media-decision/internal/embed"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"media-decision/internal/vision"
	"sync"
	"testing"
	"time"
)

type serverEmbedderStub struct {
	mu        sync.Mutex
	available bool
	info      embed.ModelInfo
	textVecs  map[string][]float32
	textCalls []string
}

func (m *serverEmbedderStub) Available() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.available
}
func (m *serverEmbedderStub) setAvailable(v bool) {
	m.mu.Lock()
	m.available = v
	m.mu.Unlock()
}
func (m *serverEmbedderStub) ModelID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.info.ModelID != "" {
		return m.info.ModelID
	}
	return embed.DefaultModelID
}
func (m *serverEmbedderStub) ModelInfo(ctx context.Context) (embed.ModelInfo, error) {
	if !m.Available() {
		return embed.ModelInfo{}, errors.New("embedder unavailable")
	}
	return m.info, nil
}
func (m *serverEmbedderStub) EmbedImages(ctx context.Context, items []embed.ImageItem) ([]embed.ImageResult, error) {
	return nil, errors.New("not used")
}
func (m *serverEmbedderStub) EmbedTexts(ctx context.Context, texts []string) ([][]float32, embed.ModelInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.available {
		return nil, embed.ModelInfo{}, errors.New("embedder unavailable")
	}
	m.textCalls = append(m.textCalls, texts...)
	out := make([][]float32, 0, len(texts))
	for _, text := range texts {
		if v, ok := m.textVecs[text]; ok {
			out = append(out, append([]float32(nil), v...))
		} else {
			out = append(out, []float32{1, 0, 0, 0})
		}
	}
	return out, m.info, nil
}
func (m *serverEmbedderStub) Close() error { return nil }

func TestEmbedStatusReindexUnavailableAndAvailableSSE(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	src := createVisionSource(t, e, "embed-src")

	rec := e.do("GET", "/api/v1/sources/"+src.ID+"/embed/status", nil, nil)
	mustStatus(t, rec, 200)
	var st protocol.EmbedStatus
	decodeJSONBody(t, rec, &st)
	if st.Available || st.Running || st.Total != 0 || st.ModelID != embed.DefaultModelID {
		t.Fatalf("unexpected disabled embed status: %+v", st)
	}
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/embed/reindex", nil, nil)
	mustStatus(t, rec, 503)
	var errBody struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	decodeJSONBody(t, rec, &errBody)
	if errBody.Error.Type != "embed_unavailable" {
		t.Fatalf("error type=%q want embed_unavailable", errBody.Error.Type)
	}
	rec = e.do("GET", "/api/v1/sources/missing/embed/status", nil, nil)
	mustStatus(t, rec, 404)
	rec = e.do("POST", "/api/v1/sources/missing/embed/reindex", nil, nil)
	mustStatus(t, rec, 404)

	// Available embedder but no indexer: status probes device/dim, reindex still 503.
	stub := &serverEmbedderStub{
		available: true,
		info: embed.ModelInfo{
			ModelID: embed.DefaultModelID, Device: "mps", Dim: 4, LogitScale: 10, LogitBias: -5,
		},
	}
	e.srv.Embedder = stub
	rec = e.do("GET", "/api/v1/sources/"+src.ID+"/embed/status", nil, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &st)
	if !st.Available || st.ModelID != embed.DefaultModelID || st.Device != "mps" || st.Dim != 4 {
		t.Fatalf("available status wrong: %+v", st)
	}
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/embed/reindex", nil, nil)
	mustStatus(t, rec, 503)

	// Wire an indexer and verify reindex enqueues + publishes embed.indexing SSE.
	e.srv.EmbedIndexer = embed.NewIndexer(e.st, e.srv.Previewer, stub, e.broker)
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/embed/reindex", nil, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &st)
	if !st.Available || st.ModelID != embed.DefaultModelID {
		t.Fatalf("reindex response wrong: %+v", st)
	}
	col.wait(t, 3*time.Second, func(events []protocol.SSEEvent) bool {
		for _, ev := range events {
			if ev.Type == "embed.indexing" && ev.SourceID == src.ID {
				return true
			}
		}
		return false
	})
}

func TestSemanticSearchRanksEnrichesAndFilters(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, defaultRT(t))
	src := createVisionSource(t, e, "semantic-src")
	rec := e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var active protocol.RuleSet
	decodeJSONBody(t, rec, &active)

	a1 := seedVisionAsset(t, ctx, e, src.ID, "red_square.jpg", "fp1", "", 100)
	a2 := seedVisionAsset(t, ctx, e, src.ID, "reddish.jpg", "fp2", "", 101)
	a3 := seedVisionAsset(t, ctx, e, src.ID, "blue.jpg", "fp3", "", 102)
	a4 := seedVisionAsset(t, ctx, e, src.ID, "unindexed.jpg", "fp4", "", 103)
	a5 := seedVisionAsset(t, ctx, e, src.ID, "wrong-model.jpg", "fp5", "", 104)

	modelID := embed.DefaultModelID
	enc := func(v []float32) []byte { return vision.EncodeFloat32s(v) }
	if err := e.st.UpsertAssetEmbeddings(ctx, []store.AssetEmbedding{
		{AssetID: a1, SourceID: src.ID, ModelID: modelID, AssetFingerprint: "fp1", Dim: 4, Vector: enc([]float32{1, 0, 0, 0})},
		{AssetID: a2, SourceID: src.ID, ModelID: modelID, AssetFingerprint: "fp2", Dim: 4, Vector: enc([]float32{0.8, 0.6, 0, 0})},
		{AssetID: a3, SourceID: src.ID, ModelID: modelID, AssetFingerprint: "fp3", Dim: 4, Vector: enc([]float32{0, 1, 0, 0})},
		{AssetID: a5, SourceID: src.ID, ModelID: "other-model", AssetFingerprint: "fp5", Dim: 4, Vector: enc([]float32{1, 0, 0, 0})},
	}); err != nil {
		t.Fatal(err)
	}
	// a1: normal kept decision with score, then manual override (preserving score).
	score88 := 88
	if err := e.st.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a1, SourceID: src.ID, RuleSetID: active.ID, RuleSignature: active.Signature,
		AssetFingerprint: "fp1", Status: protocol.StatusKept, MatchScore: &score88,
		ReasonTag: "HIGH MATCH", Scores: map[string]float64{"matches_brief": 88},
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.OverrideDecision(ctx, a1, src.ID, active.ID, active.Signature, "fp1", protocol.StatusKept, "manual"); err != nil {
		t.Fatal(err)
	}
	score55 := 55
	if err := e.st.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a2, SourceID: src.ID, RuleSetID: active.ID, RuleSignature: active.Signature,
		AssetFingerprint: "fp2", Status: protocol.StatusReview, MatchScore: &score55,
		ReasonTag: "BORDERLINE", Scores: map[string]float64{"matches_brief": 55},
	}); err != nil {
		t.Fatal(err)
	}
	score20 := 20
	if err := e.st.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a4, SourceID: src.ID, RuleSetID: active.ID, RuleSignature: active.Signature,
		AssetFingerprint: "fp4", Status: protocol.StatusFiltered, MatchScore: &score20,
		ReasonTag: "OFF-BRIEF", Scores: map[string]float64{"matches_brief": 20},
	}); err != nil {
		t.Fatal(err)
	}

	stub := &serverEmbedderStub{
		available: true,
		info: embed.ModelInfo{
			ModelID: modelID, Device: "mps", Dim: 4, LogitScale: 10, LogitBias: -5,
		},
		textVecs: map[string][]float32{
			"red":  {1, 0, 0, 0},
			"blue": {0, 1, 0, 0},
		},
	}
	e.srv.Embedder = stub

	type searchResp struct {
		Query        string           `json:"query"`
		ModelID      string           `json:"model_id"`
		IndexedCount int              `json:"indexed_count"`
		Total        int              `json:"total"`
		Items        []map[string]any `json:"items"`
	}
	search := func(body map[string]any) searchResp {
		t.Helper()
		rec := e.do("POST", "/api/v1/assets/semantic-search", body, nil)
		mustStatus(t, rec, 200)
		var out searchResp
		decodeJSONBody(t, rec, &out)
		return out
	}
	resp := search(map[string]any{"source_id": src.ID, "query": "red", "limit": 60, "status": "all"})
	if resp.Query != "red" || resp.ModelID != modelID || resp.IndexedCount != 3 || resp.Total != 3 || len(resp.Items) != 3 {
		t.Fatalf("semantic search response wrong: %+v", resp)
	}
	wantIDs := []int64{a1, a2, a3}
	for i, want := range wantIDs {
		gotID := int64(resp.Items[i]["id"].(float64))
		if gotID != want {
			t.Fatalf("rank %d id=%d want %d (%+v)", i, gotID, want, resp.Items)
		}
	}
	top := resp.Items[0]
	if top["status"] != protocol.StatusKept || top["manual_override"] != true ||
		int(top["match_score"].(float64)) != 88 || top["reason_tag"] != "manual" {
		t.Fatalf("top enriched decision wrong: %+v", top)
	}
	if scores, ok := top["scores"].(map[string]any); !ok || scores["matches_brief"].(float64) != 88 {
		t.Fatalf("top scores missing: %+v", top)
	}
	if _, ok := top["decision"].(map[string]any); !ok {
		t.Fatalf("top decision object missing: %+v", top)
	}
	if top["semantic_similarity"].(float64) < 0.999 || top["semantic_score"].(float64) < 99 {
		t.Fatalf("top semantic score wrong: %+v", top)
	}
	if resp.Items[1]["status"] != protocol.StatusReview || resp.Items[1]["semantic_similarity"].(float64) < 0.79 {
		t.Fatalf("second item wrong: %+v", resp.Items[1])
	}
	if resp.Items[2]["status"] != protocol.StatusPending || resp.Items[2]["semantic_similarity"].(float64) > 0.01 {
		t.Fatalf("third item wrong: %+v", resp.Items[2])
	}
	if resp.Items[0]["semantic_score"].(float64) <= resp.Items[1]["semantic_score"].(float64) ||
		resp.Items[1]["semantic_score"].(float64) <= resp.Items[2]["semantic_score"].(float64) {
		t.Fatalf("scores not descending: %v %v %v", resp.Items[0]["semantic_score"], resp.Items[1]["semantic_score"], resp.Items[2]["semantic_score"])
	}

	// Status filter runs before ranking/limit.
	kept := search(map[string]any{"source_id": src.ID, "query": "red", "status": "kept"})
	if kept.Total != 1 || len(kept.Items) != 1 || int64(kept.Items[0]["id"].(float64)) != a1 || kept.IndexedCount != 3 {
		t.Fatalf("kept filter wrong: %+v", kept)
	}
	pending := search(map[string]any{"source_id": src.ID, "query": "red", "status": "pending"})
	if pending.Total != 1 || len(pending.Items) != 1 || int64(pending.Items[0]["id"].(float64)) != a3 {
		t.Fatalf("pending filter wrong: %+v", pending)
	}
	filtered := search(map[string]any{"source_id": src.ID, "query": "red", "status": "filtered"})
	if filtered.Total != 0 || len(filtered.Items) != 0 {
		t.Fatalf("filtered filter should only include indexed matching status: %+v", filtered)
	}
	limited := search(map[string]any{"source_id": src.ID, "query": "red", "limit": 1})
	if limited.Total != 3 || len(limited.Items) != 1 || int64(limited.Items[0]["id"].(float64)) != a1 {
		t.Fatalf("limit handling wrong: %+v", limited)
	}
	blue := search(map[string]any{"source_id": src.ID, "query": "blue"})
	if len(blue.Items) == 0 || int64(blue.Items[0]["id"].(float64)) != a3 {
		t.Fatalf("blue ranking wrong: %+v", blue)
	}
	stub.mu.Lock()
	calls := append([]string(nil), stub.textCalls...)
	stub.mu.Unlock()
	if len(calls) < 3 || calls[0] != "red" {
		t.Fatalf("EmbedTexts calls wrong: %v", calls)
	}

	// Validation and availability errors.
	rec = e.do("POST", "/api/v1/assets/semantic-search", map[string]any{"query": "red"}, nil)
	mustStatus(t, rec, 400)
	rec = e.do("POST", "/api/v1/assets/semantic-search", map[string]any{"source_id": src.ID, "query": "  "}, nil)
	mustStatus(t, rec, 400)
	rec = e.do("POST", "/api/v1/assets/semantic-search", map[string]any{"source_id": src.ID, "query": "red", "status": "bogus"}, nil)
	mustStatus(t, rec, 400)
	rec = e.do("POST", "/api/v1/assets/semantic-search", map[string]any{"source_id": "missing", "query": "red"}, nil)
	mustStatus(t, rec, 404)
	stub.setAvailable(false)
	rec = e.do("POST", "/api/v1/assets/semantic-search", map[string]any{"source_id": src.ID, "query": "red"}, nil)
	mustStatus(t, rec, 503)
	var errBody struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	decodeJSONBody(t, rec, &errBody)
	if errBody.Error.Type != "embed_unavailable" {
		t.Fatalf("unavailable error type=%q want embed_unavailable", errBody.Error.Type)
	}
}

func TestSimilarRescuePrefersSiglip2FallsBackToVisionAndErrors(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, defaultRT(t))
	src := createVisionSource(t, e, "rescue-src")
	rec := e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var active protocol.RuleSet
	decodeJSONBody(t, rec, &active)

	seed := seedVisionAsset(t, ctx, e, src.ID, "seed.jpg", "fp1", "", 100)
	sigCand := seedVisionAsset(t, ctx, e, src.ID, "siglip-candidate.jpg", "fp2", "", 101)
	visCand := seedVisionAsset(t, ctx, e, src.ID, "vision-candidate.jpg", "fp3", "", 102)
	visSeed := seedVisionAsset(t, ctx, e, src.ID, "vision-seed.jpg", "fp4", "", 103)
	visOnlyCand := seedVisionAsset(t, ctx, e, src.ID, "vision-only-candidate.jpg", "fp5", "", 104)
	modelID := embed.DefaultModelID
	enc := func(v []float32) []byte { return vision.EncodeFloat32s(v) }
	if err := e.st.UpsertAssetEmbeddings(ctx, []store.AssetEmbedding{
		{AssetID: seed, SourceID: src.ID, ModelID: modelID, AssetFingerprint: "fp1", Dim: 3, Vector: enc([]float32{1, 0, 0})},
		{AssetID: sigCand, SourceID: src.ID, ModelID: modelID, AssetFingerprint: "fp2", Dim: 3, Vector: enc([]float32{0.99, 0.141067, 0})},
		{AssetID: visCand, SourceID: src.ID, ModelID: modelID, AssetFingerprint: "fp3", Dim: 3, Vector: enc([]float32{0, 1, 0})},
	}); err != nil {
		t.Fatal(err)
	}
	visionFeat := func(assetID int64, fp string, vec []float32) {
		t.Helper()
		if err := e.st.UpsertAssetVision(ctx, protocol.AssetVision{
			AssetID: assetID, SourceID: src.ID, AssetFingerprint: fp,
			FeatureDim: len(vec), HasEmbedding: true,
		}, enc(vec)); err != nil {
			t.Fatal(err)
		}
	}
	visionFeat(seed, "fp1", []float32{1, 0, 0})
	visionFeat(sigCand, "fp2", []float32{0, 1, 0})
	visionFeat(visCand, "fp3", []float32{0.99, 0.141067, 0})
	visionFeat(visSeed, "fp4", []float32{0, 0, 1})
	visionFeat(visOnlyCand, "fp5", []float32{0, 0.141067, 0.99})

	for _, id := range []int64{sigCand, visCand, visOnlyCand} {
		score := 30
		fp := "fp"
		switch id {
		case sigCand:
			fp = "fp2"
		case visCand:
			fp = "fp3"
		case visOnlyCand:
			fp = "fp5"
		}
		if err := e.st.UpsertDecision(ctx, &protocol.Decision{
			AssetID: id, SourceID: src.ID, RuleSetID: active.ID, RuleSignature: active.Signature,
			AssetFingerprint: fp, Status: protocol.StatusFiltered, MatchScore: &score,
			Scores: map[string]float64{"matches_brief": 30},
		}); err != nil {
			t.Fatal(err)
		}
	}

	stub := &serverEmbedderStub{
		available: true,
		info:      embed.ModelInfo{ModelID: modelID, Device: "mps", Dim: 3, LogitScale: 10, LogitBias: -5},
	}
	e.srv.Embedder = stub
	type rescueResp struct {
		SeedsCount int              `json:"seeds_count"`
		Engine     string           `json:"engine"`
		Matches    []map[string]any `json:"matches"`
	}
	rescue := func(body map[string]any) rescueResp {
		t.Helper()
		rec := e.do("POST", "/api/v1/assets/similar-rescue", body, nil)
		mustStatus(t, rec, 200)
		var out rescueResp
		decodeJSONBody(t, rec, &out)
		return out
	}
	autoSig := rescue(map[string]any{"source_id": src.ID, "seed_asset_ids": []int64{seed}})
	if autoSig.Engine != "siglip2" || autoSig.SeedsCount != 1 || len(autoSig.Matches) != 1 ||
		int64(autoSig.Matches[0]["asset_id"].(float64)) != sigCand || autoSig.Matches[0]["similarity"].(float64) < 0.98 {
		t.Fatalf("auto rescue should prefer siglip2: %+v", autoSig)
	}
	explicitVis := rescue(map[string]any{"source_id": src.ID, "seed_asset_ids": []int64{seed}, "engine": "vision"})
	if explicitVis.Engine != "vision" || explicitVis.SeedsCount != 1 || len(explicitVis.Matches) != 1 ||
		int64(explicitVis.Matches[0]["asset_id"].(float64)) != visCand || explicitVis.Matches[0]["similarity"].(float64) < 0.98 {
		t.Fatalf("explicit vision rescue wrong: %+v", explicitVis)
	}
	// Seed without SigLIP embedding under auto falls back to Apple Vision.
	autoFallback := rescue(map[string]any{"source_id": src.ID, "seed_asset_ids": []int64{visSeed}})
	if autoFallback.Engine != "vision" || autoFallback.SeedsCount != 1 || len(autoFallback.Matches) != 1 ||
		int64(autoFallback.Matches[0]["asset_id"].(float64)) != visOnlyCand {
		t.Fatalf("auto fallback to vision wrong: %+v", autoFallback)
	}
	// Explicit siglip2 with seed lacking embedding returns siglip2/0 seeds cleanly.
	explicitSig := rescue(map[string]any{"source_id": src.ID, "seed_asset_ids": []int64{visSeed}, "engine": "siglip2"})
	if explicitSig.Engine != "siglip2" || explicitSig.SeedsCount != 0 || len(explicitSig.Matches) != 0 {
		t.Fatalf("explicit siglip2 no-embedding seed wrong: %+v", explicitSig)
	}
	rec = e.do("POST", "/api/v1/assets/similar-rescue", map[string]any{"source_id": src.ID, "engine": "bogus"}, nil)
	mustStatus(t, rec, 400)

	// Embedder unavailable: auto falls back to Vision, explicit siglip2 returns 503.
	stub.setAvailable(false)
	fallbackNoEmbedder := rescue(map[string]any{"source_id": src.ID, "seed_asset_ids": []int64{seed}})
	if fallbackNoEmbedder.Engine != "vision" || len(fallbackNoEmbedder.Matches) != 1 ||
		int64(fallbackNoEmbedder.Matches[0]["asset_id"].(float64)) != visCand {
		t.Fatalf("auto fallback without embedder wrong: %+v", fallbackNoEmbedder)
	}
	rec = e.do("POST", "/api/v1/assets/similar-rescue", map[string]any{
		"source_id": src.ID, "seed_asset_ids": []int64{seed}, "engine": "siglip2",
	}, nil)
	mustStatus(t, rec, 503)
	var errBody struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	decodeJSONBody(t, rec, &errBody)
	if errBody.Error.Type != "embed_unavailable" {
		t.Fatalf("error type=%q want embed_unavailable", errBody.Error.Type)
	}
}

func TestSemanticRecallSettingsPersistenceViaAPI(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	rec := e.do("GET", "/api/v1/settings", nil, nil)
	mustStatus(t, rec, 200)
	var got map[string]any
	decodeJSONBody(t, rec, &got)
	if got["semantic_recall_enabled"] != true || int(got["semantic_recall_percent"].(float64)) != 40 {
		t.Fatalf("default settings semantic recall wrong: %v/%v", got["semantic_recall_enabled"], got["semantic_recall_percent"])
	}
	rec = e.do("PUT", "/api/v1/settings", map[string]any{
		"semantic_recall_enabled": false, "semantic_recall_percent": 25,
	}, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &got)
	if got["semantic_recall_enabled"] != false || int(got["semantic_recall_percent"].(float64)) != 25 {
		t.Fatalf("PUT settings semantic recall wrong: %v/%v", got["semantic_recall_enabled"], got["semantic_recall_percent"])
	}
	// Other preloaded settings must be preserved when partial JSON is sent.
	if int(got["concurrency"].(float64)) != 2 || int(got["frame_count"].(float64)) != 2 {
		t.Fatalf("partial settings update clobbered other fields: %+v", got)
	}
	rec = e.do("PUT", "/api/v1/settings", map[string]any{"semantic_recall_percent": 5}, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &got)
	if int(got["semantic_recall_percent"].(float64)) != 15 {
		t.Fatalf("low clamp percent=%v want 15", got["semantic_recall_percent"])
	}
	rec = e.do("GET", "/api/v1/settings", nil, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &got)
	if got["semantic_recall_enabled"] != false || int(got["semantic_recall_percent"].(float64)) != 15 {
		t.Fatalf("persisted semantic recall wrong: %v/%v", got["semantic_recall_enabled"], got["semantic_recall_percent"])
	}
}
