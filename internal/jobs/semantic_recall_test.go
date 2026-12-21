package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"media-decision/internal/decision"
	"media-decision/internal/embed"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"media-decision/internal/vision"
	"sync"
	"testing"
)

type semanticMockEmbedder struct {
	mu        sync.Mutex
	info      embed.ModelInfo
	queryVec  []float32
	textCalls []string
	available bool
}

func (m *semanticMockEmbedder) Available() bool { return m != nil && m.available }
func (m *semanticMockEmbedder) ModelID() string { return m.info.ModelID }
func (m *semanticMockEmbedder) ModelInfo(ctx context.Context) (embed.ModelInfo, error) {
	return m.info, nil
}
func (m *semanticMockEmbedder) EmbedImages(ctx context.Context, items []embed.ImageItem) ([]embed.ImageResult, error) {
	return nil, errors.New("not used in runner semantic recall test")
}
func (m *semanticMockEmbedder) EmbedTexts(ctx context.Context, texts []string) ([][]float32, embed.ModelInfo, error) {
	m.mu.Lock()
	m.textCalls = append(m.textCalls, texts...)
	m.mu.Unlock()
	out := make([][]float32, 0, len(texts))
	for range texts {
		out = append(out, append([]float32(nil), m.queryVec...))
	}
	return out, m.info, nil
}
func (m *semanticMockEmbedder) Close() error { return nil }

type semanticOrderEngine struct {
	mu    sync.Mutex
	order []int64
	calls map[int64]int
}

func newSemanticOrderEngine() *semanticOrderEngine {
	return &semanticOrderEngine{calls: map[int64]int{}}
}

func (e *semanticOrderEngine) Evaluate(ctx context.Context, a protocol.Asset, rs protocol.RuleSet, frames []string) (map[string]float64, json.RawMessage, int, int, error) {
	if ctx.Err() != nil {
		return nil, nil, 0, 0, ctx.Err()
	}
	e.mu.Lock()
	e.order = append(e.order, a.ID)
	e.calls[a.ID]++
	e.mu.Unlock()
	scores := map[string]float64{}
	for _, c := range rs.Checks {
		if !c.Enabled {
			continue
		}
		switch c.Type {
		case protocol.CheckTypeExclude:
			scores[c.Name] = 5
		case protocol.CheckTypeScore:
			scores[c.Name] = 3
		default:
			scores[c.Name] = 85
		}
	}
	return scores, json.RawMessage(`{"answers":{}}`), 10, 2, nil
}

func (e *semanticOrderEngine) snapshot() (order []int64, calls map[int64]int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	order = append([]int64(nil), e.order...)
	calls = map[int64]int{}
	for k, v := range e.calls {
		calls[k] = v
	}
	return order, calls
}

