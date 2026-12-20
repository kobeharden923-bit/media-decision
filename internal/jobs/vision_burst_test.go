package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"media-decision/internal/decision"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"media-decision/internal/vision"
	"sync"
	"testing"
	"time"
)

type burstScoreEngine struct {
	mu          sync.Mutex
	defaultBase float64
	calls       map[int64]int
	total       int
	frameCounts map[int64]int
}

func newBurstScoreEngine(base float64) *burstScoreEngine {
	return &burstScoreEngine{defaultBase: base, calls: map[int64]int{}, frameCounts: map[int64]int{}}
}

func (e *burstScoreEngine) Evaluate(ctx context.Context, a protocol.Asset, rs protocol.RuleSet, frames []string) (map[string]float64, json.RawMessage, int, int, error) {
	if ctx.Err() != nil {
		return nil, nil, 0, 0, ctx.Err()
	}
	e.mu.Lock()
	e.calls[a.ID]++
	e.total++
	e.frameCounts[a.ID] = len(frames)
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
			scores[c.Name] = e.defaultBase / 25.0
		default:
			scores[c.Name] = e.defaultBase
		}
	}
	return scores, json.RawMessage(`{"answers":{}}`), 10, 2, nil
}

func (e *burstScoreEngine) snapshot() (total int, calls map[int64]int, frames map[int64]int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	calls = map[int64]int{}
	for k, v := range e.calls {
		calls[k] = v
	}
	frames = map[int64]int{}
	for k, v := range e.frameCounts {
		frames[k] = v
	}
	return e.total, calls, frames
}

