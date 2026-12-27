package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"media-decision/internal/decision"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mockPreviewer struct {
	mu       sync.Mutex
	failKeys map[string]bool
	calls    int
}

func (p *mockPreviewer) Frames(ctx context.Context, path string, w, n int) (string, []string, float64, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	return "pk-" + filepath.Base(path), []string{"data:image/jpeg;base64,AA=="}, 2.5, nil
}
func (p *mockPreviewer) ReadFrames(key string) ([]string, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	if p.failKeys[key] {
		return nil, fmt.Errorf("no frames for %s", key)
	}
	return []string{"data:image/jpeg;base64,AA=="}, nil
}

type mockEngine struct {
	mu         sync.Mutex
	active     int
	maxActive  int
	calls      map[int64]int
	completed  map[int64]int
	delay      time.Duration
	blockAfter int64
	blocked    atomic.Bool
	release    chan struct{}
	totalCalls int64
}

func newMockEngine() *mockEngine {
	return &mockEngine{calls: map[int64]int{}, completed: map[int64]int{}, release: make(chan struct{})}
}

func (m *mockEngine) Evaluate(ctx context.Context, a protocol.Asset, rs protocol.RuleSet, frames []string) (map[string]float64, json.RawMessage, int, int, error) {
	call := atomic.AddInt64(&m.totalCalls, 1)
	if m.blocked.Load() && call >= m.blockAfter {
		select {
		case <-ctx.Done():
			return nil, nil, 0, 0, ctx.Err()
		case <-m.release:
		}
	}
	m.mu.Lock()
	m.calls[a.ID]++
	m.active++
	if m.active > m.maxActive {
		m.maxActive = m.active
	}
	delay := m.delay
	m.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			m.mu.Lock()
			m.active--
			m.mu.Unlock()
			return nil, nil, 0, 0, ctx.Err()
		}
	}
	if ctx.Err() != nil {
		m.mu.Lock()
		m.active--
		m.mu.Unlock()
		return nil, nil, 0, 0, ctx.Err()
	}
	m.mu.Lock()
	m.active--
	m.completed[a.ID]++
	m.mu.Unlock()
	scores := map[string]float64{"matches_brief": 85, "visual_quality": 75}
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
	raw := json.RawMessage(`{"answers":{"matches_brief":{"noul":0.85},"visual_quality":{"score":3}}}`)
	return scores, raw, 11, 3, nil
}

type collector struct {
	mu     sync.Mutex
	events []protocol.SSEEvent
}

