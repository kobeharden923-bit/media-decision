package bridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	mp "media-decision/mobileapi/protocol"
)

// trashBatchSize caps the local IDs passed to one native TrashAssets call so
// Android's binder transaction limit (createTrashRequest) is never exceeded.
const trashBatchSize = 200

// PendingDeletes is the mobile pending-delete queue summary.
type PendingDeletes struct {
	SourceID string            `json:"source_id"`
	Count    int               `json:"count"`
	Intents  []mp.DeleteIntent `json:"intents"`
}

// DeleteExecutionResult summarizes ExecutePendingDeletes.
type DeleteExecutionResult struct {
	Requested int      `json:"requested"`
	Confirmed int      `json:"confirmed"`
	Cancelled int      `json:"cancelled"`
	Failed    int      `json:"failed"`
	Errors    []string `json:"errors"`
}

// GetPendingDeletes fetches pending delete intents for the mobile source.
func (b *Bridge) GetPendingDeletes(ctx context.Context) (PendingDeletes, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := b.cfgStore.Get()
	if strings.TrimSpace(cfg.HubURL) == "" {
		return PendingDeletes{Intents: []mp.DeleteIntent{}}, errors.New("尚未配置 Hub 地址")
	}
	sourceID, err := b.findSourceID(ctx, cfg)
	if err != nil {
		return PendingDeletes{Intents: []mp.DeleteIntent{}}, err
	}
	if sourceID == "" {
		return PendingDeletes{Intents: []mp.DeleteIntent{}}, nil
	}
	var intents []mp.DeleteIntent
	endpoint := "/api/v1/mobile/" + url.PathEscape(sourceID) + "/delete-intents?state=pending"
	if err := b.hubJSONWithConfig(ctx, cfg, http.MethodGet, endpoint, nil, &intents); err != nil {
		return PendingDeletes{SourceID: sourceID, Intents: []mp.DeleteIntent{}}, err
	}
	if intents == nil {
		intents = []mp.DeleteIntent{}
	}
	return PendingDeletes{SourceID: sourceID, Count: len(intents), Intents: intents}, nil
}

// CancelDeleteResult is returned when a pending delete intent is cancelled and
// the asset is reset to pending under the currently active rule signature.
type CancelDeleteResult struct {
	OK           bool   `json:"ok"`
	IntentID     int64  `json:"intent_id"`
	AssetID      int64  `json:"asset_id"`
	AssetKey     string `json:"asset_key"`
	Status       string `json:"status"`
	PendingCount int    `json:"pending_count"`
}

// CancelPendingDelete asks the Hub to cancel one pending delete intent and
// reset that asset to pending for the active rule signature.
func (b *Bridge) CancelPendingDelete(ctx context.Context, intentID int64) (CancelDeleteResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if intentID <= 0 {
		return CancelDeleteResult{}, errors.New("invalid intent id")
	}
	cfg := b.cfgStore.Get()
	if strings.TrimSpace(cfg.HubURL) == "" {
		return CancelDeleteResult{}, errors.New("尚未配置 Hub 地址")
	}
	sourceID, err := b.findSourceID(ctx, cfg)
	if err != nil {
		return CancelDeleteResult{}, err
	}
	if sourceID == "" {
		return CancelDeleteResult{}, errors.New("尚未找到手机源，请先完成同步")
	}
	endpoint := "/api/v1/mobile/" + url.PathEscape(sourceID) + "/delete-intents/" + strconv.FormatInt(intentID, 10) + "/cancel"
	var res CancelDeleteResult
	if err := b.hubJSONWithConfig(ctx, cfg, http.MethodPost, endpoint, nil, &res); err != nil {
		return CancelDeleteResult{}, err
	}
	return res, nil
}

// ExecutePendingDeletes asks the phone to move pending-delete assets to the
// system trash in batches of at most 200, then acknowledges results to the Hub.
// Assets where the user cancels stay pending and are not acknowledged.
func (b *Bridge) ExecutePendingDeletes(ctx context.Context) (DeleteExecutionResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res := DeleteExecutionResult{Errors: []string{}}
	pending, err := b.GetPendingDeletes(ctx)
	if err != nil {
		return res, err
	}
	intents := pending.Intents
	res.Requested = len(intents)
	if len(intents) == 0 {
		return res, nil
	}
	cfg := b.cfgStore.Get()
	sourceID := pending.SourceID
	if sourceID == "" {
		sourceID = cfg.SourceID
	}

	outcomes := map[string]TrashOutcome{}
	batchErrs := map[string]string{}
	for i := 0; i < len(intents); i += trashBatchSize {
		end := i + trashBatchSize
		if end > len(intents) {
			end = len(intents)
		}
		batch := intents[i:end]
		localIDs := make([]string, 0, len(batch))
		for _, it := range batch {
			localIDs = append(localIDs, it.AssetKey)
		}
		results, trashErr := b.lib.TrashAssets(ctx, localIDs)
		if trashErr != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			for _, it := range batch {
				batchErrs[it.AssetKey] = trashErr.Error()
			}
			continue
		}
		for _, out := range results {
			outcomes[out.LocalID] = out
		}
	}

	acks := make([]mp.DeleteIntentAck, 0, len(intents))
	confirmedIDs := make([]string, 0, len(intents))
	for _, it := range intents {
		out, ok := outcomes[it.AssetKey]
		if !ok {
			if errMsg, ok := batchErrs[it.AssetKey]; ok {
				res.Failed++
				res.Errors = append(res.Errors, fmt.Sprintf("%s: %s", it.AssetKey, errMsg))
				acks = append(acks, mp.DeleteIntentAck{
					IntentID: it.ID, AssetKey: it.AssetKey,
					Status: mp.IntentStateFailed, Error: errMsg,
				})
				continue
			}
			errMsg := "系统删除未返回结果"
			res.Failed++
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %s", it.AssetKey, errMsg))
			acks = append(acks, mp.DeleteIntentAck{
				IntentID: it.ID, AssetKey: it.AssetKey,
				Status: mp.IntentStateFailed, Error: errMsg,
			})
			continue
		}
		switch out.Status {
		case TrashStatusConfirmedDeleted:
			res.Confirmed++
			confirmedIDs = append(confirmedIDs, it.AssetKey)
			acks = append(acks, mp.DeleteIntentAck{
				IntentID: it.ID, AssetKey: it.AssetKey,
				Status: mp.IntentStateConfirmedDeleted,
			})
		case TrashStatusCancelled:
			// User cancelled the system delete dialog: keep the intent
			// pending on the Hub so it is not silently lost or marked failed.
			res.Cancelled++
		default:
			errMsg := strings.TrimSpace(out.Error)
			if errMsg == "" {
				errMsg = "系统删除失败"
			}
			res.Failed++
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %s", it.AssetKey, errMsg))
			acks = append(acks, mp.DeleteIntentAck{
				IntentID: it.ID, AssetKey: it.AssetKey,
				Status: mp.IntentStateFailed, Error: errMsg,
			})
		}
	}
	if len(acks) > 0 {
		endpoint := "/api/v1/mobile/" + url.PathEscape(sourceID) + "/delete-intents/ack"
		body := map[string]any{"acks": acks}
		if err := b.hubJSONWithConfig(ctx, cfg, http.MethodPost, endpoint, body, nil); err != nil {
			return res, err
		}
	}
	if b.thumbCache != nil && len(confirmedIDs) > 0 {
		b.thumbCache.invalidateLocalIDs(confirmedIDs)
	}
	return res, nil
}
