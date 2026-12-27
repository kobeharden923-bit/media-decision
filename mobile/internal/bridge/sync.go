package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	mp "media-decision/mobileapi/protocol"
)

const syncBatchSize = 200

// ErrSyncRunning is returned when a sync is already in progress.
var ErrSyncRunning = errors.New("相册同步正在进行中")

// SyncOptions controls a sync run.
type SyncOptions struct {
	// SinceDays limits scanning to assets taken within N days. nil uses the
	// configured default; explicitly 0 means a full scan.
	SinceDays *int
	// Albums overrides cfg.SelectedAlbums when non-empty.
	Albums []string
}

// SyncStatus is the live status of the sync engine.
type SyncStatus struct {
	Running            bool   `json:"running"`
	Phase              string `json:"phase"`
	Scanned            int    `json:"scanned"`
	MissingFramesTotal int    `json:"missing_frames_total"`
	UploadedFrames     int    `json:"uploaded_frames"`
	Failed             int    `json:"failed"`
	LastError          string `json:"last_error,omitempty"`
	StartedAt          string `json:"started_at,omitempty"`
	FinishedAt         string `json:"finished_at,omitempty"`
}

// SyncStatus returns a copy of the current sync status.
func (b *Bridge) SyncStatus() SyncStatus {
	b.statusMu.Lock()
	defer b.statusMu.Unlock()
	return b.status
}

func (b *Bridge) updateStatus(fn func(*SyncStatus)) {
	b.statusMu.Lock()
	fn(&b.status)
	b.statusMu.Unlock()
	b.markActivity()
}

func (b *Bridge) beginSync(parent context.Context, opts SyncOptions) (context.Context, SyncStatus, error) {
	if parent == nil {
		parent = context.Background()
	}
	b.statusMu.Lock()
	if b.status.Running {
		st := b.status
		b.statusMu.Unlock()
		return nil, st, ErrSyncRunning
	}
	ctx, cancel := context.WithCancel(parent)
	b.cancelSync = cancel
	b.status = SyncStatus{
		Running:   true,
		Phase:     "scanning",
		StartedAt: time.Now().Format(time.RFC3339),
	}
	st := b.status
	b.statusMu.Unlock()
	b.markActivity()
	if parent != nil {
		b.SyncKeepAlive(parent)
	} else {
		b.SyncKeepAlive(context.Background())
	}
	return ctx, st, nil
}

func (b *Bridge) finishSync(err error) {
	b.statusMu.Lock()
	if b.cancelSync != nil {
		b.cancelSync()
		b.cancelSync = nil
	}
	b.status.Running = false
	b.status.FinishedAt = time.Now().Format(time.RFC3339)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			b.status.Phase = "cancelled"
			b.status.LastError = ""
		} else {
			b.status.Phase = "error"
			b.status.LastError = err.Error()
		}
	} else {
		b.status.Phase = "done"
	}
	b.statusMu.Unlock()
	b.markActivity()
	b.SyncKeepAlive(context.Background())
}

// StartSync begins a sync in the background and returns immediately.
func (b *Bridge) StartSync(opts SyncOptions) (SyncStatus, error) {
	ctx, st, err := b.beginSync(context.Background(), opts)
	if err != nil {
		return st, err
	}
	go func() {
		runErr := b.runSync(ctx, opts)
		b.finishSync(runErr)
	}()
	return st, nil
}

// SyncNow runs a sync synchronously (useful for tests and command-line use).
func (b *Bridge) SyncNow(ctx context.Context, opts SyncOptions) (SyncStatus, error) {
	runCtx, _, err := b.beginSync(ctx, opts)
	if err != nil {
		return b.SyncStatus(), err
	}
	runErr := b.runSync(runCtx, opts)
	b.finishSync(runErr)
	return b.SyncStatus(), runErr
}

// CancelSync requests cancellation of the current sync.
func (b *Bridge) CancelSync() SyncStatus {
	b.statusMu.Lock()
	cancel := b.cancelSync
	b.statusMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return b.SyncStatus()
}

