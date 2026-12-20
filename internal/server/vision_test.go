package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"media-decision/internal/jobs"
	"media-decision/internal/protocol"
	"media-decision/internal/vision"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type serverFakeAnalyzer struct {
	mu      sync.Mutex
	avail   bool
	results map[string]vision.AnalyzeResult
	calls   int
}

func (a *serverFakeAnalyzer) Available() bool { return a != nil && a.avail }
func (a *serverFakeAnalyzer) Analyze(ctx context.Context, framePaths []string) (vision.AnalyzeResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return vision.AnalyzeResult{}, ctx.Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	if len(framePaths) == 0 {
		return vision.AnalyzeResult{}, fmt.Errorf("no frames")
	}
	key := filepath.Base(filepath.Dir(framePaths[0]))
	if res, ok := a.results[key]; ok {
		return res, nil
	}
	if res, ok := a.results["*"]; ok {
		return res, nil
	}
	return vision.AnalyzeResult{}, fmt.Errorf("no synthetic result for %s", key)
}
func (a *serverFakeAnalyzer) Close() error { return nil }

type serverFramePaths struct{}

func (serverFramePaths) FramePaths(key string) ([]string, error) {
	return []string{filepath.Join("/synthetic", key, "0.jpg")}, nil
}

func createVisionSource(t *testing.T, e *testEnv, name string) protocol.Source {
	t.Helper()
	rec := e.do("POST", "/api/v1/sources", map[string]any{
		"name": name, "kind": protocol.SourceKindLocal, "root_path": t.TempDir(),
	}, nil)
	mustStatus(t, rec, httpStatusCreated)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)
	return src
}

const httpStatusCreated = 201

