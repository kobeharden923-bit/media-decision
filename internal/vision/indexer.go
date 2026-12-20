package vision

import (
	"context"
	"encoding/json"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"sync"
	"time"
)

const (
	indexBatchSize      = 32
	indexProgressPeriod = 500 * time.Millisecond
)

// FramePathProvider resolves on-disk preview frame JPEG paths for an asset's
// stored preview key. media.Previewer implements this method.
type FramePathProvider interface {
	FramePaths(previewKey string) ([]string, error)
}

// EventPublisher is the small broker surface used by the Indexer (avoids an
// import cycle with internal/jobs).
type EventPublisher interface {
	Publish(e protocol.SSEEvent)
}

// Indexer asynchronously computes and stores Apple Vision metadata for assets.
type Indexer struct {
	Store     *store.Store
	Previewer FramePathProvider
	Analyzer  Analyzer
	Broker    EventPublisher

	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	started bool
	closed  bool
	queue   []string
	queued  map[string]bool
	running map[string]bool
	pending map[string]bool
	lastErr map[string]string
	notify  chan struct{}
	wg      sync.WaitGroup
}

// NewIndexer creates a background Vision indexer and starts its worker.
func NewIndexer(st *store.Store, previewer FramePathProvider, analyzer Analyzer, broker EventPublisher) *Indexer {
	ix := &Indexer{
		Store:     st,
		Previewer: previewer,
		Analyzer:  analyzer,
		Broker:    broker,
		queued:    map[string]bool{},
		running:   map[string]bool{},
		pending:   map[string]bool{},
		lastErr:   map[string]string{},
		notify:    make(chan struct{}, 1),
	}
	ix.ensureStarted()
	return ix
}

func (i *Indexer) ensureStarted() {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.ensureStartedLocked()
}

func (i *Indexer) ensureStartedLocked() {
	if i.ctx == nil {
		i.ctx, i.cancel = context.WithCancel(context.Background())
	}
	if i.notify == nil {
		i.notify = make(chan struct{}, 1)
	}
	if i.queued == nil {
		i.queued = map[string]bool{}
	}
	if i.running == nil {
		i.running = map[string]bool{}
	}
	if i.pending == nil {
		i.pending = map[string]bool{}
	}
	if i.lastErr == nil {
		i.lastErr = map[string]string{}
	}
	if !i.started && !i.closed {
		i.started = true
		i.wg.Add(1)
		go i.worker()
	}
}

// EnqueueSource non-blockingly queues a source for background indexing.
// Duplicate requests for a queued/running source are coalesced.
func (i *Indexer) EnqueueSource(sourceID string) {
	if i == nil || sourceID == "" || i.Analyzer == nil || !i.Analyzer.Available() {
		return
	}
	i.mu.Lock()
	if i.closed {
		i.mu.Unlock()
		return
	}
	i.ensureStartedLocked()
	if i.queued[sourceID] {
		i.mu.Unlock()
		return
	}
	if i.running[sourceID] {
		// Remember one follow-up pass so assets that arrived while the current
		// pass was running are picked up after it finishes.
		i.pending[sourceID] = true
		i.mu.Unlock()
		return
	}
	i.queued[sourceID] = true
	i.queue = append(i.queue, sourceID)
	i.mu.Unlock()
	select {
	case i.notify <- struct{}{}:
	default:
	}
}

func (i *Indexer) worker() {
	defer i.wg.Done()
	for {
		i.mu.Lock()
		if i.closed || len(i.queue) == 0 {
			i.mu.Unlock()
			select {
			case <-i.ctx.Done():
				return
			case <-i.notify:
				continue
			}
		}
		src := i.queue[0]
		i.queue = i.queue[1:]
		delete(i.queued, src)
		i.running[src] = true
		i.mu.Unlock()

		i.processSource(i.ctx, src)

		i.mu.Lock()
		delete(i.running, src)
		requeued := false
		if i.pending[src] && !i.closed {
			delete(i.pending, src)
			if !i.queued[src] {
				i.queued[src] = true
				i.queue = append(i.queue, src)
				requeued = true
			}
		}
		i.mu.Unlock()
		if !requeued {
			i.publishStatus(i.ctx, src, false, true)
		}
		select {
		case <-i.ctx.Done():
			return
		default:
		}
	}
}

func (i *Indexer) setLastErr(sourceID, msg string) {
	i.mu.Lock()
	i.lastErr[sourceID] = msg
	i.mu.Unlock()
}