type pendingFrame struct {
	AssetID             int64
	Asset               NativeAsset
	Count               int
	MaxWidth            int
	RequestedFrameCount int
}

type syncBatchResponse struct {
	SourceID               string                          `json:"source_id"`
	Generation             int64                           `json:"generation"`
	Upserted               int                             `json:"upserted"`
	Missing                int                             `json:"missing"`
	MissingMarked          int64                           `json:"missing_marked"`
	Total                  int                             `json:"total"`
	MissingPreviewAssetIDs []int64                         `json:"missing_preview_asset_ids"`
	TargetFrameCount       int                             `json:"target_frame_count"`
	TargetMaxWidth         int                             `json:"target_max_width"`
	Assets                 []mp.MobileSyncedAsset          `json:"assets"`
	AssetMap               map[string]mp.MobileSyncedAsset `json:"asset_map"`
}

type frameUploadResponse struct {
	OK                bool    `json:"ok"`
	AssetID           int64   `json:"asset_id"`
	PreviewKey        string  `json:"preview_key"`
	PreviewFrameCount int     `json:"preview_frame_count"`
	Duration          float64 `json:"duration"`
}

func (b *Bridge) runSync(ctx context.Context, opts SyncOptions) error {
	cfg := b.cfgStore.Get()
	days := cfg.DefaultSinceDays
	if opts.SinceDays != nil {
		days = *opts.SinceDays
	}
	if days < 0 {
		days = 0
	}

	perm, err := b.lib.RequestPermission(ctx)
	if err != nil {
		return fmt.Errorf("请求照片库权限失败: %w", err)
	}
	if perm != PermissionAuthorized && perm != PermissionLimited {
		return fmt.Errorf("照片库访问权限不足: %s", perm)
	}

	retryMismatch := true
	for {
		cfg = b.cfgStore.Get()
		cfg, err = b.ensureDefaultDeviceName(ctx, cfg)
		if err != nil {
			return err
		}
		sourceID, err := b.ensureSource(ctx, cfg)
		if err != nil {
			return err
		}
		cfg = b.cfgStore.Get()
		if cfg.SourceID != sourceID {
			if _, err := b.UpdateConfig(ConfigPatch{SourceID: &sourceID}); err != nil {
				return err
			}
			cfg = b.cfgStore.Get()
		}

		err = b.runSyncPass(ctx, cfg, sourceID, opts, days)
		if err == nil {
			now := time.Now().Format(time.RFC3339)
			_ = b.cfgStore.Update(func(c *Config) error {
				c.LastSyncAt = now
				return nil
			})
			return nil
		}
		if isSourceDeviceMismatchError(err) && retryMismatch {
			retryMismatch = false
			empty := ""
			if _, uerr := b.UpdateConfig(ConfigPatch{SourceID: &empty}); uerr != nil {
				return uerr
			}
			b.updateStatus(func(s *SyncStatus) {
				s.Phase = "scanning"
				s.Scanned = 0
				s.MissingFramesTotal = 0
				s.UploadedFrames = 0
				s.Failed = 0
				s.LastError = ""
			})
			continue
		}
		return err
	}
}