func seedVisionAsset(t *testing.T, ctx context.Context, e *testEnv, sourceID, name, fp, previewKey string, takenAt int64) int64 {
	t.Helper()
	id, err := e.st.UpsertAsset(ctx, sourceID, protocol.AssetInput{
		AssetKey: name, RelPath: name, Filename: name, MediaType: protocol.MediaTypeImage,
		Size: 100, Fingerprint: fp, PreviewKey: previewKey, TakenAt: takenAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func makeVisionResult(person, face int, ocr string, vec []float32, sharpness, brightness float64) vision.AnalyzeResult {
	return vision.AnalyzeResult{
		PersonCount: person, FaceCount: face, MaxFaceArea: 0.1, Sharpness: sharpness, Brightness: brightness,
		OCRText: ocr, FeatureDim: len(vec),
		FeatureVecB64: base64.StdEncoding.EncodeToString(vision.EncodeFloat32s(vec)),
	}
}

func TestVisionStatusReindexUnavailableAndValidation(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, defaultRT(t))
	src := createVisionSource(t, e, "vision-off")
	seedVisionAsset(t, ctx, e, src.ID, "a.jpg", "fp-a", "pk-a", 100)

	rec := e.do("GET", "/api/v1/sources/"+src.ID+"/vision/status", nil, nil)
	mustStatus(t, rec, 200)
	var st protocol.VisionStatus
	decodeJSONBody(t, rec, &st)
	if st.Available || st.Running || st.Total != 1 || st.Indexed != 0 {
		t.Fatalf("unexpected disabled vision status: %+v", st)
	}

	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/vision/reindex", nil, nil)
	mustStatus(t, rec, 503)
	var errBody struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	decodeJSONBody(t, rec, &errBody)
	if errBody.Error.Type != "vision_unavailable" {
		t.Fatalf("error type=%q want vision_unavailable body=%s", errBody.Error.Type, rec.Body.String())
	}

	// Missing source returns 404 for both endpoints.
	rec = e.do("GET", "/api/v1/sources/missing-source/vision/status", nil, nil)
	mustStatus(t, rec, 404)
	rec = e.do("POST", "/api/v1/sources/missing-source/vision/reindex", nil, nil)
	mustStatus(t, rec, 404)

	// An indexer with a disabled analyzer must still be unavailable and 503.
	e.srv.VisionIndexer = vision.NewIndexer(e.st, serverFramePaths{}, vision.NewDisabledAnalyzer(), e.broker)
	rec = e.do("GET", "/api/v1/sources/"+src.ID+"/vision/status", nil, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &st)
	if st.Available {
		t.Fatalf("disabled analyzer reported available: %+v", st)
	}
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/vision/reindex", nil, nil)
	mustStatus(t, rec, 503)
}

func TestVisionReindexIndexesAssetsSearchAndSimilarRescue(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, defaultRT(t))
	src := createVisionSource(t, e, "vision-on")

	rec := e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var active protocol.RuleSet
	decodeJSONBody(t, rec, &active)

	type seedDef struct {
		name  string
		fp    string
		key   string
		taken int64
		res   vision.AnalyzeResult
		state string
		score int
	}
	defs := []seedDef{
		{"meeting.jpg", "fp1", "pk1", 100, makeVisionResult(2, 2, "会议纪要 Project Alpha", []float32{1, 0, 0}, 0.82, 0.71), protocol.StatusKept, 90},
		{"portrait.jpg", "fp2", "pk2", 101, makeVisionResult(2, 1, "", []float32{0.95, 0.3, 0}, 0.66, 0.52), protocol.StatusReview, 55},
		{"invoice.jpg", "fp3", "pk3", 102, makeVisionResult(0, 0, "发票 Invoice 123", []float32{0, 1, 0}, 0.73, 0.88), protocol.StatusFiltered, 20},
		{"poster.jpg", "fp4", "pk4", 103, makeVisionResult(1, 0, "Project Alpha 海报", []float32{0, 0, 1}, 0.61, 0.44), protocol.StatusKept, 85},
		{"candidate.jpg", "fp5", "pk5", 104, makeVisionResult(1, 1, "", []float32{0.9, 0.435, 0}, 0.58, 0.49), protocol.StatusFiltered, 30},
		{"kept-similar.jpg", "fp6", "pk6", 105, makeVisionResult(0, 0, "logo", []float32{1, 0, 0}, 0.6, 0.5), protocol.StatusKept, 88},
		{"review-similar.jpg", "fp7", "pk7", 106, makeVisionResult(1, 0, "poster", []float32{0.99, 0.14, 0}, 0.64, 0.56), protocol.StatusReview, 50},
	}
	ids := make([]int64, len(defs))
	results := map[string]vision.AnalyzeResult{}
	for i, d := range defs {
		ids[i] = seedVisionAsset(t, ctx, e, src.ID, d.name, d.fp, d.key, d.taken)
		results[d.key] = d.res
		if i == 0 {
			// Seed asset is a manual kept sample for auto-seeded rescue.
			if err := e.st.OverrideDecision(ctx, ids[i], src.ID, active.ID, active.Signature, d.fp, protocol.StatusKept, "manual"); err != nil {
				t.Fatal(err)
			}
			continue
		}
		sc := d.score
		if err := e.st.UpsertDecision(ctx, &protocol.Decision{
			AssetID: ids[i], SourceID: src.ID, RuleSetID: active.ID, RuleSignature: active.Signature,
			AssetFingerprint: d.fp, Status: d.state, MatchScore: &sc,
			Scores: map[string]float64{"matches_brief": float64(sc)},
		}); err != nil {
			t.Fatal(err)
		}
	}

	analyzer := &serverFakeAnalyzer{avail: true, results: results}
	e.srv.VisionIndexer = vision.NewIndexer(e.st, serverFramePaths{}, analyzer, e.broker)
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/vision/reindex", nil, nil)
	mustStatus(t, rec, 200)
	var started protocol.VisionStatus
	decodeJSONBody(t, rec, &started)
	if !started.Available || started.Total != len(defs) {
		t.Fatalf("reindex response unexpected: %+v", started)
	}

	deadline := time.Now().Add(5 * time.Second)
	var status protocol.VisionStatus
	for {
		rec = e.do("GET", "/api/v1/sources/"+src.ID+"/vision/status", nil, nil)
		mustStatus(t, rec, 200)
		decodeJSONBody(t, rec, &status)
		if status.Available && !status.Running && status.Indexed == len(defs) && status.Total == len(defs) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("vision indexing did not finish: %+v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status.WithPeople != 5 || status.WithText != 5 {
		t.Fatalf("vision aggregate counts wrong: %+v", status)
	}
	col.wait(t, 2*time.Second, func(events []protocol.SSEEvent) bool {
		for _, ev := range events {
			if ev.Type != "vision.indexing" || ev.SourceID != src.ID {
				continue
			}
			var payload struct {
				Running bool `json:"running"`
				Indexed int  `json:"indexed"`
				Total   int  `json:"total"`
			}
			if json.Unmarshal(ev.Data, &payload) == nil && !payload.Running && payload.Indexed == len(defs) && payload.Total == len(defs) {
				return true
			}
		}
		return false
	})

	// Asset detail exposes Vision metadata.
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d", ids[0]), nil, nil)
	mustStatus(t, rec, 200)
	var detail protocol.Asset
	decodeJSONBody(t, rec, &detail)
	if detail.Vision == nil || detail.Vision.PersonCount != 2 || detail.Vision.FaceCount != 2 ||
		detail.Vision.OCRText != "会议纪要 Project Alpha" || !detail.Vision.HasEmbedding || detail.Vision.FeatureDim != 3 ||
		detail.Vision.Sharpness <= 0 || detail.Vision.Brightness <= 0 {
		t.Fatalf("asset detail vision metadata wrong: %+v", detail.Vision)
	}

	// OCR search + Vision pre-filter query parameters.
	search := func(params url.Values, wantNames ...string) {
		t.Helper()
		params.Set("source_id", src.ID)
		params.Set("page_size", "50")
		params.Set("sort", "name_asc")
		rec := e.do("GET", "/api/v1/assets?"+params.Encode(), nil, nil)
		mustStatus(t, rec, 200)
		var page protocol.AssetPage
		decodeJSONBody(t, rec, &page)
		got := make([]string, 0, len(page.Items))
		for _, it := range page.Items {
			got = append(got, it.Filename)
		}
		if strings.Join(got, ",") != strings.Join(wantNames, ",") {
			t.Fatalf("query %v got %v want %v", params, got, wantNames)
		}
	}
	search(url.Values{"q": {"会议"}}, "meeting.jpg")
	search(url.Values{"q": {"Project Alpha"}}, "meeting.jpg", "poster.jpg")
	search(url.Values{"vision_filter": {"has_people"}}, "candidate.jpg", "meeting.jpg", "portrait.jpg", "poster.jpg", "review-similar.jpg")
	search(url.Values{"vision_filter": {"multi_people"}}, "meeting.jpg", "portrait.jpg")
	search(url.Values{"vision_filter": {"has_text"}}, "invoice.jpg", "kept-similar.jpg", "meeting.jpg", "poster.jpg", "review-similar.jpg")

	rescue := func(body map[string]any) (int, []map[string]any) {
		t.Helper()
		rec := e.do("POST", "/api/v1/assets/similar-rescue", body, nil)
		mustStatus(t, rec, 200)
		var out struct {
			SeedsCount int              `json:"seeds_count"`
			Matches    []map[string]any `json:"matches"`
		}
		decodeJSONBody(t, rec, &out)
		return out.SeedsCount, out.Matches
	}
	seeds, matches := rescue(map[string]any{
		"source_id": src.ID, "seed_asset_ids": []int64{ids[0]},
	})
	if seeds != 1 || len(matches) != 3 {
		t.Fatalf("similar rescue seeds=%d matches=%d want 1/3: %+v", seeds, len(matches), matches)
	}
	gotOrder := []int64{int64(matches[0]["asset_id"].(float64)), int64(matches[1]["asset_id"].(float64)), int64(matches[2]["asset_id"].(float64))}
	wantOrder := []int64{ids[6], ids[1], ids[4]}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("similar rescue order=%v want %v (matches=%+v)", gotOrder, wantOrder, matches)
		}
	}
	if matches[0]["filename"] != "review-similar.jpg" || matches[0]["status"] != protocol.StatusReview ||
		matches[0]["similarity"].(float64) < 0.98 {
		t.Fatalf("top rescue match metadata wrong: %+v", matches[0])
	}
	if matches[1]["status"] != protocol.StatusReview || matches[1]["ocr_text"] != "" || int(matches[1]["person_count"].(float64)) != 2 {
		t.Fatalf("pending rescue match metadata wrong: %+v", matches[1])
	}

	// Auto-seed from manual kept assets when seed_asset_ids is omitted.
	seeds2, matches2 := rescue(map[string]any{"source_id": src.ID})
	if seeds2 != 1 || len(matches2) != len(matches) {
		t.Fatalf("auto-seeded rescue seeds=%d matches=%d", seeds2, len(matches2))
	}
	// Higher threshold + limit.
	_, limited := rescue(map[string]any{
		"source_id": src.ID, "seed_asset_ids": []int64{ids[0]},
		"min_similarity": 0.98, "limit": 1,
	})
	if len(limited) != 1 || int64(limited[0]["asset_id"].(float64)) != ids[6] {
		t.Fatalf("min_similarity/limit filtering wrong: %+v", limited)
	}
	// Explicit kept-only status filter returns the kept-but-similar asset (and not the seed).
	_, keptOnly := rescue(map[string]any{
		"source_id": src.ID, "seed_asset_ids": []int64{ids[0]},
		"include_statuses": []string{protocol.StatusKept},
	})
	if len(keptOnly) != 1 || int64(keptOnly[0]["asset_id"].(float64)) != ids[5] {
		t.Fatalf("include_statuses filter wrong: %+v", keptOnly)
	}
	// Seed without an embedding yields no matches.
	noEmb := seedVisionAsset(t, ctx, e, src.ID, "no-embed.jpg", "fp-no-emb", "pk-no-emb", 200)
	seeds3, matches3 := rescue(map[string]any{"source_id": src.ID, "seed_asset_ids": []int64{noEmb}})
	if seeds3 != 0 || len(matches3) != 0 {
		t.Fatalf("seed without embedding should yield 0/0: %d/%+v", seeds3, matches3)
	}
	// Validation errors.
	rec = e.do("POST", "/api/v1/assets/similar-rescue", map[string]any{}, nil)
	mustStatus(t, rec, 400)
	rec = e.do("POST", "/api/v1/assets/similar-rescue", map[string]any{"source_id": "missing"}, nil)
	mustStatus(t, rec, 404)
}

