package embed

import (
	"context"
	"encoding/json"
	"errors"
	"media-decision/internal/indexqueue"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"media-decision/internal/vision"
	"strconv"
	"sync"
)

const (
	indexFetchBatchSize = 32
	indexEmbedBatchSize = 16
)

// FramePathProvider resolves on-disk preview frame JPEG paths for an asset.
type FramePathProvider = indexqueue.FramePathProvider

// EventPublisher is the broker surface used by the Indexer.
type EventPublisher = indexqueue.EventPublisher

// Indexer asynchronously computes and stores SigLIP 2 image embeddings.
type Indexer struct {
	Store     *store.Store
	Previewer FramePathProvider
	Embedder  Embedder
	Broker    EventPublisher

	queue   *indexqueue.Queue
	mu      sync.Mutex
	info    ModelInfo
	hasInfo bool
}

// NewIndexer creates a background embedding indexer.
func NewIndexer(st *store.Store, previewer FramePathProvider, embedder Embedder, broker EventPublisher) *Indexer {
	ix := &Indexer{Store: st, Previewer: previewer, Embedder: embedder, Broker: broker}
	ix.queue = indexqueue.New(ix.processSource, func(ctx context.Context, sourceID string) {
		ix.publishStatus(ctx, sourceID, false)
	})
	return ix
}

// EnqueueSource non-blockingly queues a source for background embedding.
func (i *Indexer) EnqueueSource(sourceID string) {
	if i == nil || sourceID == "" || i.Embedder == nil || !i.Embedder.Available() {
		return
	}
	i.queue.Enqueue(sourceID)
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
				i.queue.SetLastError(sourceID, err.Error())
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
	st.Running = i.queue.Running(sourceID)
	if lastErr := i.queue.LastError(sourceID); lastErr != "" {
		st.LastError = lastErr
	}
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
	i.queue.SetLastError(sourceID, "")
	info, err := i.Embedder.ModelInfo(ctx)
	if err != nil {
		if ctx.Err() == nil {
			i.queue.SetLastError(sourceID, err.Error())
		}
		return
	}
	i.setInfo(info)
	modelID := info.ModelID
	if modelID == "" {
		modelID = i.Embedder.ModelID()
	}
	i.publishStatus(ctx, sourceID, true)
	progress := indexqueue.NewProgressThrottle(0)
	attempted := map[int64]bool{}
	for {
		if ctx.Err() != nil {
			return
		}
		assets, err := i.Store.ListUnindexedEmbeddingAssets(ctx, sourceID, modelID, indexFetchBatchSize)
		if err != nil {
			if ctx.Err() == nil {
				i.queue.SetLastError(sourceID, err.Error())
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
					i.queue.SetLastError(sourceID, "previewer unavailable")
					stopSource = true
					break
				}
				paths, err := i.Previewer.FramePaths(asset.PreviewKey)
				if err != nil || len(paths) == 0 {
					i.queue.SetLastError(sourceID, "preview frames unavailable")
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
					i.queue.SetLastError(sourceID, err.Error())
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
						i.queue.SetLastError(sourceID, res.Error)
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
						i.queue.SetLastError(sourceID, err.Error())
					}
					stopSource = true
					break
				}
				progressed = true
				progress.Call(func() { i.publishStatus(ctx, sourceID, true) })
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
	return i.queue.Close()
}
