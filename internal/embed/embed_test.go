package embed

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"media-decision/internal/vision"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func approx(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func TestSigLIPProbability(t *testing.T) {
	if got := SigLIPProbability(0, 1, 0); !approx(got, 0.5, 1e-9) {
		t.Fatalf("sigmoid(0)=%v want 0.5", got)
	}
	if got := SigLIPProbability(1, 10, 0); !approx(got, 1/(1+math.Exp(-10)), 1e-12) {
		t.Fatalf("sigmoid(10)=%v", got)
	}
	if got := SigLIPProbability(0, 10, -5); !approx(got, 1/(1+math.Exp(5)), 1e-12) {
		t.Fatalf("bias case=%v", got)
	}
	// scale <= 0 falls back to clamped (cos+1)/2.
	for _, tc := range []struct{ cos, want float64 }{{-2, 0}, {-1, 0}, {0, 0.5}, {1, 1}, {2, 1}} {
		if got := SigLIPProbability(tc.cos, 0, 100); !approx(got, tc.want, 1e-9) {
			t.Fatalf("fallback cos=%v got=%v want=%v", tc.cos, got, tc.want)
		}
	}
	// Huge logits must remain bounded in [0,1].
	if got := SigLIPProbability(1e6, 1e6, 0); got < 0 || got > 1 || math.IsNaN(got) {
		t.Fatalf("unbounded probability: %v", got)
	}
}

func TestRankByText(t *testing.T) {
	query := []float32{1, 0}
	items := []VectorItem{
		{AssetID: 3, Vec: []float32{0.8, 0.6}},
		{AssetID: 1, Vec: []float32{0.8, 0.6}},
		{AssetID: 2, Vec: []float32{0, 1}},
		{AssetID: 4, Vec: []float32{1, 0}},
	}
	got := RankByText(query, items, 10, 0, 10)
	if len(got) != 4 {
		t.Fatalf("len=%d want 4", len(got))
	}
	wantOrder := []int64{4, 1, 3, 2}
	for i, want := range wantOrder {
		if got[i].AssetID != want {
			t.Fatalf("order[%d]=%d want %d (%+v)", i, got[i].AssetID, want, got)
		}
	}
	if !approx(got[0].Similarity, 1, 1e-5) || got[0].Score < 99.9 || got[0].Score > 100 {
		t.Fatalf("top match wrong: %+v", got[0])
	}
	if got[1].Score != got[2].Score {
		t.Fatalf("tie similarity should give equal score: %+v %+v", got[1], got[2])
	}
	if !approx(got[3].Similarity, 0, 1e-5) || !approx(got[3].Score, 50, 1e-6) {
		t.Fatalf("orthogonal match score wrong: %+v", got[3])
	}
	limited := RankByText(query, items, 10, 0, 2)
	if len(limited) != 2 || limited[0].AssetID != 4 || limited[1].AssetID != 1 {
		t.Fatalf("limit/truncation wrong: %+v", limited)
	}
	// scale<=0 uses relative fallback score (cos+1)/2*100.
	fallback := RankByText(query, items, 0, 0, 1)
	if len(fallback) != 1 || !approx(fallback[0].Score, 100, 1e-6) {
		t.Fatalf("fallback scoring wrong: %+v", fallback)
	}
	if out := RankByText(nil, items, 10, 0, 10); len(out) != 0 {
		t.Fatalf("empty query should return empty: %+v", out)
	}
	if out := RankByText(query, nil, 10, 0, 10); len(out) != 0 {
		t.Fatalf("empty items should return empty: %+v", out)
	}
}

func TestPartitionCoarseRecall(t *testing.T) {
	query := []float32{1, 0}
	// 8 indexed + 2 unindexed pending IDs.
	pending := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	vecByAsset := map[int64][]float32{
		1: {0.5, 0.8660254},
		2: {1, 0},
		3: {0.6, 0.8},
		4: {0.8, 0.6},
		5: {0.95, 0.3122499},
		6: {0.3, 0.9539392},
		7: {0.9, 0.4358899},
		8: {0.7, 0.7141428},
	}
	ordered, skipped := PartitionCoarseRecall(query, pending, vecByAsset, 40, 4)
	// keepN = max(4, ceil(8*40/100)=4) = 4: top 4 indexed then both unindexed.
	wantOrdered := []int64{2, 5, 7, 4, 9, 10}
	if len(ordered) != len(wantOrdered) {
		t.Fatalf("ordered=%v want %v", ordered, wantOrdered)
	}
	for i := range wantOrdered {
		if ordered[i] != wantOrdered[i] {
			t.Fatalf("ordered=%v want %v", ordered, wantOrdered)
		}
	}
	if len(skipped) != 4 {
		t.Fatalf("skipped=%d want 4: %+v", len(skipped), skipped)
	}
	skippedSet := map[int64]float64{}
	for _, sk := range skipped {
		skippedSet[sk.AssetID] = sk.Similarity
	}
	for _, id := range []int64{1, 3, 6, 8} {
		if _, ok := skippedSet[id]; !ok {
			t.Fatalf("asset %d should be skipped, skipped=%+v ordered=%v", id, skipped, ordered)
		}
	}
	// Unindexed IDs are never in skippedLowSim.
	for _, id := range []int64{9, 10} {
		if _, ok := skippedSet[id]; ok {
			t.Fatalf("unindexed asset %d must never be skipped", id)
		}
	}
	// Skipped similarities are in descending order (tie by AssetID).
	if skipped[0].Similarity < skipped[1].Similarity {
		t.Fatalf("skipped similarities not descending: %+v", skipped)
	}

	// Production threshold regression: 310 pending (300 indexed + 10 unindexed)
	// with minActivate=300 and recallPercent=40 must evaluate 120 + 10 = 130 and
	// skip 180 (not clamp keepN up to 300).
	bigPending := make([]int64, 0, 310)
	bigVecs := make(map[int64][]float32, 300)
	for i := int64(1); i <= 310; i++ {
		bigPending = append(bigPending, i)
		if i <= 300 {
			c := float32(1.0 - float64(i-1)/300.0)
			s := float32(math.Sqrt(math.Max(0, 1.0-float64(c*c))))
			bigVecs[i] = []float32{c, s}
		}
	}
	bigOrdered, bigSkipped := PartitionCoarseRecall(query, bigPending, bigVecs, 40, 300)
	if len(bigOrdered) != 130 || len(bigSkipped) != 180 {
		t.Fatalf("310-asset 40%% recall: ordered=%d skipped=%d, want 130 / 180", len(bigOrdered), len(bigSkipped))
	}
	if bigOrdered[0] != 1 || bigOrdered[119] != 120 || bigOrdered[120] != 301 || bigOrdered[129] != 310 {
		t.Fatalf("310-asset ordering wrong: head=%v tail=%v", bigOrdered[:3], bigOrdered[119:])
	}

	// Small set (< minActivate) skips nothing and preserves original order.
	smallOrdered, smallSkipped := PartitionCoarseRecall(query, pending[:4], vecByAsset, 40, 5)
	if len(smallSkipped) != 0 || len(smallOrdered) != 4 {
		t.Fatalf("small set must not skip: %v %+v", smallOrdered, smallSkipped)
	}
	for i := range pending[:4] {
		if smallOrdered[i] != pending[i] {
			t.Fatalf("small set order changed: %v", smallOrdered)
		}
	}

	// recallPercent=100 skips nothing.
	allOrdered, allSkipped := PartitionCoarseRecall(query, pending, vecByAsset, 100, 5)
	if len(allSkipped) != 0 || len(allOrdered) != len(pending) {
		t.Fatalf("100%% recall must not skip: %v %+v", allOrdered, allSkipped)
	}

	// Unindexed-only set with large enough count must remain unskipped.
	onlyUnindexedOrdered, onlyUnindexedSkipped := PartitionCoarseRecall(query, []int64{9, 10, 11, 12, 13}, map[int64][]float32{}, 40, 5)
	if len(onlyUnindexedSkipped) != 0 || len(onlyUnindexedOrdered) != 5 {
		t.Fatalf("unindexed-only set must evaluate all: %v %+v", onlyUnindexedOrdered, onlyUnindexedSkipped)
	}

	// Ties sort by AssetID ascending.
	tieOrdered, _ := PartitionCoarseRecall(query, []int64{22, 11, 33, 44, 55}, map[int64][]float32{
		11: {0.8, 0.6}, 22: {0.8, 0.6}, 33: {0.8, 0.6}, 44: {0.8, 0.6}, 55: {0.8, 0.6},
	}, 40, 2)
	wantTie := []int64{11, 22}
	for i := range wantTie {
		if tieOrdered[i] != wantTie[i] {
			t.Fatalf("tie order=%v want prefix %v", tieOrdered, wantTie)
		}
	}
}

type mockEmbedder struct {
	mu         sync.Mutex
	available  bool
	info       ModelInfo
	imageCalls [][]ImageItem
	textCalls  []string
	textVecs   map[string][]float32
	probes     int

	blockOnce sync.Once
	started   chan struct{}
	release   chan struct{}
	block     bool
}

func (m *mockEmbedder) Available() bool { return m != nil && m.available }
func (m *mockEmbedder) ModelID() string {
	if m == nil || m.info.ModelID == "" {
		return DefaultModelID
	}
	return m.info.ModelID
}
func (m *mockEmbedder) ModelInfo(ctx context.Context) (ModelInfo, error) {
	m.mu.Lock()
	m.probes++
	m.mu.Unlock()
	if !m.Available() {
		return ModelInfo{}, errors.New("mock unavailable")
	}
	return m.info, nil
}
func (m *mockEmbedder) EmbedImages(ctx context.Context, items []ImageItem) ([]ImageResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	copied := make([]ImageItem, len(items))
	copy(copied, items)
	m.mu.Lock()
	m.imageCalls = append(m.imageCalls, copied)
	block := m.block
	started, release := m.started, m.release
	m.mu.Unlock()
	if block {
		m.blockOnce.Do(func() {
			if started != nil {
				close(started)
			}
		})
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	out := make([]ImageResult, 0, len(items))
	for _, it := range items {
		if strings.Contains(it.Key, "bad") {
			out = append(out, ImageResult{Key: it.Key, OK: false, Error: "corrupt synthetic image"})
			continue
		}
		dim := m.info.Dim
		if dim <= 0 {
			dim = 2
		}
		vec := []float32{0.6, 0.8}
		if dim > 2 {
			vec = make([]float32, dim)
			vec[0], vec[1] = 0.6, 0.8
		}
		out = append(out, ImageResult{Key: it.Key, OK: true, Dim: len(vec), Vec: vec})
	}
	return out, nil
}
func (m *mockEmbedder) EmbedTexts(ctx context.Context, texts []string) ([][]float32, ModelInfo, error) {
	m.mu.Lock()
	m.textCalls = append(m.textCalls, texts...)
	vecs := make([][]float32, 0, len(texts))
	for _, text := range texts {
		if v, ok := m.textVecs[text]; ok {
			vecs = append(vecs, v)
		} else {
			vecs = append(vecs, []float32{0.8, 0.6})
		}
	}
	info := m.info
	m.mu.Unlock()
	return vecs, info, nil
}
func (m *mockEmbedder) Close() error { return nil }

func (m *mockEmbedder) snapshotImageCallSizes() []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]int, 0, len(m.imageCalls))
	for _, c := range m.imageCalls {
		out = append(out, len(c))
	}
	return out
}

