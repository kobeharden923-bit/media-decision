package vision

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func approx(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func TestEncodeDecodeCosineAndRankSimilarity(t *testing.T) {
	raw := EncodeFloat32s([]float32{3, 4})
	if len(raw) != 8 {
		t.Fatalf("encoded len=%d want 8", len(raw))
	}
	decoded := DecodeFloat32s(raw)
	if len(decoded) != 2 || !approx(float64(decoded[0]), 0.6, 1e-5) || !approx(float64(decoded[1]), 0.8, 1e-5) {
		t.Fatalf("decoded normalization wrong: %v", decoded)
	}
	if got := CosineSimilarity(decoded, []float32{0.6, 0.8}); !approx(got, 1, 1e-5) {
		t.Fatalf("cosine identical=%v want 1", got)
	}
	if got := CosineSimilarity([]float32{1, 0}, []float32{0, 1}); !approx(got, 0, 1e-5) {
		t.Fatalf("cosine orthogonal=%v want 0", got)
	}
	if got := CosineSimilarity([]float32{1, 0}, []float32{1, 0, 0}); got != 0 {
		t.Fatalf("mismatched dims cosine=%v want 0", got)
	}
	if got := DecodeFloat32s([]byte{1, 2, 3}); len(got) != 0 {
		t.Fatalf("partial bytes decode should be empty, got %v", got)
	}
	if DecodeFeatureVecBytes("not-base64!!!") != nil {
		t.Fatal("invalid base64 should decode to nil")
	}

	seeds := [][]float32{{1, 0, 0}, {0, 1, 0}}
	cands := []EmbeddingCandidate{
		{AssetID: 5, Vec: []float32{0.96, 0.28, 0}},
		{AssetID: 2, Vec: []float32{1, 0, 0}},
		{AssetID: 3, Vec: []float32{0.8, 0.6, 0}},
		{AssetID: 4, Vec: []float32{0, 1, 0}},
	}
	matches := RankSimilarAssets(seeds, cands, map[int64]bool{4: true}, 0.78, 2)
	if len(matches) != 2 || matches[0].AssetID != 2 || matches[1].AssetID != 5 {
		t.Fatalf("ranked matches wrong: %+v", matches)
	}
	if !approx(matches[0].Similarity, 1, 1e-5) || !approx(matches[1].Similarity, 0.96, 1e-5) {
		t.Fatalf("similarity scores wrong: %+v", matches)
	}
	if out := RankSimilarAssets(seeds, cands, map[int64]bool{4: true}, 0.99, 10); len(out) != 1 || out[0].AssetID != 2 {
		t.Fatalf("threshold filtering wrong: %+v", out)
	}
	if out := RankSimilarAssets(nil, cands, nil, 0.5, 10); len(out) != 0 {
		t.Fatalf("empty seeds should return no matches: %+v", out)
	}
}

func TestClusterBurstAssetsDeterministicAndSharpestRepresentative(t *testing.T) {
	items := []BurstCandidate{
		{AssetID: 1, TakenAt: 100, Sharpness: 0.3, Vec: []float32{1, 0, 0}},
		{AssetID: 2, TakenAt: 102, Sharpness: 0.9, Vec: []float32{0.999, 0.01, 0}},
		{AssetID: 3, TakenAt: 105, Sharpness: 0.5, Vec: []float32{0.998, 0.02, 0}},
		// Same time but visually different -> separate group.
		{AssetID: 4, TakenAt: 110, Sharpness: 0.8, Vec: []float32{0, 1, 0}},
		// Similar vector but >8s after previous -> separate group.
		{AssetID: 5, TakenAt: 130, Sharpness: 0.7, Vec: []float32{1, 0, 0}},
	}
	groups := ClusterBurstAssets(items, 8, 0.94)
	if len(groups) != 3 {
		t.Fatalf("groups=%d want 3: %+v", len(groups), groups)
	}
	first := groups[0]
	if first.RepresentativeID != 2 || len(first.Members) != 3 {
		t.Fatalf("first burst group wrong: %+v", first)
	}
	if first.AssetIDs[0] != 1 || first.AssetIDs[1] != 2 || first.AssetIDs[2] != 3 {
		t.Fatalf("members not deterministic time order: %+v", first.Members)
	}
	seen := map[int64]int{}
	for _, g := range groups {
		for _, id := range g.Members {
			seen[id]++
		}
	}
	for _, c := range items {
		if seen[c.AssetID] != 1 {
			t.Fatalf("asset %d appears %d times, want exactly once", c.AssetID, seen[c.AssetID])
		}
	}
}

func writeSyntheticPNG(t *testing.T, path string, w, h int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			// High-contrast checkerboard with a color gradient produces
			// non-trivial brightness and sharpness without any external assets.
			c := color.RGBA{R: uint8((x * 4) % 256), G: uint8((y * 4) % 256), B: 180, A: 255}
			if (x/8+y/8)%2 == 0 {
				c = color.RGBA{R: 240, G: 240, B: 240, A: 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestSubprocessAnalyzerSyntheticFramesAndPing(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Apple Vision helper is macOS-only")
	}
	helper, err := filepath.Abs(filepath.Join("..", "..", "bin", "vision-helper"))
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(helper); err != nil || st.IsDir() || st.Mode().Perm()&0o111 == 0 {
		t.Skipf("vision helper not built at %s; run scripts/build-vision-helper.sh", helper)
	}

	cmd := exec.Command(helper)
	cmd.Stdin = bytes.NewBufferString(`{"op":"ping","id":"p1"}` + "\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ping helper: %v", err)
	}
	var ping struct {
		ID       string `json:"id"`
		OK       bool   `json:"ok"`
		Version  string `json:"version"`
		Platform string `json:"platform"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &ping); err != nil {
		t.Fatalf("decode ping: %v (%s)", err, out)
	}
	if ping.ID != "p1" || !ping.OK || ping.Platform != "darwin-vision" || ping.Version == "" {
		t.Fatalf("unexpected ping response: %+v", ping)
	}

	dir := t.TempDir()
	frame := filepath.Join(dir, "synthetic.png")
	writeSyntheticPNG(t, frame, 96, 80)

	analyzer := NewSubprocessAnalyzer(helper)
	if !analyzer.Available() {
		t.Fatalf("analyzer should be available for %s", helper)
	}
	defer analyzer.Close()
	// Helper caps at 4 frames, so an invalid 5th path must be ignored.
	res, err := analyzer.Analyze(context.Background(), []string{frame, frame, frame, frame, filepath.Join(dir, "missing.png")})
	if err != nil {
		t.Fatalf("analyze synthetic frames: %v", err)
	}
	if res.FeatureDim <= 0 || res.FeatureVecB64 == "" {
		t.Fatalf("missing feature vector: %+v", res)
	}
	vec := DecodeFloat32s(DecodeFeatureVecBytes(res.FeatureVecB64))
	if len(vec) != res.FeatureDim {
		t.Fatalf("feature vector dim mismatch: decoded=%d reported=%d", len(vec), res.FeatureDim)
	}
	var norm float64
	for _, v := range vec {
		norm += float64(v) * float64(v)
	}
	if !approx(norm, 1, 1e-3) {
		t.Fatalf("feature vector not L2-normalized: norm=%v", norm)
	}
	if res.Brightness <= 0 || res.Sharpness <= 0 {
		t.Fatalf("expected non-zero image stats: %+v", res)
	}
	if !analyzer.Available() {
		t.Fatal("analyzer should remain available after successful request")
	}

	// Two concurrent requests exercise the 2-process pool.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := analyzer.Analyze(context.Background(), []string{frame})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent analyze failed: %v", err)
		}
	}
	if err := analyzer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := analyzer.Analyze(context.Background(), []string{frame}); err == nil {
		t.Fatal("analyze after Close should fail")
	}
}

func TestSubprocessAnalyzerUnavailableAndDisabled(t *testing.T) {
	if runtime.GOOS == "darwin" {
		a := NewSubprocessAnalyzer(filepath.Join(t.TempDir(), "missing-helper"))
		if a.Available() {
			t.Fatal("missing helper must report unavailable")
		}
		if _, err := a.Analyze(context.Background(), nil); err == nil {
			t.Fatal("unavailable analyzer must return error")
		}
	}
	disabled := NewDisabledAnalyzer()
	if disabled.Available() {
		t.Fatal("disabled analyzer must report unavailable")
	}
	if _, err := disabled.Analyze(context.Background(), nil); err == nil {
		t.Fatal("disabled analyzer Analyze must return error")
	}
	if err := disabled.Close(); err != nil {
		t.Fatal(err)
	}
}

type fakeAnalyzer struct {
	mu       sync.Mutex
	avail    bool
	calls    []string
	failNext bool
	result   AnalyzeResult
}

func (f *fakeAnalyzer) Available() bool { return f != nil && f.avail }
func (f *fakeAnalyzer) Analyze(ctx context.Context, framePaths []string) (AnalyzeResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return AnalyzeResult{}, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, framePaths...)
	if f.failNext {
		f.failNext = false
		return AnalyzeResult{}, context.DeadlineExceeded
	}
	return f.result, nil
}
func (f *fakeAnalyzer) Close() error { return nil }
func (f *fakeAnalyzer) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeFramePaths struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeFramePaths) FramePaths(key string) ([]string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, key)
	f.mu.Unlock()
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

func TestIndexerIndexesNewAndStaleVisionRowsAndPublishesSSE(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateSource(ctx, &protocol.Source{ID: "s1", Name: "src", Kind: protocol.SourceKindLocal}); err != nil {
		t.Fatal(err)
	}
	a1, err := st.UpsertAsset(ctx, "s1", protocol.AssetInput{
		AssetKey: "a1.jpg", RelPath: "a1.jpg", Filename: "a1.jpg", MediaType: protocol.MediaTypeImage,
		Size: 10, Fingerprint: "fp1", PreviewKey: "pk1",
	})
	if err != nil {
		t.Fatal(err)
	}
	a2, err := st.UpsertAsset(ctx, "s1", protocol.AssetInput{
		AssetKey: "a2.jpg", RelPath: "a2.jpg", Filename: "a2.jpg", MediaType: protocol.MediaTypeImage,
		Size: 20, Fingerprint: "fp2", PreviewKey: "pk2",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Asset without preview must be excluded from local Vision indexing.
	if _, err := st.UpsertAsset(ctx, "s1", protocol.AssetInput{
		AssetKey: "nopreview.jpg", RelPath: "nopreview.jpg", Filename: "nopreview.jpg", MediaType: protocol.MediaTypeImage,
		Size: 30, Fingerprint: "fp3",
	}); err != nil {
		t.Fatal(err)
	}

	vec := []float32{0.2, 0.9, 0.3}
	analyzer := &fakeAnalyzer{
		avail: true,
		result: AnalyzeResult{
			PersonCount: 2, FaceCount: 2, MaxFaceArea: 0.12, Sharpness: 0.77, Brightness: 0.64,
			OCRText: "会议纪要\nProject Alpha", FeatureDim: len(vec),
			FeatureVecB64: base64.StdEncoding.EncodeToString(EncodeFloat32s(vec)),
		},
	}
	pv := &fakeFramePaths{}
	pub := &fakePublisher{}
	ix := NewIndexer(st, pv, analyzer, pub)
	defer ix.Close()
	// Duplicate enqueues must coalesce and not double-analyze assets.
	ix.EnqueueSource("s1")
	ix.EnqueueSource("s1")

	deadline := time.Now().Add(4 * time.Second)
	for {
		status := ix.Status(ctx, "s1")
		if status.Available && !status.Running && status.Indexed == 2 && status.Total == 3 && status.WithPeople == 2 && status.WithText == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("indexer did not finish: status=%+v pub=%d", status, len(pub.snapshot()))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if analyzer.callCount() != 2 {
		t.Fatalf("analyzer called with %d frames, want 2 (once per asset)", analyzer.callCount())
	}
	for _, id := range []int64{a1, a2} {
		vis, err := st.GetAssetVision(ctx, id)
		if err != nil {
			t.Fatalf("vision row missing for %d: %v", id, err)
		}
		if vis.PersonCount != 2 || vis.FaceCount != 2 || vis.OCRText == "" || !vis.HasEmbedding || vis.FeatureDim != len(vec) {
			t.Fatalf("unexpected vision row for %d: %+v", id, vis)
		}
	}
	embs, err := st.ListVisionEmbeddings(ctx, "s1")
	if err != nil || len(embs) != 2 {
		t.Fatalf("embeddings=%d err=%v", len(embs), err)
	}
	if got := CosineSimilarity(DecodeFloat32s(embs[0].FeatureVec), vec); !approx(got, 1, 1e-5) {
		t.Fatalf("stored embedding not normalized: cosine=%v", got)
	}

	// Changing fingerprint makes the previous Vision row stale and re-indexable.
	if _, err := st.UpsertAsset(ctx, "s1", protocol.AssetInput{
		AssetKey: "a1.jpg", RelPath: "a1.jpg", Filename: "a1.jpg", MediaType: protocol.MediaTypeImage,
		Size: 11, Fingerprint: "fp1-new", PreviewKey: "pk1",
	}); err != nil {
		t.Fatal(err)
	}
	unindexed, err := st.ListUnindexedVisionAssets(ctx, "s1", 10)
	if err != nil || len(unindexed) != 1 || unindexed[0].ID != a1 {
		t.Fatalf("stale vision row not re-queued: %+v err=%v", unindexed, err)
	}

	events := pub.snapshot()
	foundRunning, foundDone := false, false
	for _, e := range events {
		if e.Type != "vision.indexing" || e.SourceID != "s1" {
			continue
		}
		var payload struct {
			Running bool `json:"running"`
			Indexed int  `json:"indexed"`
			Total   int  `json:"total"`
		}
		if err := json.Unmarshal(e.Data, &payload); err != nil {
			t.Fatalf("decode vision.indexing payload: %v", err)
		}
		if payload.Running {
			foundRunning = true
		}
		if !payload.Running && payload.Indexed == 2 && payload.Total == 3 {
			foundDone = true
		}
	}
	if !foundRunning || !foundDone {
		t.Fatalf("missing vision.indexing SSE events: running=%v done=%v events=%+v", foundRunning, foundDone, events)
	}
}

func TestIndexerDisabledAnalyzerNoOps(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateSource(ctx, &protocol.Source{ID: "s1", Name: "src", Kind: protocol.SourceKindLocal}); err != nil {
		t.Fatal(err)
	}
	pub := &fakePublisher{}
	ix := NewIndexer(st, &fakeFramePaths{}, NewDisabledAnalyzer(), pub)
	defer ix.Close()
	ix.EnqueueSource("s1")
	time.Sleep(40 * time.Millisecond)
	if status := ix.Status(ctx, "s1"); status.Available || status.Running || status.Indexed != 0 {
		t.Fatalf("disabled indexer status unexpected: %+v", status)
	}
	if len(pub.snapshot()) != 0 {
		t.Fatalf("disabled indexer should not publish events: %+v", pub.snapshot())
	}
}

type blockingAnalyzer struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingAnalyzer) Available() bool { return true }
func (b *blockingAnalyzer) Analyze(ctx context.Context, framePaths []string) (AnalyzeResult, error) {
	b.once.Do(func() { close(b.started) })
	select {
	case <-b.release:
	case <-ctx.Done():
		return AnalyzeResult{}, ctx.Err()
	}
	vec := []float32{1, 0}
	return AnalyzeResult{FeatureDim: 2, FeatureVecB64: base64.StdEncoding.EncodeToString(EncodeFloat32s(vec))}, nil
}
func (b *blockingAnalyzer) Close() error { return nil }

func TestIndexerRequeuesWhenEnqueuedWhileRunning(t *testing.T) {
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
	analyzer := &blockingAnalyzer{started: make(chan struct{}), release: make(chan struct{})}
	pub := &fakePublisher{}
	ix := NewIndexer(st, &fakeFramePaths{}, analyzer, pub)
	defer ix.Close()
	ix.EnqueueSource("s1")
	select {
	case <-analyzer.started:
	case <-time.After(3 * time.Second):
		t.Fatal("analyzer did not start")
	}
	// New work arrives while the source is actively running: it must schedule a
	// follow-up pass instead of being dropped.
	ix.EnqueueSource("s1")
	close(analyzer.release)
	deadline := time.Now().Add(3 * time.Second)
	for {
		status := ix.Status(ctx, "s1")
		if status.Indexed == 1 && !status.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("indexer did not complete after requeue: %+v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Wait for the terminal done event after the follow-up pass.
	deadline = time.Now().Add(2 * time.Second)
	for {
		events := pub.snapshot()
		runningStarts, done := 0, false
		for _, e := range events {
			if e.Type != "vision.indexing" || e.SourceID != "s1" {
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
			t.Fatalf("expected follow-up running pass and final done event; runningStarts=%d done=%v events=%+v", runningStarts, done, events)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