func collect(ch <-chan protocol.SSEEvent) *collector {
	c := &collector{}
	go func() {
		for e := range ch {
			c.mu.Lock()
			c.events = append(c.events, e)
			c.mu.Unlock()
		}
	}()
	return c
}
func (c *collector) snapshot() []protocol.SSEEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]protocol.SSEEvent, len(c.events))
	copy(out, c.events)
	return out
}
func (c *collector) wait(t *testing.T, timeout time.Duration, pred func([]protocol.SSEEvent) bool) []protocol.SSEEvent {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ev := c.snapshot()
		if pred(ev) {
			return ev
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for SSE events; got %d", len(c.snapshot()))
	return nil
}

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, e := store.Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func addLocalSource(t *testing.T, ctx context.Context, st *store.Store, id string) {
	t.Helper()
	if e := st.CreateSource(ctx, &protocol.Source{ID: id, Name: id, Kind: protocol.SourceKindLocal, RootPath: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
}

func addAssets(t *testing.T, ctx context.Context, st *store.Store, source string, kind string, n int) []int64 {
	t.Helper()
	ids := make([]int64, 0, n)
	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("a%d.jpg", i)
		in := protocol.AssetInput{
			AssetKey: name, AbsPath: filepath.Join("/tmp", name), RelPath: name, Filename: name,
			MediaType: protocol.MediaTypeImage, Size: int64(100 + i), Fingerprint: fmt.Sprintf("fp%d", i),
		}
		if kind == protocol.SourceKindMobile {
			in.AbsPath = ""
			if i == 1 {
				in.PreviewKey = "ok-key"
			}
			// i>=2 intentionally have missing/failing preview keys.
			if i == 3 {
				in.PreviewKey = "bad-key"
			}
		}
		id, e := st.UpsertAsset(ctx, source, in)
		if e != nil {
			t.Fatal(e)
		}
		ids = append(ids, id)
	}
	return ids
}

func waitTaskStatus(t *testing.T, ctx context.Context, st *store.Store, id, status string) *protocol.ScreeningTask {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tk, e := st.GetTask(ctx, id)
		if e == nil && tk.Status == status {
			return tk
		}
		time.Sleep(5 * time.Millisecond)
	}
	tk, _ := st.GetTask(ctx, id)
	t.Fatalf("task %s did not reach %s (got %+v)", id, status, tk)
	return nil
}

func createTask(t *testing.T, ctx context.Context, st *store.Store, sourceID, status string, scope protocol.TaskScope) (*protocol.ScreeningTask, *protocol.RuleSet) {
	t.Helper()
	rs, e := st.GetDefaultRuleSet(ctx)
	if e != nil {
		t.Fatal(e)
	}
	tk := &protocol.ScreeningTask{SourceID: sourceID, RuleSetID: rs.ID, RuleSignature: rs.Signature, Scope: scope, Status: status}
	if e := st.CreateTask(ctx, tk); e != nil {
		t.Fatal(e)
	}
	return tk, rs
}

func TestRunnerLocalConcurrentAndSSE(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "local1")
	ids := addAssets(t, ctx, st, "local1", protocol.SourceKindLocal, 4)
	tk, rs := createTask(t, ctx, st, "local1", protocol.TaskStatusQueued, protocol.TaskScope{Concurrency: 3})

	broker := NewBroker()
	ch, unsub := broker.Subscribe()
	defer unsub()
	col := collect(ch)

	eng := newMockEngine()
	eng.delay = 25 * time.Millisecond
	pv := &mockPreviewer{}
	r := NewRunner(st, broker, pv)
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }

	if err := r.Start(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	// Starting the same task again must be rejected.
	if err := r.Start(ctx, tk.ID); err == nil {
		t.Fatal("expected duplicate start error")
	}
	done := waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
	if done.DoneCount != 4 || done.TotalCount != 4 || done.ErrorCount != 0 || done.TotalOutputTokens != 0 {
		t.Fatalf("unexpected task stats: %+v", done)
	}
	if done.StartedAt == nil || done.FinishedAt == nil || done.AvgLatencyMs < 0 {
		t.Fatalf("timestamps/latency missing: %+v", done)
	}
	eng.mu.Lock()
	maxActive := eng.maxActive
	eng.mu.Unlock()
	if maxActive < 2 {
		t.Fatalf("expected concurrent execution, maxActive=%d", maxActive)
	}
	for _, id := range ids {
		d, e := st.GetDecision(ctx, id, rs.Signature)
		if e != nil {
			t.Fatal(e)
		}
		if d.Status != protocol.StatusKept || d.MatchScore == nil || *d.MatchScore != 84 || d.OutputTokens != 0 {
			t.Fatalf("decision wrong: %+v", d)
		}
		a, e := st.GetAsset(ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		if a.PreviewKey == "" || a.PreviewFrameCount != 1 || a.Duration != 2.5 {
			t.Fatalf("preview fields not updated: %+v", a)
		}
	}
	events := col.wait(t, 2*time.Second, func(ev []protocol.SSEEvent) bool {
		progress, dec, doneEv := 0, 0, false
		for _, e := range ev {
			switch e.Type {
			case "task.progress":
				progress++
			case "decision.updated":
				dec++
			case "task.status":
				if e.Task != nil && e.Task.Status == protocol.TaskStatusDone {
					doneEv = true
				}
			}
		}
		return progress >= 4 && dec >= 4 && doneEv
	})
	progress, dec, runningEv := 0, 0, false
	evaluatingSeen := map[int64]int{}
	decidedSeen := map[int64]int{}
	for _, e := range events {
		switch e.Type {
		case "task.progress":
			progress++
			if e.Task == nil || e.TaskID != tk.ID {
				t.Fatalf("bad progress event: %+v", e)
			}
		case "asset.evaluating":
			if e.TaskID != tk.ID || e.SourceID != tk.SourceID || e.AssetID == 0 {
				t.Fatalf("bad asset.evaluating event: %+v", e)
			}
			evaluatingSeen[e.AssetID]++
		case "decision.updated":
			dec++
			if e.Decision == nil || e.AssetID == 0 {
				t.Fatalf("bad decision event: %+v", e)
			}
			if evaluatingSeen[e.AssetID] == 0 {
				t.Fatalf("decision.updated for asset %d emitted before asset.evaluating: %+v", e.AssetID, events)
			}
			decidedSeen[e.AssetID]++
		case "task.status":
			if e.Task != nil && e.Task.Status == protocol.TaskStatusRunning {
				runningEv = true
			}
		}
	}
	if !runningEv {
		t.Fatal("missing running task.status event")
	}
	for _, id := range ids {
		if evaluatingSeen[id] == 0 {
			t.Fatalf("missing asset.evaluating event for evaluated asset %d", id)
		}
		if decidedSeen[id] == 0 {
			t.Fatalf("missing decision.updated event for evaluated asset %d", id)
		}
	}
}

func TestRunnerMobileErrorDecisionDoesNotAbort(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	if e := st.CreateSource(ctx, &protocol.Source{ID: "mob1", Name: "mob1", Kind: protocol.SourceKindMobile}); e != nil {
		t.Fatal(e)
	}
	ids := addAssets(t, ctx, st, "mob1", protocol.SourceKindMobile, 3)
	tk, rs := createTask(t, ctx, st, "mob1", protocol.TaskStatusQueued, protocol.TaskScope{Concurrency: 2})

	broker := NewBroker()
	ch, unsub := broker.Subscribe()
	defer unsub()
	col := collect(ch)

	eng := newMockEngine()
	pv := &mockPreviewer{failKeys: map[string]bool{"bad-key": true}}
	r := NewRunner(st, broker, pv)
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
	if err := r.Start(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	done := waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
	if done.DoneCount != 3 || done.ErrorCount != 2 || done.Status != protocol.TaskStatusDone {
		t.Fatalf("stats: %+v", done)
	}
	d1, e := st.GetDecision(ctx, ids[0], rs.Signature)
	if e != nil || d1.Status != protocol.StatusKept {
		t.Fatalf("ok asset decision: %+v %v", d1, e)
	}
	for _, id := range ids[1:] {
		d, e := st.GetDecision(ctx, id, rs.Signature)
		if e != nil || d.Status != protocol.StatusError || d.ErrorMsg == "" {
			t.Fatalf("expected error decision for %d: %+v %v", id, d, e)
		}
	}
	eng.mu.Lock()
	calls := 0
	for _, n := range eng.calls {
		calls += n
	}
	eng.mu.Unlock()
	if calls != 1 {
		t.Fatalf("engine should only be called for asset with frames, got %d", calls)
	}
	col.wait(t, 2*time.Second, func(ev []protocol.SSEEvent) bool {
		dec := 0
		for _, e := range ev {
			if e.Type == "decision.updated" {
				dec++
			}
		}
		return dec >= 3
	})
}

func TestRunnerPauseResumeNoRecompute(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "local2")
	ids := addAssets(t, ctx, st, "local2", protocol.SourceKindLocal, 4)
	tk, rs := createTask(t, ctx, st, "local2", protocol.TaskStatusQueued, protocol.TaskScope{Concurrency: 1})

	broker := NewBroker()
	col := collect(func() <-chan protocol.SSEEvent { ch, _ := broker.Subscribe(); return ch }())
	eng := newMockEngine()
	eng.blockAfter = 2
	eng.blocked.Store(true)
	pv := &mockPreviewer{}
	r := NewRunner(st, broker, pv)
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
	if err := r.Start(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	// Wait until the first asset is fully decided and the second is blocked.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for second evaluation to block")
		}
		cur, _ := st.GetTask(ctx, tk.ID)
		if cur != nil && cur.DoneCount >= 1 && atomic.LoadInt64(&eng.totalCalls) >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	pauseCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := r.Pause(pauseCtx, tk.ID); err != nil {
		t.Fatalf("pause: %v", err)
	}
	paused, e := st.GetTask(ctx, tk.ID)
	if e != nil || paused.Status != protocol.TaskStatusPaused || paused.DoneCount != 1 || paused.ErrorCount != 0 {
		t.Fatalf("paused task: %+v %v", paused, e)
	}
	if paused.FinishedAt != nil {
		t.Fatalf("paused task should not have finished_at: %+v", paused.FinishedAt)
	}
	// Default gallery order is taken_at DESC, id DESC => ids[3] first, then ids[2].
	firstID, secondID := ids[3], ids[2]
	d0, e := st.GetDecision(ctx, firstID, rs.Signature)
	if e != nil || d0.Status != protocol.StatusKept {
		t.Fatalf("first decision missing: %+v %v", d0, e)
	}
	if _, e := st.GetDecision(ctx, secondID, rs.Signature); e == nil {
		t.Fatal("canceled second evaluation must not persist a decision")
	}

	eng.blocked.Store(false)
	if err := r.Resume(ctx, tk.ID); err != nil {
		t.Fatalf("resume: %v", err)
	}
	done := waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
	if done.DoneCount != 4 || done.ErrorCount != 0 || done.TotalCount != 4 {
		t.Fatalf("resumed stats: %+v", done)
	}
	eng.mu.Lock()
	calls := map[int64]int{}
	for k, v := range eng.calls {
		calls[k] = v
	}
	completed := map[int64]int{}
	for k, v := range eng.completed {
		completed[k] = v
	}
	eng.mu.Unlock()
	if calls[firstID] != 1 || completed[firstID] != 1 {
		t.Fatalf("completed asset re-evaluated: calls=%v completed=%v", calls, completed)
	}
	for _, id := range ids {
		if completed[id] != 1 {
			t.Fatalf("asset %d should complete exactly once, completed=%v", id, completed)
		}
		d, e := st.GetDecision(ctx, id, rs.Signature)
		if e != nil || d.Status != protocol.StatusKept {
			t.Fatalf("decision for %d: %+v %v", id, d, e)
		}
	}
	col.wait(t, 2*time.Second, func(ev []protocol.SSEEvent) bool {
		seenPaused, seenDone := false, false
		for _, e := range ev {
			if e.Type == "task.status" && e.Task != nil {
				if e.Task.Status == protocol.TaskStatusPaused {
					seenPaused = true
				}
				if e.Task.Status == protocol.TaskStatusDone {
					seenDone = true
				}
			}
		}
		return seenPaused && seenDone
	})
}

func TestRunnerCancelMarksCancelled(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "local3")
	addAssets(t, ctx, st, "local3", protocol.SourceKindLocal, 2)
	tk, _ := createTask(t, ctx, st, "local3", protocol.TaskStatusQueued, protocol.TaskScope{Concurrency: 1})
	eng := newMockEngine()
	eng.blockAfter = 1
	eng.blocked.Store(true)
	broker := NewBroker()
	r := NewRunner(st, broker, &mockPreviewer{})
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
	if err := r.Start(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt64(&eng.totalCalls) < 1 {
		if time.Now().After(deadline) {
			t.Fatal("engine never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := r.Cancel(cctx, tk.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	cur, e := st.GetTask(ctx, tk.ID)
	if e != nil || cur.Status != protocol.TaskStatusCancelled {
		t.Fatalf("cancel state: %+v %v", cur, e)
	}
	if cur.FinishedAt == nil {
		t.Fatal("cancelled task should have finished_at")
	}
}

func TestRunnerRecoverRunningAndQueued(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "local4")
	rs, e := st.GetDefaultRuleSet(ctx)
	if e != nil {
		t.Fatal(e)
	}
	mk := func(status string) string {
		tk := &protocol.ScreeningTask{ID: "task-" + status + "-" + strings.ReplaceAll(t.Name(), "/", "_"), SourceID: "local4", RuleSetID: rs.ID, RuleSignature: rs.Signature, Status: status}
		if e := st.CreateTask(ctx, tk); e != nil {
			t.Fatal(e)
		}
		return tk.ID
	}
	runningID := mk(protocol.TaskStatusRunning)
	queuedID := mk(protocol.TaskStatusQueued)
	pausedID := mk(protocol.TaskStatusPaused)
	doneID := mk(protocol.TaskStatusDone)
	r := NewRunner(st, NewBroker())
	if err := r.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{runningID, queuedID, pausedID} {
		tk, e := st.GetTask(ctx, id)
		if e != nil || tk.Status != protocol.TaskStatusPaused {
			t.Fatalf("task %s status=%s err=%v", id, tk.Status, e)
		}
	}
	tk, e := st.GetTask(ctx, doneID)
	if e != nil || tk.Status != protocol.TaskStatusDone {
		t.Fatalf("done task changed: %+v %v", tk, e)
	}
}

type multiFramePreviewer struct {
	mu     sync.Mutex
	frames []string
	reads  int
}

func (p *multiFramePreviewer) Frames(ctx context.Context, path string, w, n int) (string, []string, float64, error) {
	return "local-key", append([]string(nil), p.frames...), 1, nil
}
func (p *multiFramePreviewer) ReadFrames(key string) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads++
	return append([]string(nil), p.frames...), nil
}

type frameCaptureEngine struct {
	mu         sync.Mutex
	active     int
	maxActive  int
	framesByID map[int64][]string
	delay      time.Duration
}

func (m *frameCaptureEngine) Evaluate(ctx context.Context, a protocol.Asset, rs protocol.RuleSet, frames []string) (map[string]float64, json.RawMessage, int, int, error) {
	m.mu.Lock()
	m.active++
	if m.active > m.maxActive {
		m.maxActive = m.active
	}
	m.mu.Unlock()
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			m.mu.Lock()
			m.active--
			m.mu.Unlock()
			return nil, nil, 0, 0, ctx.Err()
		}
	}
	m.mu.Lock()
	m.active--
	if m.framesByID == nil {
		m.framesByID = map[int64][]string{}
	}
	m.framesByID[a.ID] = append([]string(nil), frames...)
	m.mu.Unlock()
	raw := json.RawMessage(`{"ok":true}`)
	return map[string]float64{"matches_brief": 85, "visual_quality": 75}, raw, 0, 2, nil
}