func (b *Bridge) runSyncPass(ctx context.Context, cfg Config, sourceID string, opts SyncOptions, days int) error {
	fullScan := days <= 0
	var cutoff int64
	if !fullScan {
		cutoff = time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
	}
	gen := time.Now().UnixNano()

	effectiveAlbums := opts.Albums
	if len(effectiveAlbums) == 0 && len(cfg.SelectedAlbums) > 0 {
		effectiveAlbums = cfg.SelectedAlbums
	}
	var albumSet map[string]bool
	if len(effectiveAlbums) > 0 {
		albumSet = make(map[string]bool, len(effectiveAlbums))
		for _, alb := range effectiveAlbums {
			albumSet[alb] = true
		}
	}

	missingByKey := map[string]pendingFrame{}
	var pendingBatch []NativeAsset
	sentAnyBatch := false
	sentComplete := false

	flushChunk := func(chunk []NativeAsset, complete bool) error {
		resp, err := b.syncBatch(ctx, cfg, sourceID, gen, chunk, complete)
		if err != nil {
			return err
		}
		sentAnyBatch = true
		if complete {
			sentComplete = true
		}
		b.updateStatus(func(s *SyncStatus) { s.Scanned += len(chunk) })

		// Adopt Hub-configured preview target (clamped to the supported range).
		targetFrames := resp.TargetFrameCount
		if targetFrames <= 0 {
			targetFrames = cfg.FrameCount
		}
		targetFrames = clampFrameCount(targetFrames)
		targetWidth := resp.TargetMaxWidth
		if targetWidth <= 0 {
			targetWidth = cfg.MaxWidth
		}
		targetWidth = clampPreviewWidth(targetWidth)

		localByKey := make(map[string]NativeAsset, len(chunk))
		for _, a := range chunk {
			localByKey[assetKeyOf(a)] = a
		}
		idToKey := map[int64]string{}
		syncedByKey := map[string]mp.MobileSyncedAsset{}
		for key, sa := range resp.AssetMap {
			idToKey[sa.ID] = key
			syncedByKey[key] = sa
		}
		for _, sa := range resp.Assets {
			if _, ok := idToKey[sa.ID]; !ok {
				idToKey[sa.ID] = sa.AssetKey
			}
			if _, ok := syncedByKey[sa.AssetKey]; !ok {
				syncedByKey[sa.AssetKey] = sa
			}
		}
		missingIDs := map[int64]bool{}
		for _, id := range resp.MissingPreviewAssetIDs {
			missingIDs[id] = true
			key := idToKey[id]
			if key == "" {
				continue
			}
			a, ok := localByKey[key]
			if !ok {
				continue
			}
			// Always trust the Hub's missing_preview_asset_ids list. If the
			// Hub rebuilt its database or evicted preview cache files it
			// explicitly asks for frames, so never skip based on local state.
			item := pendingFrame{AssetID: id, Asset: a, Count: 1, MaxWidth: targetWidth}
			if isVideoAsset(a) {
				item.Count = targetFrames
				item.RequestedFrameCount = targetFrames
			}
			missingByKey[key] = item
		}
		// If Hub increased target_frame_count, existing videos with fewer
		// uploaded frames should be refetched once per target change. Short
		// videos whose actual frame count stays lower are not retried forever
		// because RequestedFrameCount is persisted in preview state.
		for key, sa := range syncedByKey {
			a, ok := localByKey[key]
			if !ok || !isVideoAsset(a) {
				continue
			}
			if sa.PreviewFrameCount >= targetFrames {
				continue
			}
			if missingIDs[sa.ID] {
				continue
			}
			rec, hasRec := b.previewRecord(sourceID, key)
			if hasRec && rec.RequestedFrameCount == targetFrames {
				continue
			}
			missingByKey[key] = pendingFrame{
				AssetID: sa.ID, Asset: a, Count: targetFrames, MaxWidth: targetWidth,
				RequestedFrameCount: targetFrames,
			}
		}
		return nil
	}

	offset := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := b.lib.ScanAssets(ctx, ScanRequest{
			SinceTimestamp: cutoff,
			Offset:         offset,
			Limit:          syncBatchSize,
			Albums:         effectiveAlbums,
		})
		if err != nil {
			return fmt.Errorf("扫描相册失败: %w", err)
		}
		items := page.Items
		if len(items) == 0 {
			if page.HasMore {
				return errors.New("扫描相册返回空页但 has_more=true")
			}
			break
		}
		for _, a := range items {
			if albumSet != nil && !albumSet[a.AlbumName] {
				continue
			}
			pendingBatch = append(pendingBatch, a)
		}
		for len(pendingBatch) > syncBatchSize || (len(pendingBatch) == syncBatchSize && page.HasMore) {
			if err := flushChunk(pendingBatch[:syncBatchSize], false); err != nil {
				return err
			}
			pendingBatch = pendingBatch[syncBatchSize:]
		}
		if !page.HasMore {
			break
		}
		next := offset + len(items)
		if next <= offset {
			return errors.New("扫描相册 offset 未前进")
		}
		offset = next
	}

	for len(pendingBatch) > syncBatchSize {
		if err := flushChunk(pendingBatch[:syncBatchSize], false); err != nil {
			return err
		}
		pendingBatch = pendingBatch[syncBatchSize:]
	}
	if !sentAnyBatch || len(pendingBatch) > 0 || (fullScan && !sentComplete) {
		if err := flushChunk(pendingBatch, fullScan); err != nil {
			return err
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if len(missingByKey) > 0 {
		if err := b.uploadMissingFrames(ctx, cfg, sourceID, missingByKey); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func assetKeyOf(a NativeAsset) string {
	if key := strings.TrimSpace(a.LocalID); key != "" {
		return key
	}
	return strings.TrimSpace(a.Filename)
}

func fingerprintOf(a NativeAsset) string {
	return mp.Fingerprint(a.Size, float64(a.TakenAt))
}

func clampFrameCount(v int) int {
	if v < 1 {
		return 1
	}
	if v > 6 {
		return 6
	}
	return v
}

func clampPreviewWidth(v int) int {
	if v < 128 {
		return 128
	}
	if v > 1280 {
		return 1280
	}
	return v
}

func isVideoAsset(a NativeAsset) bool {
	if strings.EqualFold(strings.TrimSpace(a.MediaType), mp.MediaTypeVideo) {
		return true
	}
	if strings.TrimSpace(a.MediaType) != "" {
		return false
	}
	return mediaTypeFromFilename(a.Filename) == mp.MediaTypeVideo
}

func mediaTypeFromFilename(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".mp4", ".mov", ".m4v", ".3gp", ".mkv", ".webm", ".avi":
		return mp.MediaTypeVideo
	default:
		return mp.MediaTypeImage
	}
}

func (b *Bridge) buildMobileAsset(cfg Config, sourceID string, a NativeAsset) mp.MobileAsset {
	filename := strings.TrimSpace(a.Filename)
	if filename == "" {
		filename = assetKeyOf(a)
	}
	folder := strings.TrimSpace(a.AlbumName)
	rel := filename
	if folder != "" {
		rel = folder + "/" + filename
	}
	mediaType := strings.TrimSpace(a.MediaType)
	if mediaType == "" {
		mediaType = mediaTypeFromFilename(filename)
	}
	ma := mp.MobileAsset{
		AssetKey:  assetKeyOf(a),
		RelPath:   rel,
		Filename:  filename,
		Folder:    folder,
		MediaType: mediaType,
		Size:      a.Size,
		Mtime:     float64(a.TakenAt),
		TakenAt:   a.TakenAt,
		Width:     a.Width,
		Height:    a.Height,
		Duration:  a.Duration,
	}
	ma.Fingerprint = mp.Fingerprint(a.Size, float64(a.TakenAt))
	if rec, ok := b.previewRecord(sourceID, ma.AssetKey); ok &&
		rec.Fingerprint == ma.Fingerprint && rec.PreviewKey != "" && rec.FrameCount > 0 {
		ma.PreviewKey = rec.PreviewKey
		ma.PreviewFrameCount = rec.FrameCount
	}
	return ma
}

func (b *Bridge) syncBatch(ctx context.Context, cfg Config, sourceID string, generation int64, assets []NativeAsset, complete bool) (syncBatchResponse, error) {
	req := mp.MobileSyncRequest{
		Assets:         make([]mp.MobileAsset, 0, len(assets)),
		SeenGeneration: generation,
		Complete:       complete,
		DeviceInfo:     b.deviceInfoPayload(ctx, cfg),
	}
	for _, a := range assets {
		req.Assets = append(req.Assets, b.buildMobileAsset(cfg, sourceID, a))
	}
	var resp syncBatchResponse
	endpoint := "/api/v1/mobile/" + url.PathEscape(sourceID) + "/sync"
	if err := b.hubJSONWithConfig(ctx, cfg, http.MethodPost, endpoint, req, &resp); err != nil {
		return resp, err
	}
	return resp, nil
}

func (b *Bridge) uploadMissingFrames(ctx context.Context, cfg Config, sourceID string, missing map[string]pendingFrame) error {
	b.updateStatus(func(s *SyncStatus) {
		s.Phase = "uploading"
		s.MissingFramesTotal = len(missing)
	})

	jobsCh := make(chan pendingFrame)
	var wg sync.WaitGroup
	workers := 3
	if len(missing) < workers {
		workers = len(missing)
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobsCh {
				if ctx.Err() != nil {
					return
				}
				b.processFrameItem(ctx, cfg, sourceID, item)
			}
		}()
	}
loop:
	for _, item := range missing {
		select {
		case <-ctx.Done():
			break loop
		case jobsCh <- item:
		}
	}
	close(jobsCh)
	wg.Wait()
	b.savePreviewState()
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func (b *Bridge) processFrameItem(ctx context.Context, cfg Config, sourceID string, item pendingFrame) {
	asset := item.Asset
	mediaType := strings.TrimSpace(asset.MediaType)
	if mediaType == "" {
		mediaType = mediaTypeFromFilename(asset.Filename)
	}
	maxWidth := item.MaxWidth
	if maxWidth <= 0 {
		maxWidth = cfg.MaxWidth
	}
	if maxWidth <= 0 {
		maxWidth = defaultMaxWidth
	}
	maxWidth = clampPreviewWidth(maxWidth)
	count := 1
	requestedFrameCount := 0
	if mediaType == mp.MediaTypeVideo {
		count = item.Count
		if count <= 0 {
			count = cfg.FrameCount
		}
		if count <= 0 {
			count = defaultFrames
		}
		count = clampFrameCount(count)
		requestedFrameCount = item.RequestedFrameCount
		if requestedFrameCount <= 0 {
			requestedFrameCount = count
		}
		requestedFrameCount = clampFrameCount(requestedFrameCount)
	}
	frames, duration, err := b.lib.GetFrames(ctx, FramesRequest{
		LocalID:   asset.LocalID,
		MediaType: mediaType,
		MaxWidth:  maxWidth,
		Count:     count,
	})
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		b.recordFrameFailure(err)
		return
	}
	if len(frames) == 0 {
		b.recordFrameFailure(errors.New("未获取到预览帧"))
		return
	}
	if len(frames) > 6 {
		frames = frames[:6]
	}
	up, err := b.uploadFrames(ctx, cfg, sourceID, item.AssetID, frames, duration)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		b.recordFrameFailure(err)
		return
	}
	frameCount := up.PreviewFrameCount
	if frameCount <= 0 {
		frameCount = len(frames)
	}
	b.savePreviewRecord(sourceID, assetKeyOf(asset), previewRecord{
		Fingerprint:         fingerprintOf(asset),
		PreviewKey:          up.PreviewKey,
		FrameCount:          frameCount,
		RequestedFrameCount: requestedFrameCount,
	})
	b.updateStatus(func(s *SyncStatus) {
		s.UploadedFrames += len(frames)
	})
}