func seedBurstAssets(t *testing.T, ctx context.Context, st *store.Store, sourceID string, times []int64, sharpness []float64, vecs [][]float32) []int64 {
	t.Helper()
	ids := make([]int64, 0, len(times))
	for i := range times {
		name := fmt.Sprintf("burst-%d.jpg", i+1)
		id, err := st.UpsertAsset(ctx, sourceID, protocol.AssetInput{
			AssetKey: name, AbsPath: "/synthetic/" + name, RelPath: name, Filename: name,
			MediaType: protocol.MediaTypeImage, Size: int64(100 + i), Fingerprint: fmt.Sprintf("bfp-%d", i+1),
			PreviewKey: fmt.Sprintf("bpk-%d", i+1), TakenAt: times[i],
		})
		if err != nil {
			t.Fatal(err)
		}
		feat := protocol.AssetVision{
			AssetID: id, SourceID: sourceID, AssetFingerprint: fmt.Sprintf("bfp-%d", i+1),
			PersonCount: 1, Sharpness: sharpness[i], Brightness: 0.5,
			FeatureDim: len(vecs[i]), HasEmbedding: true,
		}
		if err := st.UpsertAssetVision(ctx, feat, vision.EncodeFloat32s(vecs[i])); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func TestRunnerBurstSkipHighConfidenceRejectPropagates(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "burst-hi")
	ids := seedBurstAssets(t, ctx, st, "burst-hi",
		[]int64{100, 102, 105},
		[]float64{0.3, 0.9, 0.4},
		[][]float32{{1, 0, 0}, {0.999, 0.01, 0}, {0.998, 0.02, 0}},
	)
	// Asset index 1 is the sharpest -> burst representative.
	repID := ids[1]
	eng := newBurstScoreEngine(10) // <= RejectThreshold(35)-10 => high-confidence reject
	broker := NewBroker()
	r := NewRunner(st, broker, &mockPreviewer{})
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
	finished := make(chan string, 1)
	r.OnTaskFinished = func(sourceID string) { finished <- sourceID }
	tk, rs := createTask(t, ctx, st, "burst-hi", protocol.TaskStatusQueued, protocol.TaskScope{Concurrency: 2})
	if err := r.Start(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	done := waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
	select {
	case sourceID := <-finished:
		if sourceID != "burst-hi" {
			t.Fatalf("OnTaskFinished source=%q want burst-hi", sourceID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnTaskFinished callback not invoked")
	}
	if done.DoneCount != 3 || done.TotalCount != 3 || done.ErrorCount != 0 {
		t.Fatalf("task stats wrong: %+v", done)
	}
	total, calls, _ := eng.snapshot()
	if total != 1 || calls[repID] != 1 {
		t.Fatalf("expected only representative %d evaluated, calls=%v total=%d", repID, calls, total)
	}
	repDec, err := st.GetDecision(ctx, repID, rs.Signature)
	if err != nil {
		t.Fatal(err)
	}
	if repDec.Status != protocol.StatusFiltered || repDec.ReasonTag == "BURST-SKIP" || repDec.MatchScore == nil || *repDec.MatchScore != 10 {
		t.Fatalf("representative decision wrong: %+v", repDec)
	}
	for _, id := range ids {
		if id == repID {
			continue
		}
		d, err := st.GetDecision(ctx, id, rs.Signature)
		if err != nil {
			t.Fatalf("sibling %d decision missing: %v", id, err)
		}
		if d.Status != protocol.StatusFiltered || d.ReasonTag != "BURST-SKIP" || d.MatchScore == nil || *d.MatchScore != *repDec.MatchScore {
			t.Fatalf("sibling %d decision not burst-skipped: %+v", id, d)
		}
		if d.Scores["matches_brief"] != repDec.Scores["matches_brief"] {
			t.Fatalf("sibling %d scores not copied: %+v vs %+v", id, d.Scores, repDec.Scores)
		}
	}
}

func TestRunnerBurstSkipLowConfidenceBlueFilteredStillEvaluated(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "burst-lo")
	ids := seedBurstAssets(t, ctx, st, "burst-lo",
		[]int64{200, 201, 202},
		[]float64{0.4, 0.8, 0.5},
		[][]float32{{1, 0, 0}, {1, 0, 0}, {1, 0, 0}},
	)
	eng := newBurstScoreEngine(30) // filtered (<=35) but > RejectThreshold-10(25)
	broker := NewBroker()
	r := NewRunner(st, broker, &mockPreviewer{})
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
	tk, rs := createTask(t, ctx, st, "burst-lo", protocol.TaskStatusQueued, protocol.TaskScope{Concurrency: 2})
	if err := r.Start(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	done := waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
	if done.DoneCount != 3 || done.ErrorCount != 0 {
		t.Fatalf("task stats wrong: %+v", done)
	}
	total, calls, _ := eng.snapshot()
	if total != 3 {
		t.Fatalf("low-confidence reject must not burst-skip; total calls=%d calls=%v", total, calls)
	}
	for _, id := range ids {
		d, err := st.GetDecision(ctx, id, rs.Signature)
		if err != nil {
			t.Fatal(err)
		}
		if d.Status != protocol.StatusFiltered || d.ReasonTag == "BURST-SKIP" || d.MatchScore == nil || *d.MatchScore != 30 {
			t.Fatalf("asset %d should be individually evaluated/filtered: %+v", id, d)
		}
	}
}

func TestRunnerBurstSkipDisabledSettingAndDifferentTimeGap(t *testing.T) {
	ctx := context.Background()
	t.Run("setting disabled", func(t *testing.T) {
		st := newTestStore(t)
		addLocalSource(t, ctx, st, "burst-off")
		ids := seedBurstAssets(t, ctx, st, "burst-off",
			[]int64{300, 301, 302}, []float64{0.4, 0.9, 0.5},
			[][]float32{{1, 0, 0}, {1, 0, 0}, {1, 0, 0}},
		)
		cfg, err := st.GetSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !cfg.BurstSkipEnabled {
			t.Fatal("burst skip should default to enabled")
		}
		cfg.BurstSkipEnabled = false
		if err := st.SaveSettings(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		eng := newBurstScoreEngine(10)
		broker := NewBroker()
		r := NewRunner(st, broker, &mockPreviewer{})
		r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
		tk, rs := createTask(t, ctx, st, "burst-off", protocol.TaskStatusQueued, protocol.TaskScope{Concurrency: 2})
		if err := r.Start(ctx, tk.ID); err != nil {
			t.Fatal(err)
		}
		waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
		total, calls, _ := eng.snapshot()
		if total != 3 || len(calls) != 3 {
			t.Fatalf("disabled burst skip should evaluate all 3; total=%d calls=%v", total, calls)
		}
		for _, id := range ids {
			d, err := st.GetDecision(ctx, id, rs.Signature)
			if err != nil {
				t.Fatal(err)
			}
			if d.ReasonTag == "BURST-SKIP" {
				t.Fatalf("disabled burst skip produced BURST-SKIP for %d: %+v", id, d)
			}
		}
	})

	t.Run("time gap splits burst", func(t *testing.T) {
		st := newTestStore(t)
		addLocalSource(t, ctx, st, "burst-gap")
		seedBurstAssets(t, ctx, st, "burst-gap",
			[]int64{400, 402, 430}, []float64{0.4, 0.9, 0.5},
			[][]float32{{1, 0, 0}, {1, 0, 0}, {1, 0, 0}},
		)
		eng := newBurstScoreEngine(10)
		broker := NewBroker()
		r := NewRunner(st, broker, &mockPreviewer{})
		r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
		tk, _ := createTask(t, ctx, st, "burst-gap", protocol.TaskStatusQueued, protocol.TaskScope{Concurrency: 2})
		if err := r.Start(ctx, tk.ID); err != nil {
			t.Fatal(err)
		}
		waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
		// Cluster [400,402] (rep 402) skips 400; 430 is a separate burst and is evaluated.
		total, _, _ := eng.snapshot()
		if total != 2 {
			t.Fatalf("expected 2 representative evaluations across time-split clusters, got %d", total)
		}
	})
}

type scopeCapturePreviewer struct {
	mu     sync.Mutex
	gotW   int
	gotN   int
	frames int
}

func (p *scopeCapturePreviewer) Frames(ctx context.Context, path string, w, n int) (string, []string, float64, error) {
	p.mu.Lock()
	p.gotW = w
	p.gotN = n
	count := p.frames
	p.mu.Unlock()
	out := make([]string, count)
	for i := range out {
		out[i] = fmt.Sprintf("data:image/jpeg;base64,AA%02d", i)
	}
	return "scope-key", out, 1.5, nil
}
func (p *scopeCapturePreviewer) ReadFrames(key string) ([]string, error) { return nil, nil }

func TestRunnerHonorsTaskScopeMaxWidthAndFrameCountOverrides(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "scope-override")
	addAssets(t, ctx, st, "scope-override", protocol.SourceKindLocal, 1)
	pv := &scopeCapturePreviewer{frames: 6}
	eng := newBurstScoreEngine(85)
	broker := NewBroker()
	r := NewRunner(st, broker, pv)
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
	tk, _ := createTask(t, ctx, st, "scope-override", protocol.TaskStatusQueued, protocol.TaskScope{
		Concurrency: 1, FrameCount: 6, MaxWidth: 768,
	})
	if err := r.Start(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
	pv.mu.Lock()
	gotW, gotN := pv.gotW, pv.gotN
	pv.mu.Unlock()
	if gotW != 768 || gotN != 6 {
		t.Fatalf("previewer overrides wrong: width=%d frames=%d want 768/6", gotW, gotN)
	}
	_, _, frameCounts := eng.snapshot()
	if len(frameCounts) != 1 {
		t.Fatalf("expected one evaluated asset, saw %v", frameCounts)
	}
	for id, count := range frameCounts {
		if count != 6 {
			t.Fatalf("asset %d evaluated with %d frames, want 6", id, count)
		}
	}
}