func TestRunnerMobileDownsamplesFramesWithConcurrency(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	if e := st.CreateSource(ctx, &protocol.Source{ID: "mob-ds", Name: "mob-ds", Kind: protocol.SourceKindMobile}); e != nil {
		t.Fatal(e)
	}
	ids := []int64{}
	for i := 1; i <= 4; i++ {
		name := fmt.Sprintf("v%d.mp4", i)
		id, e := st.UpsertAsset(ctx, "mob-ds", protocol.AssetInput{
			AssetKey: name, RelPath: "DCIM/" + name, Filename: name,
			MediaType: protocol.MediaTypeVideo, Size: int64(1000 + i), Fingerprint: fmt.Sprintf("vfp%d", i),
			PreviewKey: "k1", PreviewFrameCount: 5,
		})
		if e != nil {
			t.Fatal(e)
		}
		ids = append(ids, id)
	}
	tk, _ := createTask(t, ctx, st, "mob-ds", protocol.TaskStatusQueued, protocol.TaskScope{Concurrency: 3, FrameCount: 2})
	rawFrames := []string{"f0", "f1", "f2", "f3", "f4"}
	pv := &multiFramePreviewer{frames: rawFrames}
	eng := &frameCaptureEngine{delay: 25 * time.Millisecond}
	broker := NewBroker()
	r := NewRunner(st, broker, pv)
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
	if err := r.Start(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	done := waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
	if done.DoneCount != 4 || done.ErrorCount != 0 || done.TotalOutputTokens != 0 {
		t.Fatalf("task stats: %+v", done)
	}
	eng.mu.Lock()
	maxActive := eng.maxActive
	framesByID := map[int64][]string{}
	for k, v := range eng.framesByID {
		framesByID[k] = append([]string(nil), v...)
	}
	eng.mu.Unlock()
	if maxActive < 2 {
		t.Fatalf("expected concurrent mobile evaluation, maxActive=%d", maxActive)
	}
	for _, id := range ids {
		got := framesByID[id]
		if len(got) != 2 || got[0] != "f0" || got[1] != "f4" {
			t.Fatalf("asset %d frames=%v want uniform downsample [f0 f4]", id, got)
		}
	}
	pv.mu.Lock()
	reads := pv.reads
	pv.mu.Unlock()
	if reads != 4 {
		t.Fatalf("ReadFrames calls=%d want 4", reads)
	}
}

type snapshotRuleEngine struct {
	mu      sync.Mutex
	seen    []protocol.RuleSet
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (e *snapshotRuleEngine) Evaluate(ctx context.Context, a protocol.Asset, rs protocol.RuleSet, frames []string) (map[string]float64, json.RawMessage, int, int, error) {
	cp := rs
	cp.Checks = append([]protocol.Check(nil), rs.Checks...)
	e.mu.Lock()
	e.seen = append(e.seen, cp)
	e.mu.Unlock()
	e.once.Do(func() { close(e.started) })
	select {
	case <-ctx.Done():
		return nil, nil, 0, 0, ctx.Err()
	case <-e.release:
	}
	return map[string]float64{"matches_brief": 85}, json.RawMessage(`{"answers":{}}`), 0, 0, nil
}

func TestRunnerRuleSnapshotIsolatesPausedTaskFromActiveRuleEdit(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "snap")
	addAssets(t, ctx, st, "snap", protocol.SourceKindLocal, 2)

	oldRule, e := st.GetActiveRule(ctx)
	if e != nil {
		t.Fatal(e)
	}
	oldRule.Checks = []protocol.Check{
		{Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true},
		{Name: "old_extra", Label: "旧检测项", Type: protocol.CheckTypeYesNo, Enabled: true},
	}
	if e = st.SaveActiveRule(ctx, oldRule); e != nil {
		t.Fatal(e)
	}
	snap := *oldRule
	snap.Checks = append([]protocol.Check(nil), oldRule.Checks...)
	tk := &protocol.ScreeningTask{
		SourceID: "snap", RuleSetID: store.ActiveRuleSetID, RuleSignature: oldRule.Signature,
		Scope: protocol.TaskScope{Concurrency: 1, RuleSnapshot: &snap}, Status: protocol.TaskStatusQueued,
	}
	if e = st.CreateTask(ctx, tk); e != nil {
		t.Fatal(e)
	}

	eng := &snapshotRuleEngine{started: make(chan struct{}), release: make(chan struct{})}
	r := NewRunner(st, NewBroker(), &mockPreviewer{})
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
	if e = r.Start(ctx, tk.ID); e != nil {
		t.Fatal(e)
	}
	select {
	case <-eng.started:
	case <-time.After(3 * time.Second):
		t.Fatal("engine never started")
	}
	pctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if e = r.Pause(pctx, tk.ID); e != nil {
		t.Fatalf("pause: %v", e)
	}

	// Modify the current workspace rule while the task is paused.
	newRule, e := st.GetActiveRule(ctx)
	if e != nil {
		t.Fatal(e)
	}
	newRule.Checks = []protocol.Check{{Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true}}
	if e = st.SaveActiveRule(ctx, newRule); e != nil {
		t.Fatal(e)
	}
	if newRule.Signature == oldRule.Signature {
		t.Fatal("test setup: active rule signature did not change")
	}
	close(eng.release)
	if e = r.Resume(pctx, tk.ID); e != nil {
		t.Fatalf("resume: %v", e)
	}
	done := waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
	if done.DoneCount != 2 || done.TotalCount != 2 || done.ErrorCount != 0 {
		t.Fatalf("resumed task stats: %+v", done)
	}

	eng.mu.Lock()
	seen := append([]protocol.RuleSet(nil), eng.seen...)
	eng.mu.Unlock()
	if len(seen) < 2 {
		t.Fatalf("expected at least 2 Evaluate calls, got %d", len(seen))
	}
	for i, got := range seen {
		if got.Signature != oldRule.Signature {
			t.Fatalf("Evaluate call %d used signature %q, want snapshot %q", i, got.Signature, oldRule.Signature)
		}
		hasOld := false
		for _, c := range got.Checks {
			if c.Name == "old_extra" && c.Enabled {
				hasOld = true
			}
		}
		if !hasOld {
			t.Fatalf("Evaluate call %d did not use the paused task's snapshot checks: %+v", i, got.Checks)
		}
	}
	active, e := st.GetActiveRule(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if active.Signature != newRule.Signature {
		t.Fatalf("active rule changed unexpectedly: %+v", active)
	}
	for _, c := range active.Checks {
		if c.Name == "old_extra" {
			t.Fatalf("active rule should no longer have old_extra: %+v", active.Checks)
		}
	}
}

func TestRunnerNotifiesOnDoneAndSkipsOnCancel(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "notify-src")
	addAssets(t, ctx, st, "notify-src", protocol.SourceKindLocal, 3)
	tk, _ := createTask(t, ctx, st, "notify-src", protocol.TaskStatusQueued, protocol.TaskScope{Concurrency: 2})

	eng := newMockEngine()
	pv := &mockPreviewer{}
	r := NewRunner(st, NewBroker(), pv)
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }

	gotCh := make(chan TaskNotification, 2)
	r.Notify = func(_ context.Context, n TaskNotification) error {
		gotCh <- n
		return nil
	}

	if err := r.Start(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)

	select {
	case n := <-gotCh:
		if n.Title != "Decision Hub" {
			t.Fatalf("unexpected title: %q", n.Title)
		}
		if !strings.Contains(n.Subtitle, "筛选完成") || !strings.Contains(n.Subtitle, "notify-src") {
			t.Fatalf("unexpected subtitle: %q", n.Subtitle)
		}
		if !strings.Contains(n.Body, "共处理 3 项") || !strings.Contains(n.Body, "保留 3") {
			t.Fatalf("unexpected body: %q", n.Body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for done notification")
	}

	// Cancel must NOT trigger a desktop notification.
	tk2, _ := createTask(t, ctx, st, "notify-src", protocol.TaskStatusQueued, protocol.TaskScope{Concurrency: 1, Force: true})
	eng2 := newMockEngine()
	eng2.delay = 200 * time.Millisecond
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng2 }
	if err := r.Start(ctx, tk2.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if err := r.Cancel(ctx, tk2.ID); err != nil {
		t.Fatal(err)
	}
	waitTaskStatus(t, ctx, st, tk2.ID, protocol.TaskStatusCancelled)
	select {
	case n := <-gotCh:
		t.Fatalf("did not expect notification on cancel, got %+v", n)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestBuildTaskNotificationFailedAndDarwinArgs(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "fail-src")
	start := "2026-12-20T10:00:00+08:00"
	end := "2026-12-20T10:02:05+08:00"

	n, ok := BuildTaskNotification(ctx, st, protocol.ScreeningTask{
		SourceID:   "fail-src",
		Status:     protocol.TaskStatusFailed,
		TotalCount: 10,
		DoneCount:  4,
		LastError:  "model \"d1\"\nconnection refused",
		StartedAt:  &start,
		FinishedAt: &end,
	})
	if !ok {
		t.Fatal("expected failed notification")
	}
	if !strings.Contains(n.Subtitle, "筛选失败") || !strings.Contains(n.Body, "4/10") {
		t.Fatalf("unexpected failed notification: %+v", n)
	}
	if strings.Contains(n.Body, "\n") {
		t.Fatalf("expected newlines stripped in body: %q", n.Body)
	}
	if got := formatTaskDuration(&start, &end); got != "2分5秒" {
		t.Fatalf("formatTaskDuration = %q, want 2分5秒", got)
	}
	args := darwinOsascriptArgs(n)
	if len(args) < 3 || args[len(args)-3] != n.Body || args[len(args)-2] != n.Title || args[len(args)-1] != n.Subtitle {
		t.Fatalf("unexpected osascript argv layout: %#v", args)
	}
}

func TestRunnerSyncActiveRoutingWhileRunning(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "sync-run")
	ids := addAssets(t, ctx, st, "sync-run", protocol.SourceKindLocal, 12)
	tk, oldRS := createTask(t, ctx, st, "sync-run", protocol.TaskStatusQueued, protocol.TaskScope{Concurrency: 2})
	oldSig := oldRS.Signature
	newRS := *oldRS
	newRS.Checks = append([]protocol.Check(nil), oldRS.Checks...)
	newRS.KeepThreshold = 91
	newRS.Signature = store.ComputeRuleSetSignature(newRS)
	if newRS.Signature == oldSig {
		t.Fatal("test setup: new rule signature must differ")
	}
	eng := newMockEngine()
	eng.delay = 30 * time.Millisecond
	r := NewRunner(st, NewBroker(), &mockPreviewer{})
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
	if err := r.Start(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		cur, err := st.GetTask(ctx, tk.ID)
		if err != nil {
			t.Fatal(err)
		}
		if cur.Status == protocol.TaskStatusDone {
			t.Fatalf("task finished before mid-run sync could be injected: %+v", cur)
		}
		if cur.DoneCount >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for 3 completed assets: %+v", cur)
		}
		time.Sleep(3 * time.Millisecond)
	}
	// Place a manual override on a not-yet-evaluated asset under the target signature.
	manualID := int64(0)
	manualFP := ""
	for i, id := range ids {
		if _, err := st.GetDecision(ctx, id, oldSig); err == store.ErrNotFound {
			manualID = id
			manualFP = fmt.Sprintf("fp%d", i+1)
			break
		}
	}
	if manualID == 0 {
		t.Fatal("could not find an unprocessed asset for manual override")
	}
	if err := st.OverrideDecision(ctx, manualID, "sync-run", newRS.ID, newRS.Signature, manualFP, protocol.StatusKept, "manual"); err != nil {
		t.Fatal(err)
	}
	if err := r.SyncActiveRouting(ctx, oldSig, newRS); err != nil {
		t.Fatalf("SyncActiveRouting: %v", err)
	}
	if err := st.RerouteByRuleSet(ctx, oldSig, newRS); err != nil {
		t.Fatalf("RerouteByRuleSet: %v", err)
	}
	done := waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
	if done.DoneCount != 12 || done.ErrorCount != 0 || done.TotalCount != 12 || done.RuleSignature != newRS.Signature {
		t.Fatalf("task final stats/signature wrong: %+v", done)
	}
	if done.Scope.RuleSnapshot == nil || done.Scope.RuleSnapshot.Signature != newRS.Signature || done.Scope.RuleSnapshot.KeepThreshold != 91 {
		t.Fatalf("task rule snapshot not synced: %+v", done.Scope.RuleSnapshot)
	}
	for _, id := range ids {
		d, err := st.GetDecision(ctx, id, newRS.Signature)
		if err != nil {
			t.Fatalf("asset %d missing decision on new signature: %v", id, err)
		}
		if _, err := st.GetDecision(ctx, id, oldSig); err != store.ErrNotFound {
			t.Fatalf("asset %d still has old signature row: %v", id, err)
		}
		if id == manualID {
			if !d.ManualOverride || d.Status != protocol.StatusKept || d.ReasonTag != "manual" {
				t.Fatalf("manual override was clobbered: %+v", d)
			}
			continue
		}
		if d.ManualOverride || d.Status != protocol.StatusReview || d.MatchScore == nil || *d.MatchScore != 84 {
			t.Fatalf("asset %d not routed with new rule: %+v", id, d)
		}
	}
}

func TestRunnerSyncActiveRoutingWhilePaused(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "sync-pause")
	ids := addAssets(t, ctx, st, "sync-pause", protocol.SourceKindLocal, 12)
	tk, oldRS := createTask(t, ctx, st, "sync-pause", protocol.TaskStatusQueued, protocol.TaskScope{Concurrency: 1})
	oldSig := oldRS.Signature
	newRS := *oldRS
	newRS.Checks = append([]protocol.Check(nil), oldRS.Checks...)
	newRS.KeepThreshold = 91
	newRS.Signature = store.ComputeRuleSetSignature(newRS)
	eng := newMockEngine()
	eng.delay = 20 * time.Millisecond
	r := NewRunner(st, NewBroker(), &mockPreviewer{})
	r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
	if err := r.Start(ctx, tk.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		cur, err := st.GetTask(ctx, tk.ID)
		if err != nil {
			t.Fatal(err)
		}
		if cur.DoneCount >= 2 && atomic.LoadInt64(&eng.totalCalls) >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for partial run: %+v calls=%d", cur, atomic.LoadInt64(&eng.totalCalls))
		}
		time.Sleep(3 * time.Millisecond)
	}
	pctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := r.Pause(pctx, tk.ID); err != nil {
		t.Fatalf("pause: %v", err)
	}
	paused, err := st.GetTask(ctx, tk.ID)
	if err != nil || paused.Status != protocol.TaskStatusPaused {
		t.Fatalf("expected paused task: %+v err=%v", paused, err)
	}
	if err := r.SyncActiveRouting(ctx, oldSig, newRS); err != nil {
		t.Fatalf("SyncActiveRouting while paused: %v", err)
	}
	pausedAfter, err := st.GetTask(ctx, tk.ID)
	if err != nil || pausedAfter.RuleSignature != newRS.Signature ||
		pausedAfter.Scope.RuleSnapshot == nil || pausedAfter.Scope.RuleSnapshot.Signature != newRS.Signature {
		t.Fatalf("paused task rule metadata not synced: %+v err=%v", pausedAfter, err)
	}
	if err := st.RerouteByRuleSet(ctx, oldSig, newRS); err != nil {
		t.Fatalf("RerouteByRuleSet while paused: %v", err)
	}
	if err := r.Resume(ctx, tk.ID); err != nil {
		t.Fatalf("resume: %v", err)
	}
	done := waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
	if done.DoneCount != 12 || done.ErrorCount != 0 || done.TotalCount != 12 || done.RuleSignature != newRS.Signature {
		t.Fatalf("resumed task final stats/signature wrong: %+v", done)
	}
	for _, id := range ids {
		d, err := st.GetDecision(ctx, id, newRS.Signature)
		if err != nil {
			t.Fatalf("asset %d missing decision on new signature: %v", id, err)
		}
		if d.Status != protocol.StatusReview || d.MatchScore == nil || *d.MatchScore != 84 {
			t.Fatalf("asset %d not routed with new rule after resume: %+v", id, d)
		}
		if _, err := st.GetDecision(ctx, id, oldSig); err != store.ErrNotFound {
			t.Fatalf("asset %d still has old signature row: %v", id, err)
		}
	}
}