func (b *Bridge) recordFrameFailure(err error) {
	b.updateStatus(func(s *SyncStatus) {
		s.Failed++
		if s.LastError == "" {
			s.LastError = err.Error()
		}
	})
}

func (b *Bridge) uploadFrames(ctx context.Context, cfg Config, sourceID string, assetID int64, frames [][]byte, duration float64) (frameUploadResponse, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for i, frame := range frames {
		fw, err := mw.CreateFormFile("frames", fmt.Sprintf("frame_%d.jpg", i))
		if err != nil {
			return frameUploadResponse{}, err
		}
		if _, err := fw.Write(frame); err != nil {
			return frameUploadResponse{}, err
		}
	}
	if err := mw.WriteField("duration", formatFloat(duration)); err != nil {
		return frameUploadResponse{}, err
	}
	if err := mw.Close(); err != nil {
		return frameUploadResponse{}, err
	}
	endpoint := fmt.Sprintf("/api/v1/mobile/%s/assets/%d/frames", url.PathEscape(sourceID), assetID)
	var up frameUploadResponse
	if err := b.hubRequestBytes(ctx, cfg, http.MethodPost, endpoint, buf.Bytes(), mw.FormDataContentType(), &up); err != nil {
		return up, err
	}
	if up.PreviewKey == "" {
		return up, errors.New("Hub 未返回 preview_key")
	}
	return up, nil
}

