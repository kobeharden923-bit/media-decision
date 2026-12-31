package indexqueue

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestQueueCoalescesDuplicateEnqueues(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var mu sync.Mutex
	var processed []string
	var idled []string
	done := make(chan struct{})

	q := New(
		func(ctx context.Context, sourceID string) {
			mu.Lock()
			processed = append(processed, sourceID)
			mu.Unlock()
			if sourceID == "s1" {
				close(firstStarted)
				select {
				case <-releaseFirst:
				case <-ctx.Done():
				}
			}
		},
		func(ctx context.Context, sourceID string) {
			mu.Lock()
			idled = append(idled, sourceID)
			if sourceID == "s2" {
				close(done)
			}
			mu.Unlock()
		},
	)
	defer q.Close()

	// Empty source ID is ignored.
	q.Enqueue("")
	q.Enqueue("s1")
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start s1")
	}

	// Enqueue s2 multiple times while s1 is running; duplicates must coalesce.
	q.Enqueue("s2")
	q.Enqueue("s2")
	q.Enqueue("s2")
	close(releaseFirst)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not finish s2")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(processed) != 2 || processed[0] != "s1" || processed[1] != "s2" {
		t.Fatalf("processed=%v want [s1 s2]", processed)
	}
	if len(idled) != 2 || idled[0] != "s1" || idled[1] != "s2" {
		t.Fatalf("idled=%v want [s1 s2]", idled)
	}
}

func TestQueueRequeuesWhileRunningAndCallsOnIdleOnce(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	idleCh := make(chan string, 4)
	var runs atomic.Int32

	q := New(
		func(ctx context.Context, sourceID string) {
			n := runs.Add(1)
			if n == 1 {
				close(firstStarted)
				select {
				case <-releaseFirst:
				case <-ctx.Done():
				}
			}
		},
		func(ctx context.Context, sourceID string) {
			idleCh <- sourceID
		},
	)
	defer q.Close()

	q.Enqueue("s1")
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start first pass")
	}
	if !q.Running("s1") {
		t.Fatal("expected s1 to report Running while active")
	}

	// Multiple enqueues while running collapse into a single follow-up pass.
	q.Enqueue("s1")
	q.Enqueue("s1")
	close(releaseFirst)

	select {
	case src := <-idleCh:
		if src != "s1" {
			t.Fatalf("onIdle source=%q want s1", src)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for onIdle")
	}

	if got := runs.Load(); got != 2 {
		t.Fatalf("runs=%d want 2", got)
	}
	if q.Running("s1") {
		t.Fatal("expected s1 not to be Running after completion")
	}
	select {
	case extra := <-idleCh:
		t.Fatalf("unexpected extra onIdle call for %q", extra)
	case <-time.After(30 * time.Millisecond):
	}
}

func TestQueueNilSafeErrorAndRunningState(t *testing.T) {
	var nilQ *Queue
	nilQ.Enqueue("s1")
	nilQ.SetLastError("s1", "ignored")
	if nilQ.Running("s1") {
		t.Fatal("nil Queue must not report Running")
	}
	if got := nilQ.LastError("s1"); got != "" {
		t.Fatalf("nil Queue LastError=%q want empty", got)
	}
	if err := nilQ.Close(); err != nil {
		t.Fatalf("nil Queue Close returned %v", err)
	}

	// Zero-value Queue without New() must handle SetLastError/LastError/Running safely.
	var zeroQ Queue
	if zeroQ.Running("s1") {
		t.Fatal("zero Queue must not report Running")
	}
	if got := zeroQ.LastError("s1"); got != "" {
		t.Fatalf("zero Queue LastError=%q want empty", got)
	}
	zeroQ.SetLastError("s1", "probe failed")
	if got := zeroQ.LastError("s1"); got != "probe failed" {
		t.Fatalf("zero Queue LastError=%q want %q", got, "probe failed")
	}
	zeroQ.SetLastError("s1", "")
	if got := zeroQ.LastError("s1"); got != "" {
		t.Fatalf("cleared LastError=%q want empty", got)
	}
	if err := zeroQ.Close(); err != nil {
		t.Fatalf("zero Queue Close returned %v", err)
	}
}

func TestQueueIdempotentCloseAndPostCloseEnqueueIgnored(t *testing.T) {
	// Closing before any Enqueue should be a no-op and block future enqueues.
	var unstartedRuns atomic.Int32
	unstarted := New(func(ctx context.Context, sourceID string) {
		unstartedRuns.Add(1)
	}, nil)
	if err := unstarted.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if err := unstarted.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	unstarted.Enqueue("s1")
	time.Sleep(30 * time.Millisecond)
	if unstartedRuns.Load() != 0 {
		t.Fatalf("closed queue processed %d items, want 0", unstartedRuns.Load())
	}

	// Concurrent Close while worker is actively running cancels ctx and waits cleanly.
	started := make(chan struct{})
	canceled := make(chan struct{})
	q := New(func(ctx context.Context, sourceID string) {
		close(started)
		<-ctx.Done()
		close(canceled)
	}, nil)
	q.Enqueue("s1")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start")
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := q.Close(); err != nil {
				t.Errorf("concurrent Close failed: %v", err)
			}
		}()
	}
	wg.Wait()

	select {
	case <-canceled:
	default:
		t.Fatal("Close returned before worker observed context cancellation")
	}
}

func TestProgressThrottle(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	th := NewProgressThrottle(0)
	if th.period != DefaultProgressPeriod {
		t.Fatalf("default period=%v want %v", th.period, DefaultProgressPeriod)
	}
	th.last = now
	th.now = func() time.Time { return now }

	calls := 0
	fn := func() { calls++ }

	// Within 500ms: throttled.
	now = now.Add(499 * time.Millisecond)
	if th.Call(fn) {
		t.Fatal("expected throttle before 500ms elapsed")
	}
	if calls != 0 {
		t.Fatalf("calls=%d want 0", calls)
	}

	// At 500ms: allowed and advances last timestamp.
	now = now.Add(1 * time.Millisecond)
	if !th.Call(fn) {
		t.Fatal("expected call allowed at 500ms")
	}
	if calls != 1 {
		t.Fatalf("calls=%d want 1", calls)
	}

	// Immediately after: throttled again until another 500ms elapses.
	now = now.Add(250 * time.Millisecond)
	if th.Call(fn) {
		t.Fatal("expected throttle 250ms after previous allowed call")
	}
	now = now.Add(300 * time.Millisecond)
	if !th.Call(fn) {
		t.Fatal("expected call allowed after 550ms")
	}
	if calls != 2 {
		t.Fatalf("calls=%d want 2", calls)
	}

	// Nil throttle allows calls without panicking.
	var nilTh *ProgressThrottle
	if !nilTh.Call(fn) || calls != 3 {
		t.Fatalf("nil throttle Call failed; calls=%d", calls)
	}
}
