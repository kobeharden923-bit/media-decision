package vision

import (
	"context"
	"encoding/json"
	"media-decision/internal/indexqueue"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
)

const indexBatchSize = 32

// FramePathProvider resolves on-disk preview frame JPEG paths for an asset's
// stored preview key. media.Previewer implements this method.
type FramePathProvider = indexqueue.FramePathProvider

// EventPublisher is the small broker surface used by the Indexer (avoids an
// import cycle with internal/jobs).
type EventPublisher = indexqueue.EventPublisher

// Indexer asynchronously computes and stores Apple Vision metadata for assets.
type Indexer struct {
	Store     *store.Store
	Previewer FramePathProvider
	Analyzer  Analyzer
	Broker    EventPublisher

	queue *indexqueue.Queue
}

// NewIndexer creates a background Vision indexer.
func NewIndexer(st *store.Store, previewer FramePathProvider, analyzer Analyzer, broker EventPublisher) *Indexer {
	ix := &Indexer{Store: st, Previewer: previewer, Analyzer: analyzer, Broker: broker}
	ix.queue = indexqueue.New(ix.processSource, func(ctx context.Context, sourceID string) {
		ix.publishStatus(ctx, sourceID, false)
	})
	return ix
}

// EnqueueSource non-blockingly queues a source for background indexing.
// Duplicate requests for a queued/running source are coalesced.
func (i *Indexer) EnqueueSource(sourceID string) {
	if i == nil || sourceID == "" || i.Analyzer == nil || !i.Analyzer.Available() {
		return
	}
	i.queue.Enqueue(sourceID)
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
		"source_id":   sourceID,
		"available":   st.Available,
		"running":     st.Running,
		"indexed":     st.Indexed,
		"total":       st.Total,
		"with_people": st.WithPeople,
		"with_text":   st.WithText,
		"last_error":  st.LastError,
	})
	i.Broker.Publish(protocol.SSEEvent{Type: "vision.indexing", SourceID: sourceID, Data: data, TS: protocol.NowISO()})
}

func (i *Indexer) processSource(ctx context.Context, sourceID string) {
	if i == nil || i.Store == nil || i.Analyzer == nil || !i.Analyzer.Available() {
		return
	}
	i.queue.SetLastError(sourceID, "")
	i.publishStatus(ctx, sourceID, true)
	progress := indexqueue.NewProgressThrottle(0)
	attempted := map[int64]bool{}
	for {
		if ctx.Err() != nil {
			return
		}
		assets, err := i.Store.ListUnindexedVisionAssets(ctx, sourceID, indexBatchSize)
		if err != nil {
			if ctx.Err() == nil {
				i.queue.SetLastError(sourceID, err.Error())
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
			res, err := i.Analyzer.Analyze(ctx, paths)
			if err != nil {
				if ctx.Err() == nil {
					i.queue.SetLastError(sourceID, err.Error())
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
					i.queue.SetLastError(sourceID, err.Error())
				}
				stopSource = true
				break
			}
			progressed = true
			progress.Call(func() { i.publishStatus(ctx, sourceID, true) })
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
