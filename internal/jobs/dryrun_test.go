package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"media-decision/internal/decision"
	"media-decision/internal/protocol"
	"sync"
	"testing"
	"time"
)

type dryRunPreviewer struct {
	mu           sync.Mutex
	framesByPath map[string][]string
	framesByKey  map[string][]string
	failKeys     map[string]bool
	lastWidth    int
	framesCalls  int
}

func (p *dryRunPreviewer) Frames(ctx context.Context, path string, w, n int) (string, []string, float64, error) {
	p.mu.Lock()
	p.framesCalls++
	p.lastWidth = w
	frames := append([]string(nil), p.framesByPath[path]...)
	p.mu.Unlock()
	if len(frames) == 0 {
		return "", nil, 0, errors.New("no preview frames")
	}
	return "dry-key-" + path, frames, 1.5, nil
}

func (p *dryRunPreviewer) ReadFrames(key string) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failKeys[key] {
		return nil, errors.New("preview failed")
	}
	return append([]string(nil), p.framesByKey[key]...), nil
}

type dryRunEngine struct {
	mu      sync.Mutex
	scores  map[int64]map[string]float64
	errFor  map[int64]error
	frames  map[int64][]string
	seen    []int64
	active  int
	maxAct  int
	block   bool
	started chan struct{}
	once    sync.Once
}

