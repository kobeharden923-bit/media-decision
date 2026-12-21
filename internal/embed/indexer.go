package embed

import (
	"context"
	"encoding/json"
	"errors"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"media-decision/internal/vision"
	"strconv"
	"sync"
	"time"
)

const (
	indexFetchBatchSize = 32
	indexEmbedBatchSize = 16
	indexProgressPeriod = 500 * time.Millisecond
)

// FramePathProvider resolves on-disk preview frame JPEG paths for an asset.
type FramePathProvider interface {
	FramePaths(previewKey string) ([]string, error)
}

// EventPublisher is the broker surface used by the Indexer.
type EventPublisher interface {
	Publish(e protocol.SSEEvent)
}

// Indexer asynchronously computes and stores SigLIP 2 image embeddings.
type Indexer struct {
	Store     *store.Store
	Previewer FramePathProvider
	Embedder  Embedder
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
	info    ModelInfo
	hasInfo bool
	notify  chan struct{}
	wg      sync.WaitGroup
}

// NewIndexer creates a background embedding indexer and starts its worker.
func NewIndexer(st *store.Store, previewer FramePathProvider, embedder Embedder, broker EventPublisher) *Indexer {
	ix := &Indexer{
		Store: st, Previewer: previewer, Embedder: embedder, Broker: broker,
		queued: map[string]bool{}, running: map[string]bool{}, pending: map[string]bool{},
		lastErr: map[string]string{}, notify: make(chan struct{}, 1),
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

// EnqueueSource non-blockingly queues a source for background embedding.
func (i *Indexer) EnqueueSource(sourceID string) {
	if i == nil || sourceID == "" || i.Embedder == nil || !i.Embedder.Available() {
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
			i.publishStatus(i.ctx, src, false)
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
	if i.lastErr != nil {
		i.lastErr[sourceID] = msg
	}
	i.mu.Unlock()
}

func (i *Indexer) setInfo(info ModelInfo) {
	i.mu.Lock()
	i.info = info
	i.hasInfo = true
	i.mu.Unlock()
}

func (i *Indexer) cachedInfo() (ModelInfo, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.info, i.hasInfo
}

// Status returns live indexing counts and runtime flags for one source.
func (i *Indexer) Status(ctx context.Context, sourceID string) protocol.EmbedStatus {
	var st protocol.EmbedStatus
	if i == nil {
		return st
	}
	if ctx == nil {
		ctx = context.Background()
	}
	available := i.Embedder != nil && i.Embedder.Available()
	st.Available = available
	if i.Embedder != nil {
		st.ModelID = i.Embedder.ModelID()
	}
	if available {
		info, ok := i.cachedInfo()
		if !ok {
			// Probe lazily once so status exposes device/dim even before indexing.
			if probed, err := i.Embedder.ModelInfo(ctx); err == nil {
				info = probed
				i.setInfo(info)
				ok = true
			} else {
				i.setLastErr(sourceID, err.Error())
			}
		}
		if ok {
			if info.ModelID != "" {
				st.ModelID = info.ModelID
			}
			st.Device = info.Device
			st.Dim = info.Dim
		}
	}
	if i.Store != nil && sourceID != "" {
		if counts, err := i.Store.GetEmbeddingStats(ctx, sourceID, st.ModelID); err == nil {
			st.Indexed = counts.Indexed
			st.Total = counts.Total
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

func (i *Indexer) publishStatus(ctx context.Context, sourceID string, running bool) {
	if i.Broker == nil {
		return
	}
	st := i.Status(ctx, sourceID)
	st.Running = running
	data, _ := json.Marshal(map[string]any{
		"source_id": sourceID, "available": st.Available, "running": st.Running,
		"indexed": st.Indexed, "total": st.Total, "model_id": st.ModelID,
		"device": st.Device, "dim": st.Dim, "last_error": st.LastError,
	})
	i.Broker.Publish(protocol.SSEEvent{Type: "embed.indexing", SourceID: sourceID, Data: data, TS: protocol.NowISO()})
}

func (i *Indexer) processSource(ctx context.Context, sourceID string) {
	if i == nil || i.Store == nil || i.Embedder == nil || !i.Embedder.Available() {
		return
	}
	i.setLastErr(sourceID, "")
	info, err := i.Embedder.ModelInfo(ctx)
	if err != nil {
		if ctx.Err() == nil {
			i.setLastErr(sourceID, err.Error())
		}
		return
	}
	i.setInfo(info)
	modelID := info.ModelID
	if modelID == "" {
		modelID = i.Embedder.ModelID()
	}
	i.publishStatus(ctx, sourceID, true)
	lastPublish := time.Now()
	publishProgress := func() {
		now := time.Now()
		if now.Sub(lastPublish) < indexProgressPeriod {
			return
		}
		lastPublish = now
		i.publishStatus(ctx, sourceID, true)
	}
	attempted := map[int64]bool{}
	for {
		if ctx.Err() != nil {
			return
		}
		assets, err := i.Store.ListUnindexedEmbeddingAssets(ctx, sourceID, modelID, indexFetchBatchSize)
		if err != nil {
			if ctx.Err() == nil {
				i.setLastErr(sourceID, err.Error())
			}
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
		progressed := false
		stopSource := false
		for start := 0; start < len(fresh); start += indexEmbedBatchSize {
			if ctx.Err() != nil {
				return
			}
			end := start + indexEmbedBatchSize
			if end > len(fresh) {
				end = len(fresh)
			}
			chunk := fresh[start:end]
			items := make([]ImageItem, 0, len(chunk))
			validAssets := make([]protocol.Asset, 0, len(chunk))
			for _, asset := range chunk {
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
				items = append(items, ImageItem{Key: strconv.FormatInt(asset.ID, 10), Paths: paths})
				validAssets = append(validAssets, asset)
			}
			if stopSource {
				return
			}
			if len(items) == 0 {
				continue
			}
			results, err := i.Embedder.EmbedImages(ctx, items)
			if err != nil {
				if ctx.Err() == nil {
					i.setLastErr(sourceID, err.Error())
				}
				if errors.Is(err, context.Canceled) || ctx.Err() != nil {
					return
				}
				stopSource = true
				break
			}
			now := protocol.NowISO()
			upserts := make([]store.AssetEmbedding, 0, len(results))
			for idx, res := range results {
				if idx >= len(validAssets) {
					break
				}
				asset := validAssets[idx]
				if !res.OK || len(res.Vec) == 0 {
					if res.Error != "" {
						i.setLastErr(sourceID, res.Error)
					}
					continue
				}
				raw := vision.EncodeFloat32s(res.Vec)
				if len(raw) == 0 {
					continue
				}
				dim := res.Dim
				if dim <= 0 {
					dim = len(res.Vec)
				}
				upserts = append(upserts, store.AssetEmbedding{
					AssetID: asset.ID, SourceID: sourceID, ModelID: modelID,
					AssetFingerprint: asset.Fingerprint, Dim: dim, Vector: raw, UpdatedAt: now,
				})
			}
			if len(upserts) > 0 {
				if err := i.Store.UpsertAssetEmbeddings(ctx, upserts); err != nil {
					if ctx.Err() == nil {
						i.setLastErr(sourceID, err.Error())
					}
					stopSource = true
					break
				}
				progressed = true
				publishProgress()
			}
			if ctx.Err() != nil {
				return
			}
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