func seedSemanticRecallAssets(t *testing.T, ctx context.Context, st *store.Store, sourceID string, n int) []int64 {
	t.Helper()
	ids := make([]int64, 0, n)
	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("sem-%02d.jpg", i)
		id, err := st.UpsertAsset(ctx, sourceID, protocol.AssetInput{
			AssetKey: name, RelPath: name, Filename: name, MediaType: protocol.MediaTypeImage,
			Size: int64(100 + i), Fingerprint: fmt.Sprintf("sfp-%d", i), TakenAt: int64(1000 + i),
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

type embedItemAlias struct {
	assetID int64
	fp      string
	vec     []float32
}

func upsertTestEmbeddings(t *testing.T, ctx context.Context, st *store.Store, sourceID, modelID string, items []embedItemAlias) error {
	t.Helper()
	batch := make([]store.AssetEmbedding, 0, len(items))
	for _, it := range items {
		batch = append(batch, store.AssetEmbedding{
			AssetID: it.assetID, SourceID: sourceID, ModelID: modelID,
			AssetFingerprint: it.fp, Dim: len(it.vec), Vector: vision.EncodeFloat32s(it.vec),
		})
	}
	if err := st.UpsertAssetEmbeddings(ctx, batch); err != nil {
		t.Fatalf("upsert synthetic embeddings: %v", err)
	}
	return nil
}

func TestRunnerSemanticCoarseRecallSkipsLowSimKeepsOrderAndManualOverride(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "semantic-hi")
	ids := seedSemanticRecallAssets(t, ctx, st, "semantic-hi", 10)
	defRS, err := st.GetDefaultRuleSet(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Manual kept override on a low-similarity indexed asset that coarse recall
	// will try to skip; saveEvalDecision must never overwrite manual_override=1.
	manualID := ids[5] // ID 6, cosine 0.5
	if err := st.OverrideDecision(ctx, manualID, "semantic-hi", defRS.ID, defRS.Signature, "sfp-6", protocol.StatusKept, "manual"); err != nil {
		t.Fatal(err)
	}
	// 8 indexed assets with descending cosine similarity, 2 unindexed (never skipped).
	vecs := [][]float32{
		{1, 0, 0, 0},
		{0.95, 0.3122499, 0, 0},
		{0.9, 0.4358899, 0, 0},
		{0.85, 0.5267827, 0, 0},
		{0.8, 0.6, 0, 0},
		{0.5, 0.8660254, 0, 0},
		{0.4, 0.9165151, 0, 0},
		{0.3, 0.9539392, 0, 0},
	}
	items := make([]embedItemAlias, 0, len(vecs))
	for i, v := range vecs {
		items = append(items, embedItemAlias{assetID: ids[i], fp: fmt.Sprintf("sfp-%d", i+1), vec: v})
	}
	if err := upsertTestEmbeddings(t, ctx, st, "semantic-hi", embed.DefaultModelID, items); err != nil {
		t.Fatal(err)
	}
	cfg, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Concurrency = 1
	cfg.FrameCount = 1
	cfg.MaxWidth = 256
	cfg.BurstSkipEnabled = false
	cfg.SemanticRecallEnabled = true
	cfg.SemanticRecallPercent = 40
	if err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	emb := &semanticMockEmbedder{
		available: true,
		queryVec:  []float32{1, 0, 0, 0},
		info: embed.ModelInfo{
			ModelID: embed.DefaultModelID, Device: "mps", Dim: 4, LogitScale: 10, LogitBias: -5,
		},
	}
	eng := newSemanticOrderEngine()
	broker := NewBroker()
	r := NewRunner(st, broker, &mockPreviewer{})
	r.Embedder = emb
	r.CoarseRecallMinAssets = 5
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
	tk, rs := createTask(t, ctx, st, "semantic-hi", protocol.TaskStatusQueued, protocol.TaskScope{
		Concurrency: 1, FrameCount: 1, MaxWidth: 256, Force: true,
	})
	if err := r.Start(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	done := waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
	if done.DoneCount != 10 || done.TotalCount != 10 || done.ErrorCount != 0 {
		t.Fatalf("task stats wrong: %+v", done)
	}
	emb.mu.Lock()
	textCalls := append([]string(nil), emb.textCalls...)
	emb.mu.Unlock()
	if len(textCalls) != 1 {
		t.Fatalf("expected one Brief embedding call, got %v", textCalls)
	}
	order, calls := eng.snapshot()
	// keepN = ceil(8*40/100) = 4: top-similarity ids[0..3] + unindexed ids[8..9]
	// remain for D1, while ids[4..7] (including manual override ids[5]) are
	// skipped. Evaluated items must still run in gallery order
	// (taken_at DESC, id DESC): ids[9], ids[8], ids[3], ids[2], ids[1], ids[0].
	wantOrder := []int64{ids[9], ids[8], ids[3], ids[2], ids[1], ids[0]}
	if len(order) != len(wantOrder) {
		t.Fatalf("d1 call order=%v want gallery order %v", order, wantOrder)
	}
	for i := range wantOrder {
		if order[i] != wantOrder[i] {
			t.Fatalf("d1 call order=%v want gallery order %v", order, wantOrder)
		}
	}
	if len(calls) != 6 {
		t.Fatalf("expected 6 d1 calls (top4 + 2 unindexed), got %v", calls)
	}
	for _, id := range []int64{ids[4], manualID, ids[6], ids[7]} {
		if calls[id] != 0 {
			t.Fatalf("skipped asset %d must not call d1: %v", id, calls)
		}
	}
	// Non-manual skipped assets marked filtered / SEMANTIC-SKIP with capped score.
	for _, id := range []int64{ids[4], ids[6], ids[7]} {
		d, err := st.GetDecision(ctx, id, rs.Signature)
		if err != nil {
			t.Fatalf("skipped decision %d missing: %v", id, err)
		}
		if d.Status != protocol.StatusFiltered || d.ReasonTag != "SEMANTIC-SKIP" {
			t.Fatalf("asset %d not SEMANTIC-SKIP: %+v", id, d)
		}
		if d.MatchScore == nil || *d.MatchScore > rs.RejectThreshold-1 {
			t.Fatalf("asset %d match score should be capped <= %d: %+v", id, rs.RejectThreshold-1, d)
		}
		if _, ok := d.Scores["semantic_prob"]; !ok {
			t.Fatalf("asset %d missing semantic_prob score: %+v", id, d.Scores)
		}
	}
	// Manual override preserved untouched.
	manual, err := st.GetDecision(ctx, manualID, rs.Signature)
	if err != nil {
		t.Fatal(err)
	}
	if manual.Status != protocol.StatusKept || !manual.ManualOverride || manual.ReasonTag == "SEMANTIC-SKIP" {
		t.Fatalf("manual override overwritten by semantic skip: %+v", manual)
	}
	// Evaluated assets got normal d1 decisions (kept, not semantic skip).
	for _, id := range wantOrder {
		d, err := st.GetDecision(ctx, id, rs.Signature)
		if err != nil {
			t.Fatalf("evaluated decision %d missing: %v", id, err)
		}
		if d.Status != protocol.StatusKept || d.ReasonTag == "SEMANTIC-SKIP" || d.MatchScore == nil || *d.MatchScore < 50 {
			t.Fatalf("evaluated decision %d wrong: %+v", id, d)
		}
	}
}

func TestRunnerSemanticRecallTaskScopeOverrideDisablesCoarseRecall(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "semantic-off")
	ids := seedSemanticRecallAssets(t, ctx, st, "semantic-off", 10)
	vecs := [][]float32{
		{1, 0, 0, 0}, {0.9, 0.4358899, 0, 0}, {0.8, 0.6, 0, 0}, {0.7, 0.7141428, 0, 0},
		{0.6, 0.8, 0, 0}, {0.5, 0.8660254, 0, 0}, {0.4, 0.9165151, 0, 0}, {0.3, 0.9539392, 0, 0},
	}
	items := make([]embedItemAlias, 0, len(vecs))
	for i, v := range vecs {
		items = append(items, embedItemAlias{assetID: ids[i], fp: fmt.Sprintf("sfp-%d", i+1), vec: v})
	}
	if err := upsertTestEmbeddings(t, ctx, st, "semantic-off", embed.DefaultModelID, items); err != nil {
		t.Fatal(err)
	}
	cfg, _ := st.GetSettings(ctx)
	cfg.Concurrency = 1
	cfg.FrameCount = 1
	cfg.BurstSkipEnabled = false
	cfg.SemanticRecallEnabled = true
	cfg.SemanticRecallPercent = 40
	if err := st.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	emb := &semanticMockEmbedder{
		available: true, queryVec: []float32{1, 0, 0, 0},
		info: embed.ModelInfo{ModelID: embed.DefaultModelID, Device: "mps", Dim: 4, LogitScale: 10, LogitBias: -5},
	}
	eng := newSemanticOrderEngine()
	r := NewRunner(st, NewBroker(), &mockPreviewer{})
	r.Embedder = emb
	r.CoarseRecallMinAssets = 5
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
	disabled := false
	tk, rs := createTask(t, ctx, st, "semantic-off", protocol.TaskStatusQueued, protocol.TaskScope{
		Concurrency: 1, FrameCount: 1, MaxWidth: 256, Force: true, SemanticRecall: &disabled,
	})
	if err := r.Start(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	done := waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
	if done.DoneCount != 10 || done.ErrorCount != 0 {
		t.Fatalf("task stats wrong: %+v", done)
	}
	order, calls := eng.snapshot()
	if len(order) != 10 || len(calls) != 10 {
		t.Fatalf("disabled semantic recall should evaluate all 10 via d1: order=%v calls=%v", order, calls)
	}
	// Default gallery order is taken_at DESC, id DESC => seeded ids reversed.
	for i := 0; i < 10; i++ {
		want := ids[9-i]
		if order[i] != want {
			t.Fatalf("disabled semantic recall d1 order=%v want gallery order %v", order, []int64{ids[9], ids[8], ids[7], ids[6], ids[5], ids[4], ids[3], ids[2], ids[1], ids[0]})
		}
	}
	emb.mu.Lock()
	textCallCount := len(emb.textCalls)
	emb.mu.Unlock()
	if textCallCount != 0 {
		t.Fatalf("disabled semantic recall should not embed Brief, got %d calls", textCallCount)
	}
	for _, id := range ids {
		d, err := st.GetDecision(ctx, id, rs.Signature)
		if err != nil {
			t.Fatal(err)
		}
		if d.ReasonTag == "SEMANTIC-SKIP" || d.Status == protocol.StatusFiltered {
			t.Fatalf("asset %d should be normally evaluated, not skipped: %+v", id, d)
		}
	}
}