func TestCancelBySourceMarksPersistedActiveTasksCancelledOnlyForSource(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	addLocalSource(t, ctx, st, "cancel-src-a")
	addLocalSource(t, ctx, st, "cancel-src-b")
	running, _ := createTask(t, ctx, st, "cancel-src-a", protocol.TaskStatusRunning, protocol.TaskScope{})
	paused, _ := createTask(t, ctx, st, "cancel-src-a", protocol.TaskStatusPaused, protocol.TaskScope{})
	queued, _ := createTask(t, ctx, st, "cancel-src-a", protocol.TaskStatusQueued, protocol.TaskScope{})
	otherQueued, _ := createTask(t, ctx, st, "cancel-src-b", protocol.TaskStatusQueued, protocol.TaskScope{})
	done, _ := createTask(t, ctx, st, "cancel-src-a", protocol.TaskStatusDone, protocol.TaskScope{})

	r := NewRunner(st, NewBroker(), &mockPreviewer{})
	r.CancelBySource("cancel-src-a")

	for _, id := range []string{running.ID, paused.ID, queued.ID} {
		tk, err := st.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status != protocol.TaskStatusCancelled || tk.FinishedAt == nil {
			t.Fatalf("task %s should be cancelled with finished_at: %+v", id, tk)
		}
	}
	other, err := st.GetTask(ctx, otherQueued.ID)
	if err != nil || other.Status != protocol.TaskStatusQueued {
		t.Fatalf("other source task changed: %+v err=%v", other, err)
	}
	doneAfter, err := st.GetTask(ctx, done.ID)
	if err != nil || doneAfter.Status != protocol.TaskStatusDone {
		t.Fatalf("done task changed: %+v err=%v", doneAfter, err)
	}
}