func (e *dryRunEngine) Evaluate(ctx context.Context, a protocol.Asset, rs protocol.RuleSet, frames []string) (map[string]float64, json.RawMessage, int, int, error) {
	e.mu.Lock()
	e.seen = append(e.seen, a.ID)
	e.frames[a.ID] = append([]string(nil), frames...)
	e.active++
	if e.active > e.maxAct {
		e.maxAct = e.active
	}
	block := e.block
	e.mu.Unlock()
	if block {
		e.once.Do(func() {
			if e.started != nil {
				close(e.started)
			}
		})
		select {
		case <-ctx.Done():
			e.mu.Lock()
			e.active--
			e.mu.Unlock()
			return nil, nil, 0, 0, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	e.mu.Lock()
	e.active--
	err := e.errFor[a.ID]
	scores := map[string]float64{}
	for k, v := range e.scores[a.ID] {
		scores[k] = v
	}
	e.mu.Unlock()
	if err != nil {
		return nil, nil, 0, 0, err
	}
	if len(scores) == 0 {
		scores["matches_brief"] = 80
	}
	return scores, json.RawMessage(`{"dry":true}`), 7, 3, nil
}

func TestEvaluateDryRunPreservesOrderAppliesRuleDownscalesAndHasNoSideEffects(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "dry-src")
	rawIDs := addAssets(t, ctx, st, "dry-src", protocol.SourceKindLocal, 4)
	// Input order deliberately differs from ID/taken order.
	assets := make([]protocol.Asset, 0, len(rawIDs))
	for _, id := range []int64{rawIDs[3], rawIDs[0], rawIDs[2], rawIDs[1]} {
		a, err := st.GetAsset(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		assets = append(assets, *a)
	}
	big := resizeTestDataURL("png", resizeTestImageBytes(t, "png", 640, 480))
	pv := &dryRunPreviewer{framesByPath: map[string][]string{}}
	for _, a := range assets {
		pv.framesByPath[a.AbsPath] = []string{big}
	}
	rule := protocol.RuleSet{
		ID: "dry-rule", Name: "试跑规则", Brief: "dry",
		Checks: []protocol.Check{
			{Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true},
			{Name: "has_watermark", Label: "水印", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "WATERMARK"},
		},
		KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65,
		Routing: &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted},
	}
	eng := &dryRunEngine{
		scores: map[int64]map[string]float64{
			rawIDs[3]: {"matches_brief": 88, "has_watermark": 5},
			rawIDs[0]: {"matches_brief": 50, "has_watermark": 5},
			rawIDs[2]: {"matches_brief": 20, "has_watermark": 5},
			rawIDs[1]: {"matches_brief": 80, "has_watermark": 80},
		},
		errFor: map[int64]error{},
		frames: map[int64][]string{},
	}
	broker := NewBroker()
	ch, unsub := broker.Subscribe()
	defer unsub()
	col := collect(ch)
	r := NewRunner(st, broker, pv)
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }

	cfg := protocol.Settings{Concurrency: 4, FrameCount: 2, MaxWidth: 256}
	results := r.EvaluateDryRun(ctx, &protocol.Source{ID: "dry-src", Kind: protocol.SourceKindLocal}, rule, assets, cfg)
	if len(results) != 4 {
		t.Fatalf("len(results)=%d want 4", len(results))
	}
	// Input order preserved.
	for i, a := range assets {
		if results[i].AssetID != a.ID || results[i].Filename != a.Filename || results[i].MediaType != a.MediaType {
			t.Fatalf("result %d order mismatch: %+v want asset %d", i, results[i], a.ID)
		}
	}
	// ApplyRoutingRule applied: kept, review, filtered, and watermark exclude veto -> filtered.
	wantStatus := []string{protocol.StatusKept, protocol.StatusReview, protocol.StatusFiltered, protocol.StatusFiltered}
	wantScore := []int{88, 50, 20, 80}
	for i := range results {
		if results[i].PreviewStatus != wantStatus[i] || results[i].PreviewScore == nil || *results[i].PreviewScore != wantScore[i] {
			t.Fatalf("result %d status/score=%q/%v want %q/%d (%+v)", i, results[i].PreviewStatus, results[i].PreviewScore, wantStatus[i], wantScore[i], results[i])
		}
	}
	if results[0].PreviewReasonTag != "HIGH MATCH" || results[1].PreviewReasonTag != "BORDERLINE" ||
		results[2].PreviewReasonTag != "OFF-BRIEF" || results[3].PreviewReasonTag != "WATERMARK" {
		t.Fatalf("reason tags wrong: %q %q %q %q", results[0].PreviewReasonTag, results[1].PreviewReasonTag, results[2].PreviewReasonTag, results[3].PreviewReasonTag)
	}
	if results[0].Scores["matches_brief"] != 88 || results[3].Scores["has_watermark"] != 80 {
		t.Fatalf("scores not copied into results: %+v %+v", results[0].Scores, results[3].Scores)
	}
	// Local previewer received >=512 width, and model frames were downscaled to 256 long edge.
	pv.mu.Lock()
	lastWidth := pv.lastWidth
	pv.mu.Unlock()
	if lastWidth != 512 {
		t.Fatalf("previewer width=%d want >=512", lastWidth)
	}
	eng.mu.Lock()
	framesForOrdered := append([]string(nil), eng.frames[assets[0].ID]...)
	maxAct := eng.maxAct
	uniqueSeen := len(eng.seen)
	eng.mu.Unlock()
	if len(framesForOrdered) == 0 {
		t.Fatal("engine received no frames")
	}
	w, h, format := resizeTestDecodeDims(t, framesForOrdered[0])
	if format != "jpeg" || w != 256 || h != 192 {
		t.Fatalf("downscaled frame dims=%dx%d %s want 256x192 jpeg", w, h, format)
	}
	if uniqueSeen != 4 {
		t.Fatalf("engine seen=%d assets want 4", uniqueSeen)
	}
	if maxAct > 2 {
		t.Fatalf("dry-run concurrency=%d want <=2", maxAct)
	}
	// No decisions were written under the candidate rule (nor any other).
	var decisionCount int
	if err := st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions`).Scan(&decisionCount); err != nil {
		t.Fatal(err)
	}
	if decisionCount != 0 {
		t.Fatalf("dry-run wrote %d decisions, want 0", decisionCount)
	}
	// No SSE events were published.
	time.Sleep(40 * time.Millisecond)
	if ev := col.snapshot(); len(ev) != 0 {
		t.Fatalf("dry-run published SSE events: %+v", ev)
	}
}

func TestEvaluateDryRunMobileFramesErrorAndCancel(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.CreateSource(ctx, &protocol.Source{ID: "dry-mob", Name: "dry-mob", Kind: protocol.SourceKindMobile}); err != nil {
		t.Fatal(err)
	}
	id1, err := st.UpsertAsset(ctx, "dry-mob", protocol.AssetInput{
		AssetKey: "a1.jpg", RelPath: "a1.jpg", Filename: "a1.jpg", MediaType: protocol.MediaTypeImage,
		Size: 100, Fingerprint: "fp1", PreviewKey: "k1",
	})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := st.UpsertAsset(ctx, "dry-mob", protocol.AssetInput{
		AssetKey: "a2.jpg", RelPath: "a2.jpg", Filename: "a2.jpg", MediaType: protocol.MediaTypeImage,
		Size: 100, Fingerprint: "fp2", PreviewKey: "bad-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := []int64{id1, id2}
	assets := make([]protocol.Asset, 0, len(ids))
	for _, id := range ids {
		a, _ := st.GetAsset(ctx, id)
		assets = append(assets, *a)
	}
	pv := &dryRunPreviewer{
		framesByKey: map[string][]string{"k1": {"f0", "f1", "f2", "f3"}},
		failKeys:    map[string]bool{"bad-key": true},
	}
	eng := &dryRunEngine{
		scores: map[int64]map[string]float64{ids[0]: {"matches_brief": 90}, ids[1]: {"matches_brief": 50}},
		errFor: map[int64]error{}, frames: map[int64][]string{},
	}
	r := NewRunner(st, NewBroker(), pv)
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
	rule := protocol.RuleSet{Checks: []protocol.Check{{Name: "matches_brief", Type: protocol.CheckTypeYesNo, Enabled: true}}, KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65}
	results := r.EvaluateDryRun(ctx, &protocol.Source{ID: "dry-mob", Kind: protocol.SourceKindMobile}, rule, assets, protocol.Settings{Concurrency: 2, FrameCount: 2, MaxWidth: 256})
	if len(results) != 2 {
		t.Fatalf("len=%d want 2", len(results))
	}
	if results[0].PreviewStatus != protocol.StatusKept || results[0].PreviewScore == nil || *results[0].PreviewScore != 90 {
		t.Fatalf("mobile result 0 wrong: %+v", results[0])
	}
	if results[1].PreviewStatus != protocol.StatusError || results[1].ErrorMsg == "" {
		t.Fatalf("mobile missing preview should be error result: %+v", results[1])
	}

	// Cancellation mid-run stops promptly and marks unfinished items canceled.
	blockEng := &dryRunEngine{
		scores: map[int64]map[string]float64{}, errFor: map[int64]error{},
		frames: map[int64][]string{}, block: true, started: make(chan struct{}),
	}
	r.EngineFactory = func(protocol.Settings) decision.Engine { return blockEng }
	cctx, cancel := context.WithCancel(context.Background())
	canceledCh := make(chan []DryRunItemResult, 1)
	go func() {
		canceledCh <- r.EvaluateDryRun(cctx, &protocol.Source{ID: "dry-mob", Kind: protocol.SourceKindMobile}, rule, assets, protocol.Settings{Concurrency: 1})
	}()
	select {
	case <-blockEng.started:
	case <-time.After(2 * time.Second):
		t.Fatal("dry-run engine did not start")
	}
	cancel()
	select {
	case res := <-canceledCh:
		if len(res) != 2 {
			t.Fatalf("canceled results len=%d want 2", len(res))
		}
		for i, it := range res {
			if it.PreviewStatus != protocol.StatusError || it.ErrorMsg != "试跑已取消" {
				t.Fatalf("canceled result %d wrong: %+v", i, it)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("EvaluateDryRun did not stop after cancel")
	}
	var decisionCount int
	if err := st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions`).Scan(&decisionCount); err != nil {
		t.Fatal(err)
	}
	if decisionCount != 0 {
		t.Fatalf("canceled dry-run wrote %d decisions", decisionCount)
	}
}