func TestScanEnqueuesVisionIndexing(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, defaultRT(t))
	dir := t.TempDir()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x * 10), G: uint8(y * 10), B: 120, A: 255})
		}
	}
	f, err := os.Create(filepath.Join(dir, "synthetic.png"))
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// Create source through API (normalizes root path).
	rec := e.do("POST", "/api/v1/sources", map[string]any{
		"name": "scan-vision", "kind": protocol.SourceKindLocal, "root_path": dir,
	}, nil)
	mustStatus(t, rec, httpStatusCreated)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)

	analyzer := &serverFakeAnalyzer{avail: true, results: map[string]vision.AnalyzeResult{
		"*": makeVisionResult(0, 0, "", []float32{1, 0}, 0.5, 0.5),
	}}
	e.srv.VisionIndexer = vision.NewIndexer(e.st, serverFramePaths{}, analyzer, e.broker)
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/scan", nil, nil)
	mustStatus(t, rec, 200)
	_ = ctx
	col.wait(t, 3*time.Second, func(events []protocol.SSEEvent) bool {
		for _, ev := range events {
			if ev.Type == "vision.indexing" && ev.SourceID == src.ID {
				return true
			}
		}
		return false
	})
	// Ensure the fake broker event used the real jobs broker type path.
	var _ *jobs.Broker = e.broker
}
