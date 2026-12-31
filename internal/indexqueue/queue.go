package indexqueue

import (
	"context"
	"media-decision/internal/protocol"
	"sync"
	"time"
)

// DefaultProgressPeriod is the default interval between progress events.
const DefaultProgressPeriod = 500 * time.Millisecond

// FramePathProvider resolves on-disk preview frame JPEG paths for an asset.
type FramePathProvider interface {
	FramePaths(previewKey string) ([]string, error)
}

// EventPublisher is the broker surface used by background indexers.
type EventPublisher interface {
	Publish(e protocol.SSEEvent)
}

// Queue runs a single background worker with coalescing, requeue, error tracking, and shutdown.
type Queue struct {
	process, onIdle          func(ctx context.Context, sourceID string)
	mu                       sync.Mutex
	ctx                      context.Context
	cancel                   context.CancelFunc
	started, closed          bool
	queue                    []string
	queued, running, pending map[string]bool
	lastErr                  map[string]string
	notify                   chan struct{}
	wg                       sync.WaitGroup
}

// New creates a Queue whose worker starts lazily on the first Enqueue.
func New(process, onIdle func(ctx context.Context, sourceID string)) *Queue {
	return &Queue{process: process, onIdle: onIdle}
}

// Enqueue non-blockingly queues sourceID, coalescing duplicates and scheduling a follow-up pass if running.
func (q *Queue) Enqueue(sourceID string) {
	if q == nil || sourceID == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.queued[sourceID] {
		return
	}
	if q.running[sourceID] {
		q.pending[sourceID] = true
		return
	}
	if q.ctx == nil {
		q.ctx, q.cancel = context.WithCancel(context.Background())
		q.notify = make(chan struct{}, 1)
		q.queued, q.running, q.pending = map[string]bool{}, map[string]bool{}, map[string]bool{}
	}
	if !q.started {
		q.started = true
		q.wg.Add(1)
		go q.worker()
	}
	q.queued[sourceID], q.queue = true, append(q.queue, sourceID)
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *Queue) worker() {
	defer q.wg.Done()
	for {
		q.mu.Lock()
		if q.closed || len(q.queue) == 0 {
			ctx, notify := q.ctx, q.notify
			q.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-notify:
				continue
			}
		}
		src, ctx := q.queue[0], q.ctx
		q.queue, q.running[src] = q.queue[1:], true
		delete(q.queued, src)
		q.mu.Unlock()

		if q.process != nil {
			q.process(ctx, src)
		}

		q.mu.Lock()
		delete(q.running, src)
		requeued := false
		if q.pending[src] && !q.closed {
			delete(q.pending, src)
			if !q.queued[src] {
				q.queued[src], q.queue, requeued = true, append(q.queue, src), true
			}
		}
		q.mu.Unlock()
		if !requeued && q.onIdle != nil {
			q.onIdle(ctx, src)
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// Running reports whether sourceID is currently being processed.
func (q *Queue) Running(sourceID string) bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.running[sourceID]
}

// LastError returns the last recorded error message for sourceID.
func (q *Queue) LastError(sourceID string) string {
	if q == nil {
		return ""
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.lastErr[sourceID]
}

// SetLastError records or clears the last error message for sourceID.
func (q *Queue) SetLastError(sourceID, msg string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	if q.lastErr == nil {
		q.lastErr = map[string]string{}
	}
	q.lastErr[sourceID] = msg
	q.mu.Unlock()
}

// Close cancels the worker and waits for it to exit.
func (q *Queue) Close() error {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	wasClosed, cancel := q.closed, q.cancel
	q.closed = true
	q.mu.Unlock()
	if !wasClosed && cancel != nil {
		cancel()
	}
	q.wg.Wait()
	return nil
}

// ProgressThrottle rate-limits progress callbacks to at most once per period.
type ProgressThrottle struct {
	period time.Duration
	last   time.Time
	now    func() time.Time
}

// NewProgressThrottle returns a throttle starting now (defaulting to 500ms if period <= 0).
func NewProgressThrottle(period time.Duration) *ProgressThrottle {
	if period <= 0 {
		period = DefaultProgressPeriod
	}
	return &ProgressThrottle{period: period, last: time.Now(), now: time.Now}
}

// Call invokes fn if at least period has elapsed since the previous allowed call.
func (t *ProgressThrottle) Call(fn func()) bool {
	if fn == nil {
		return false
	}
	if t != nil {
		now := t.now()
		if now.Sub(t.last) < t.period {
			return false
		}
		t.last = now
	}
	fn()
	return true
}