func sourceDeviceID(s mp.Source) string {
	if s.DeviceInfo == nil {
		return ""
	}
	id, ok := s.DeviceInfo["device_id"].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(id)
}

func (b *Bridge) ensureSource(ctx context.Context, cfg Config) (string, error) {
	updated, err := b.ensureDefaultDeviceName(ctx, cfg)
	if err != nil {
		return "", err
	}
	cfg = updated
	var sources []mp.Source
	if err := b.hubJSONWithConfig(ctx, cfg, http.MethodGet, "/api/v1/sources", nil, &sources); err != nil {
		return "", err
	}
	if cfg.SourceID != "" {
		for _, s := range sources {
			if s.ID != cfg.SourceID || s.Kind != mp.SourceKindMobile {
				continue
			}
			owner := sourceDeviceID(s)
			if owner == "" || owner == cfg.DeviceID {
				return s.ID, nil
			}
			// Conflict: another phone has already claimed this old source.
			// Never reuse it; look for our own source or create one below.
			break
		}
	}
	if cfg.DeviceID != "" {
		for _, s := range sources {
			if s.Kind == mp.SourceKindMobile && sourceDeviceID(s) == cfg.DeviceID {
				sourceID := s.ID
				if cfg.SourceID != sourceID {
					if _, err := b.UpdateConfig(ConfigPatch{SourceID: &sourceID}); err != nil {
						return "", err
					}
				}
				return sourceID, nil
			}
		}
	}
	name := strings.TrimSpace(cfg.DeviceName)
	if name == "" {
		name = defaultDevice
	}
	var created mp.Source
	body := map[string]any{
		"name":        name,
		"kind":        mp.SourceKindMobile,
		"device_info": b.deviceInfoPayload(ctx, cfg),
	}
	if err := b.hubJSONWithConfig(ctx, cfg, http.MethodPost, "/api/v1/sources", body, &created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", errors.New("Hub 创建手机源失败: 缺少 source_id")
	}
	sourceID := created.ID
	if _, err := b.UpdateConfig(ConfigPatch{SourceID: &sourceID}); err != nil {
		return "", err
	}
	return sourceID, nil
}

// findSourceID locates the current mobile source without creating one.
func (b *Bridge) findSourceID(ctx context.Context, cfg Config) (string, error) {
	if strings.TrimSpace(cfg.SourceID) != "" {
		return cfg.SourceID, nil
	}
	var sources []mp.Source
	if err := b.hubJSONWithConfig(ctx, cfg, http.MethodGet, "/api/v1/sources", nil, &sources); err != nil {
		return "", err
	}
	if cfg.DeviceID == "" {
		return "", nil
	}
	for _, s := range sources {
		if s.Kind == mp.SourceKindMobile && sourceDeviceID(s) == cfg.DeviceID {
			sourceID := s.ID
			_, _ = b.UpdateConfig(ConfigPatch{SourceID: &sourceID})
			return sourceID, nil
		}
	}
	return "", nil
}