// Status returns live indexing counts and runtime flags for one source.
func (i *Indexer) Status(ctx context.Context, sourceID string) protocol.VisionStatus {
	var st protocol.VisionStatus
	if i == nil {
		return st
	}
	if ctx == nil {
		ctx = context.Background()
	}
	st.Available = i.Analyzer != nil && i.Analyzer.Available()
	if i.Store != nil && sourceID != "" {
		if counts, err := i.Store.GetVisionStats(ctx, sourceID); err == nil {
			st.Indexed = counts.Indexed
			st.Total = counts.Total
			st.WithPeople = counts.WithPeople
			st.WithText = counts.WithText
		} else {
			st.LastError = err.Error()
		}
	}
	i.mu.Lock()
	if i.running != nil {
		st.Running = i.running[sourceID]
	}
	if i.lastErr != nil && i.lastErr[sourceID] != "" {
		st.LastError = i.lastErr[sourceID]
	}
	i.mu.Unlock()
	return st
}

func (i *Indexer) publishStatus(ctx context.Context, sourceID string, running bool, force bool) {
	if i.Broker == nil {
		return
	}
	st := i.Status(ctx, sourceID)
	st.Running = running
	data, _ := json.Marshal(map[string]any{
		"source_id":   sourceID,
		"available":   st.Available,
		"running":     st.Running,
		"indexed":     st.Indexed,
		"total":       st.Total,
		"with_people": st.WithPeople,
		"with_text":   st.WithText,
		"last_error":  st.LastError,
	})
	_ = force
	i.Broker.Publish(protocol.SSEEvent{Type: "vision.indexing", SourceID: sourceID, Data: data, TS: protocol.NowISO()})
}

func (i *Indexer) processSource(ctx context.Context, sourceID string) {
	if i == nil || i.Store == nil || i.Analyzer == nil || !i.Analyzer.Available() {
		return
	}
	i.setLastErr(sourceID, "")
	i.publishStatus(ctx, sourceID, true, true)
	lastPublish := time.Now()
	publishProgress := func() {
		now := time.Now()
		if now.Sub(lastPublish) < indexProgressPeriod {
			return
		}
		lastPublish = now
		i.publishStatus(ctx, sourceID, true, true)
	}
	attempted := map[int64]bool{}
	for {
		if ctx.Err() != nil {
			return
		}
		assets, err := i.Store.ListUnindexedVisionAssets(ctx, sourceID, indexBatchSize)
		if err != nil {
			if ctx.Err() == nil {
				i.setLastErr(sourceID, err.Error())
			}
			return
		}
		if len(assets) == 0 {
			return
		}
		fresh := make([]protocol.Asset, 0, len(assets))
		for _, a := range assets {
			if !attempted[a.ID] {
				fresh = append(fresh, a)
			}
		}
		if len(fresh) == 0 {
			return
		}
		stopSource := false
		progressed := false
		for _, asset := range fresh {
			if ctx.Err() != nil {
				return
			}
			attempted[asset.ID] = true
			if i.Previewer == nil {
				i.setLastErr(sourceID, "previewer unavailable")
				stopSource = true
				break
			}
			paths, err := i.Previewer.FramePaths(asset.PreviewKey)
			if err != nil || len(paths) == 0 {
				i.setLastErr(sourceID, "preview frames unavailable")
				continue
			}
			if len(paths) > 4 {
				paths = paths[:4]
			}
			res, err := i.Analyzer.Analyze(ctx, paths)
			if err != nil {
				if ctx.Err() == nil {
					i.setLastErr(sourceID, err.Error())
				} else {
					return
				}
				stopSource = true
				break
			}
			rawVec := DecodeFeatureVecBytes(res.FeatureVecB64)
			feat := protocol.AssetVision{
				AssetID:          asset.ID,
				SourceID:         asset.SourceID,
				AssetFingerprint: asset.Fingerprint,
				PersonCount:      res.PersonCount,
				FaceCount:        res.FaceCount,
				MaxFaceArea:      res.MaxFaceArea,
				Sharpness:        res.Sharpness,
				Brightness:       res.Brightness,
				OCRText:          res.OCRText,
				FeatureDim:       res.FeatureDim,
				HasEmbedding:     res.FeatureDim > 0 && len(rawVec) > 0,
				UpdatedAt:        protocol.NowISO(),
			}
			if err := i.Store.UpsertAssetVision(ctx, feat, rawVec); err != nil {
				if ctx.Err() == nil {
					i.setLastErr(sourceID, err.Error())
				}
				stopSource = true
				break
			}
			progressed = true
			publishProgress()
		}
		if stopSource || !progressed {
			return
		}
	}
}

// Close cancels the worker and waits for it to exit.
func (i *Indexer) Close() error {
	if i == nil {
		return nil
	}
	i.mu.Lock()
	if i.closed {
		i.mu.Unlock()
		i.wg.Wait()
		return nil
	}
	i.closed = true
	cancel := i.cancel
	i.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	i.wg.Wait()
	return nil
}