type fakeFramePaths struct{ calls int }

func (f *fakeFramePaths) FramePaths(key string) ([]string, error) {
	f.calls++
	return []string{"/synthetic/" + key + "/0.jpg"}, nil
}

type fakePublisher struct {
	mu     sync.Mutex
	events []protocol.SSEEvent
}

func (p *fakePublisher) Publish(e protocol.SSEEvent) {
	p.mu.Lock()
	p.events = append(p.events, e)
	p.mu.Unlock()
}
func (p *fakePublisher) snapshot() []protocol.SSEEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]protocol.SSEEvent(nil), p.events...)
}

func TestIndexerBatchesPersistsPublishesSSEAndReindexesStale(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateSource(ctx, &protocol.Source{ID: "s1", Name: "src", Kind: protocol.SourceKindLocal}); err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, 0, 20)
	for i := 1; i <= 20; i++ {
		id, err := st.UpsertAsset(ctx, "s1", protocol.AssetInput{
			AssetKey: "a" + string(rune('A'+i-1)) + ".jpg", RelPath: "a.jpg", Filename: "a.jpg",
			MediaType: protocol.MediaTypeImage, Size: int64(i), Fingerprint: "fp" + string(rune('A'+i-1)),
			PreviewKey: "pk" + string(rune('A'+i-1)), TakenAt: int64(i),
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	emb := &mockEmbedder{
		available: true,
		info:      ModelInfo{ModelID: "siglip2-base-patch16-256", Device: "mps", Dim: 2, LogitScale: 10, LogitBias: -5},
	}
	pv := &fakeFramePaths{}
	pub := &fakePublisher{}
	ix := NewIndexer(st, pv, emb, pub)
	defer ix.Close()
	ix.EnqueueSource("s1")
	ix.EnqueueSource("s1") // duplicate should coalesce

	deadline := time.Now().Add(4 * time.Second)
	var status protocol.EmbedStatus
	for {
		status = ix.Status(ctx, "s1")
		if status.Available && !status.Running && status.Indexed == 20 && status.Total == 20 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("embedding indexer did not finish: %+v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status.ModelID != "siglip2-base-patch16-256" || status.Device != "mps" || status.Dim != 2 {
		t.Fatalf("embed status metadata wrong: %+v", status)
	}
	sizes := emb.snapshotImageCallSizes()
	if len(sizes) != 2 || sizes[0] != 16 || sizes[1] != 4 {
		t.Fatalf("EmbedImages batch sizes=%v want [16 4]", sizes)
	}
	stored, err := st.ListSourceEmbeddings(ctx, "s1", "siglip2-base-patch16-256")
	if err != nil || len(stored) != 20 {
		t.Fatalf("stored embeddings=%d err=%v, want 20", len(stored), err)
	}
	for _, e := range stored {
		vec := vision.DecodeFloat32s(e.Vector)
		if e.Dim != 2 || len(vec) != 2 || !approx(vision.CosineSimilarity(vec, []float32{0.6, 0.8}), 1, 1e-5) {
			t.Fatalf("stored embedding wrong: %+v vec=%v", e, vec)
		}
	}
	stats, err := st.GetEmbeddingStats(ctx, "s1", "siglip2-base-patch16-256")
	if err != nil || stats.Indexed != 20 || stats.Total != 20 {
		t.Fatalf("embedding stats wrong: %+v err=%v", stats, err)
	}
	// Events contain a running start and terminal done with final counts.
	foundRunning, foundDone := false, false
	for _, e := range pub.snapshot() {
		if e.Type != "embed.indexing" || e.SourceID != "s1" {
			continue
		}
		var payload struct {
			Running bool `json:"running"`
			Indexed int  `json:"indexed"`
			Total   int  `json:"total"`
		}
		if err := json.Unmarshal(e.Data, &payload); err != nil {
			t.Fatalf("bad embed.indexing payload: %v", err)
		}
		if payload.Running {
			foundRunning = true
		}
		if !payload.Running && payload.Indexed == 20 && payload.Total == 20 {
			foundDone = true
		}
	}
	if !foundRunning || !foundDone {
		t.Fatalf("missing embed.indexing SSE events: running=%v done=%v", foundRunning, foundDone)
	}

	// Changing fingerprint makes exactly that asset stale and re-indexable.
	if _, err := st.UpsertAsset(ctx, "s1", protocol.AssetInput{
		AssetKey: "aA.jpg", RelPath: "a.jpg", Filename: "a.jpg", MediaType: protocol.MediaTypeImage,
		Size: 21, Fingerprint: "fpA-new", PreviewKey: "pkA", TakenAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	unindexed, err := st.ListUnindexedEmbeddingAssets(ctx, "s1", "siglip2-base-patch16-256", 10)
	if err != nil || len(unindexed) != 1 || unindexed[0].ID != ids[0] {
		t.Fatalf("stale asset not returned: %+v err=%v", unindexed, err)
	}
	ix.EnqueueSource("s1")
	deadline = time.Now().Add(4 * time.Second)
	for {
		storedAgain := ix.Status(ctx, "s1")
		stats, _ := st.GetEmbeddingStats(ctx, "s1", "siglip2-base-patch16-256")
		if !storedAgain.Running && stats.Indexed == 20 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reindex stale asset did not finish: status=%+v stats=%+v", storedAgain, stats)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestIndexerRequeuesWhileRunningAndDisabledNoOps(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateSource(ctx, &protocol.Source{ID: "s1", Name: "src", Kind: protocol.SourceKindLocal}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertAsset(ctx, "s1", protocol.AssetInput{
		AssetKey: "a.jpg", RelPath: "a.jpg", Filename: "a.jpg", MediaType: protocol.MediaTypeImage,
		Size: 1, Fingerprint: "fp1", PreviewKey: "pk1",
	}); err != nil {
		t.Fatal(err)
	}
	emb := &mockEmbedder{
		available: true, block: true,
		info:    ModelInfo{ModelID: DefaultModelID, Device: "mps", Dim: 2, LogitScale: 10, LogitBias: -5},
		started: make(chan struct{}), release: make(chan struct{}),
	}
	pub := &fakePublisher{}
	ix := NewIndexer(st, &fakeFramePaths{}, emb, pub)
	defer ix.Close()
	ix.EnqueueSource("s1")
	select {
	case <-emb.started:
	case <-time.After(3 * time.Second):
		t.Fatal("embedding worker did not start")
	}
	ix.EnqueueSource("s1") // while running: schedule follow-up pass
	close(emb.release)
	deadline := time.Now().Add(3 * time.Second)
	for {
		status := ix.Status(ctx, "s1")
		if status.Indexed == 1 && !status.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("embedding indexer did not finish: %+v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		runningStarts, done := 0, false
		for _, e := range pub.snapshot() {
			if e.Type != "embed.indexing" || e.SourceID != "s1" {
				continue
			}
			var payload struct {
				Running bool `json:"running"`
				Indexed int  `json:"indexed"`
			}
			if json.Unmarshal(e.Data, &payload) == nil {
				if payload.Running {
					runningStarts++
				} else if payload.Indexed == 1 {
					done = true
				}
			}
		}
		if runningStarts >= 2 && done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected follow-up pass + done event; starts=%d done=%v", runningStarts, done)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Disabled embedder never analyzes or publishes.
	pubOff := &fakePublisher{}
	off := NewIndexer(st, &fakeFramePaths{}, NewDisabledEmbedder(), pubOff)
	defer off.Close()
	off.EnqueueSource("s1")
	time.Sleep(40 * time.Millisecond)
	if status := off.Status(ctx, "s1"); status.Available || status.Running {
		t.Fatalf("disabled status unexpected: %+v", status)
	}
	if len(pubOff.snapshot()) != 0 {
		t.Fatalf("disabled indexer published: %+v", pubOff.snapshot())
	}
}

func writeSyntheticRedSquare(t *testing.T, path string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	for y := 0; y < 256; y++ {
		for x := 0; x < 256; x++ {
			c := color.RGBA{R: 250, G: 250, B: 250, A: 255}
			if x >= 64 && x <= 192 && y >= 64 && y <= 192 {
				c = color.RGBA{R: 220, G: 25, B: 25, A: 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

func writeSyntheticBlueCircleJPEG(t *testing.T, path string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	for y := 0; y < 256; y++ {
		for x := 0; x < 256; x++ {
			c := color.RGBA{R: 250, G: 250, B: 250, A: 255}
			dx, dy := x-128, y-128
			if dx*dx+dy*dy <= 80*80 {
				c = color.RGBA{R: 25, G: 65, B: 220, A: 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := jpeg.Encode(f, img, &jpeg.Options{Quality: 92}); err != nil {
		t.Fatal(err)
	}
}

func writeSyntheticGreenSolid(t *testing.T, path string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	for y := 0; y < 256; y++ {
		for x := 0; x < 256; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 55, G: 175, B: 85, A: 255})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

func TestSubprocessEmbedderSyntheticSemanticsAndUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("subprocess path test expects POSIX executable paths")
	}
	missing := NewSubprocessEmbedder(filepath.Join(t.TempDir(), "missing-python"), filepath.Join(t.TempDir(), "missing-model"), filepath.Join(t.TempDir(), "missing-worker.py"))
	if missing.Available() {
		t.Fatal("missing paths must report unavailable")
	}
	if _, err := missing.ModelInfo(context.Background()); err == nil {
		t.Fatal("unavailable embedder ModelInfo must fail")
	}
	if _, _, err := missing.EmbedTexts(context.Background(), []string{"x"}); err == nil {
		t.Fatal("unavailable embedder EmbedTexts must fail")
	}
	disabled := NewDisabledEmbedder()
	if disabled.Available() {
		t.Fatal("disabled embedder must report unavailable")
	}
	_ = disabled.Close()

	pythonPath := ResolvePythonPath()
	modelDir := ResolveModelDir()
	workerPath := ResolveWorkerScript()
	if pythonPath == "" || modelDir == "" || workerPath == "" {
		t.Skipf("local SigLIP 2 environment not installed (python=%q model=%q worker=%q)", pythonPath, modelDir, workerPath)
	}
	emb := NewSubprocessEmbedder(pythonPath, modelDir, workerPath)
	if !emb.Available() {
		t.Skip("resolved SigLIP 2 embedder reports unavailable")
	}
	defer emb.Close()
	if emb.ModelID() != DefaultModelID {
		t.Fatalf("default ModelID=%q want %q", emb.ModelID(), DefaultModelID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	info, err := emb.ModelInfo(ctx)
	if err != nil {
		t.Fatalf("worker ping failed: %v", err)
	}
	if info.ModelID != DefaultModelID || info.Dim != 768 || info.Device == "" || info.LogitScale <= 0 {
		t.Fatalf("unexpected model info: %+v", info)
	}

	dir := t.TempDir()
	redPath := filepath.Join(dir, "red_square.png")
	bluePath := filepath.Join(dir, "blue_circle.jpg")
	greenPath := filepath.Join(dir, "green_solid.png")
	writeSyntheticRedSquare(t, redPath)
	writeSyntheticBlueCircleJPEG(t, bluePath)
	writeSyntheticGreenSolid(t, greenPath)

	items := []ImageItem{
		{Key: "red", Paths: []string{redPath}},
		{Key: "blue", Paths: []string{bluePath}},
		{Key: "green", Paths: []string{greenPath}},
		{Key: "bad", Paths: []string{filepath.Join(dir, "missing.png")}},
		// Helper caps at 4 frames; invalid 5th path must be ignored.
		{Key: "multi", Paths: []string{redPath, redPath, redPath, redPath, filepath.Join(dir, "missing5.png")}},
	}
	results, err := emb.EmbedImages(ctx, items)
	if err != nil {
		t.Fatalf("EmbedImages failed: %v", err)
	}
	if len(results) != len(items) {
		t.Fatalf("results=%d want %d", len(results), len(items))
	}
	byKey := map[string]ImageResult{}
	for _, r := range results {
		byKey[r.Key] = r
	}
	if byKey["bad"].OK || byKey["bad"].Error == "" {
		t.Fatalf("missing image should fail per-item: %+v", byKey["bad"])
	}
	if !byKey["multi"].OK {
		t.Fatalf("multi-frame item should succeed (5th path ignored): %+v", byKey["multi"])
	}
	for _, key := range []string{"red", "blue", "green", "multi"} {
		r := byKey[key]
		if !r.OK || r.Dim != info.Dim || len(r.Vec) != info.Dim {
			t.Fatalf("%s result wrong: %+v", key, r)
		}
		var norm float64
		for _, v := range r.Vec {
			norm += float64(v) * float64(v)
		}
		if !approx(norm, 1, 1e-3) {
			t.Fatalf("%s vector not L2 normalized: %v", key, norm)
		}
	}

	texts := []string{"a red square", "a blue circle", "a solid green background"}
	textVecs, textInfo, err := emb.EmbedTexts(ctx, texts)
	if err != nil {
		t.Fatalf("EmbedTexts failed: %v", err)
	}
	if len(textVecs) != len(texts) || textInfo.LogitScale <= 0 {
		t.Fatalf("text result wrong: len=%d info=%+v", len(textVecs), textInfo)
	}
	for i, vec := range textVecs {
		if len(vec) != info.Dim {
			t.Fatalf("text %d dim=%d want %d", i, len(vec), info.Dim)
		}
		var norm float64
		for _, v := range vec {
			norm += float64(v) * float64(v)
		}
		if !approx(norm, 1, 1e-3) {
			t.Fatalf("text %d not normalized: %v", i, norm)
		}
	}
	for idx, key := range []string{"red", "blue", "green"} {
		imgVec := byKey[key].Vec
		bestIdx, bestSim := -1, -2.0
		for j, tv := range textVecs {
			sim := vision.CosineSimilarity(imgVec, tv)
			if sim > bestSim {
				bestSim = sim
				bestIdx = j
			}
		}
		if bestIdx != idx {
			sims := make([]float64, len(textVecs))
			for j, tv := range textVecs {
				sims[j] = vision.CosineSimilarity(imgVec, tv)
			}
			t.Fatalf("semantic ranking wrong for %s: best=%q want=%q sims=%v", key, texts[bestIdx], texts[idx], sims)
		}
	}
}
