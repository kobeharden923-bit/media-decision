package server

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"media-decision/internal/media"
	"media-decision/internal/protocol"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (s *Server) handleCreateDeleteIntents(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("id")
	if _, err := s.Store.GetSource(r.Context(), sourceID); err != nil {
		writeStoreError(w, err)
		return
	}
	var req struct {
		AssetID    int64                       `json:"asset_id"`
		Reason     string                      `json:"reason"`
		MatchScore *int                        `json:"match_score"`
		Items      []protocol.DeleteIntentItem `json:"items"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	items := req.Items
	if len(items) == 0 && req.AssetID > 0 {
		items = append(items, protocol.DeleteIntentItem{AssetID: req.AssetID, Reason: req.Reason, MatchScore: req.MatchScore})
	}
	if len(items) == 0 {
		writeError(w, http.StatusBadRequest, "asset_id or items is required", "invalid_argument")
		return
	}
	created := 0
	for _, it := range items {
		asset, err := s.Store.GetAsset(r.Context(), it.AssetID)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if asset.SourceID != sourceID {
			writeError(w, http.StatusBadRequest, "asset does not belong to source", "invalid_argument")
			return
		}
		reason := it.Reason
		if reason == "" {
			reason = req.Reason
		}
		ms := it.MatchScore
		if ms == nil {
			ms = req.MatchScore
		}
		d := &protocol.DeleteIntent{SourceID: sourceID, AssetID: asset.ID, AssetKey: asset.AssetKey, Reason: reason, MatchScore: ms, State: protocol.IntentStatePending}
		if err := s.Store.CreateDeleteIntent(r.Context(), d); err != nil {
			writeStoreError(w, err)
			return
		}
		created++
	}
	list, _ := s.Store.ListDeleteIntents(r.Context(), sourceID, protocol.IntentStatePending)
	if list == nil {
		list = []protocol.DeleteIntent{}
	}
	data, _ := json.Marshal(map[string]any{"source_id": sourceID, "pending_count": len(list)})
	s.publish(protocol.SSEEvent{Type: "delete_intents.changed", SourceID: sourceID, Data: data})
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "created": created, "intents": list})
}

func (s *Server) handleListDeleteIntents(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("source_id")
	if sourceID == "" {
		sourceID = r.PathValue("id")
	}
	src, err := s.Store.GetSource(r.Context(), sourceID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/mobile/") && src.Kind != protocol.SourceKindMobile {
		writeError(w, http.StatusBadRequest, "source is not a mobile source", "invalid_argument")
		return
	}
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if state == "" {
		state = protocol.IntentStatePending
	}
	list, err := s.Store.ListDeleteIntents(r.Context(), sourceID, state)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if list == nil {
		list = []protocol.DeleteIntent{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleDeleteIntent(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("id")
	intentID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("intent_id")), 10, 64)
	if err != nil || intentID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid intent id", "invalid_argument")
		return
	}
	var owner string
	err = s.Store.ReadDB().QueryRowContext(r.Context(), `SELECT source_id FROM delete_intents WHERE id=?`, intentID).Scan(&owner)
	if err != nil {
		writeError(w, http.StatusNotFound, "delete intent not found", "not_found")
		return
	}
	if owner != sourceID {
		writeError(w, http.StatusNotFound, "delete intent not found", "not_found")
		return
	}
	if err := s.Store.DeleteIntent(r.Context(), intentID); err != nil {
		writeStoreError(w, err)
		return
	}
	list, _ := s.Store.ListDeleteIntents(r.Context(), sourceID, protocol.IntentStatePending)
	data, _ := json.Marshal(map[string]any{"source_id": sourceID, "pending_count": len(list)})
	s.publish(protocol.SSEEvent{Type: "delete_intents.changed", SourceID: sourceID, Data: data})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type mobileSyncedAsset = protocol.MobileSyncedAsset

type mobileSyncResponse struct {
	SourceID               string                                `json:"source_id"`
	Generation             int64                                 `json:"generation"`
	Upserted               int                                   `json:"upserted"`
	Missing                int                                   `json:"missing"`
	MissingMarked          int64                                 `json:"missing_marked"`
	Total                  int                                   `json:"total"`
	MissingPreviewAssetIDs []int64                               `json:"missing_preview_asset_ids"`
	TargetFrameCount       int                                   `json:"target_frame_count,omitempty"`
	TargetMaxWidth         int                                   `json:"target_max_width,omitempty"`
	Assets                 []protocol.MobileSyncedAsset          `json:"assets"`
	AssetMap               map[string]protocol.MobileSyncedAsset `json:"asset_map"`
}

func deviceIDFromInfo(info map[string]any) string {
	if info == nil {
		return ""
	}
	id, ok := info["device_id"].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(id)
}

func (s *Server) handleMobileSync(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("source_id")
	src, err := s.Store.GetSource(r.Context(), sourceID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if src.Kind != protocol.SourceKindMobile {
		writeError(w, http.StatusBadRequest, "source is not a mobile source", "invalid_argument")
		return
	}
	var req protocol.MobileSyncRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	existingDevID := deviceIDFromInfo(src.DeviceInfo)
	incomingDevID := deviceIDFromInfo(req.DeviceInfo)
	if existingDevID != "" && incomingDevID != "" && existingDevID != incomingDevID {
		writeError(w, http.StatusConflict, "该手机源已绑定到其他设备，请重新同步以创建独立手机源", "source_device_mismatch")
		return
	}
	gen := req.SeenGeneration
	if gen <= 0 {
		gen = time.Now().UnixNano()
	}
	resp := mobileSyncResponse{
		SourceID: sourceID, Generation: gen,
		MissingPreviewAssetIDs: []int64{},
		Assets:                 []protocol.MobileSyncedAsset{},
		AssetMap:               map[string]protocol.MobileSyncedAsset{},
	}
	type preparedMobileAsset struct {
		assetKey string
		filename string
	}
	prepared := make([]preparedMobileAsset, 0, len(req.Assets))
	inputs := make([]protocol.AssetInput, 0, len(req.Assets))
	for _, in := range req.Assets {
		assetKey := strings.TrimSpace(in.AssetKey)
		if assetKey == "" {
			assetKey = protocol.NormalizeRelPath(in.RelPath)
		}
		rel := protocol.NormalizeRelPath(in.RelPath)
		if rel == "" {
			rel = assetKey
		}
		filename := in.Filename
		if filename == "" {
			parts := strings.Split(rel, "/")
			filename = parts[len(parts)-1]
		}
		folder := in.Folder
		if folder == "" {
			folder = protocol.FolderOf(rel)
		}
		mediaType := in.MediaType
		if mediaType == "" {
			mediaType = media.MediaType(filename)
		}
		if mediaType == "" {
			mediaType = protocol.MediaTypeImage
		}
		fp := in.Fingerprint
		if fp == "" {
			fp = protocol.Fingerprint(in.Size, in.Mtime)
		}
		inputs = append(inputs, protocol.AssetInput{
			AssetKey: assetKey, AbsPath: in.AbsPath, RelPath: rel, Filename: filename,
			Folder: folder, MediaType: mediaType, Size: in.Size, Mtime: in.Mtime,
			TakenAt: in.TakenAt, Width: in.Width, Height: in.Height, Duration: in.Duration,
			Fingerprint: fp, QuickHash: in.QuickHash, SHA1Hash: in.SHA1Hash,
			PreviewKey: in.PreviewKey, PreviewFrameCount: in.PreviewFrameCount, SeenGeneration: gen,
		})
		prepared = append(prepared, preparedMobileAsset{assetKey: assetKey, filename: filename})
	}
	metas, err := s.Store.UpsertAssetsBatch(r.Context(), sourceID, inputs)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	for i, pa := range prepared {
		meta := metas[i]
		id := meta.ID
		// Preview presence is decided by what the Hub actually has on disk,
		// not by fields the client echoes back. That way a rebuilt database
		// or an LRU-evicted preview cache correctly asks the phone to upload
		// frames again. HasThumb is a read-only os.Stat and does not touch
		// directory mtime.
		previewKey, previewFrameCount := meta.PreviewKey, meta.PreviewFrameCount
		hasPreview := previewKey != "" && previewFrameCount > 0 && s.Previewer != nil && s.Previewer.HasThumb(previewKey)
		missingPreview := !hasPreview
		synced := protocol.MobileSyncedAsset{
			ID: id, AssetKey: pa.assetKey, Filename: pa.filename,
			PreviewKey: previewKey, PreviewFrameCount: previewFrameCount,
			MissingPreview: missingPreview,
		}
		resp.Assets = append(resp.Assets, synced)
		resp.AssetMap[pa.assetKey] = synced
		if missingPreview {
			resp.MissingPreviewAssetIDs = append(resp.MissingPreviewAssetIDs, id)
		}
		resp.Upserted++
	}
	if req.Complete {
		n, err := s.Store.MarkMissing(r.Context(), sourceID, gen)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		resp.MissingMarked = n
		resp.Missing = int(n)
	}
	renamed := false
	if req.DeviceInfo != nil || len(req.ExcludeDirs) > 0 {
		if req.ExcludeDirs != nil {
			src.ExcludeDirs = req.ExcludeDirs
		}
		if req.DeviceInfo != nil {
			merged := make(map[string]any, len(src.DeviceInfo)+len(req.DeviceInfo))
			for k, v := range src.DeviceInfo {
				merged[k] = v
			}
			for k, v := range req.DeviceInfo {
				merged[k] = v
			}
			if incomingDevID != "" {
				merged["device_id"] = incomingDevID
			} else if existingDevID != "" {
				merged["device_id"] = existingDevID
			}
			if rawName, ok := req.DeviceInfo["name"]; ok {
				if name, ok := rawName.(string); ok {
					if trimmed := strings.TrimSpace(name); trimmed != "" {
						merged["name"] = trimmed
						if trimmed != src.Name {
							src.Name = trimmed
							renamed = true
						}
					}
				}
			}
			src.DeviceInfo = merged
		}
		if err := s.Store.UpdateSource(r.Context(), src); err == nil && renamed {
			data, _ := json.Marshal(map[string]any{
				"source_id": src.ID, "action": "updated", "kind": src.Kind, "name": src.Name,
			})
			s.publish(protocol.SSEEvent{Type: "sources.changed", SourceID: src.ID, Data: data})
		}
	}
	_ = s.Store.ReadDB().QueryRowContext(r.Context(), `SELECT COUNT(*) FROM assets WHERE source_id=? AND state='active'`, sourceID).Scan(&resp.Total)
	if cfg, err := s.Store.GetSettings(r.Context()); err == nil {
		resp.TargetFrameCount = cfg.FrameCount
		targetWidth := cfg.MaxWidth
		if targetWidth < 512 {
			targetWidth = 512
		}
		resp.TargetMaxWidth = targetWidth
	}
	writeJSON(w, http.StatusOK, resp)
	if len(resp.MissingPreviewAssetIDs) == 0 {
		s.enqueueVisionSource(sourceID)
		s.enqueueEmbedSource(sourceID)
	}
	s.recordMobileSyncActivity(sourceID, resp.Upserted, 0, resp.MissingMarked, len(resp.MissingPreviewAssetIDs) > 0)
}

func (s *Server) recordMobileSyncActivity(sourceID string, upserted, uploadedFrames int, missingMarked int64, pendingFrames bool) {
	if s == nil || sourceID == "" {
		return
	}
	idle := s.MobileSyncIdleDelay
	if idle <= 0 {
		idle = defaultMobileSyncIdleDelay
	}
	quick := s.MobileSyncQuickDelay
	if quick <= 0 {
		quick = defaultMobileSyncQuickDelay
	}
	throttle := s.MobileSyncProgressThrottle
	if throttle <= 0 {
		throttle = defaultMobileSyncProgressThrottle
	}
	now := time.Now()
	s.mobileSyncMu.Lock()
	if s.mobileSyncClosed {
		s.mobileSyncMu.Unlock()
		return
	}
	if s.mobileSync == nil {
		s.mobileSync = map[string]*mobileSyncState{}
	}
	st := s.mobileSync[sourceID]
	first := false
	if st == nil {
		st = &mobileSyncState{}
		s.mobileSync[sourceID] = st
		first = true
	}
	prevUploadedFrames := st.uploadedFrames
	st.upserted += upserted
	st.uploadedFrames += uploadedFrames
	st.missingMarked += missingMarked
	shouldEnqueueIndexers := uploadedFrames > 0 && st.uploadedFrames/32 > prevUploadedFrames/32
	if pendingFrames {
		st.pendingFrames = true
	}
	emitProgress := first || st.lastProgress.IsZero() || now.Sub(st.lastProgress) >= throttle
	if emitProgress {
		st.lastProgress = now
	}
	delay := quick
	if st.pendingFrames {
		delay = idle
	}
	st.seq++
	mySeq := st.seq
	if st.timer != nil {
		st.timer.Stop()
	}
	st.timer = time.AfterFunc(delay, func() {
		s.finishMobileSync(sourceID, mySeq)
	})
	var progressData []byte
	if emitProgress {
		progressData, _ = json.Marshal(map[string]any{
			"source_id":       sourceID,
			"upserted":        st.upserted,
			"uploaded_frames": st.uploadedFrames,
		})
	}
	s.mobileSyncMu.Unlock()
	if emitProgress {
		s.publish(protocol.SSEEvent{Type: "mobile.syncing", SourceID: sourceID, Data: progressData})
	}
	if shouldEnqueueIndexers {
		s.enqueueVisionSource(sourceID)
		s.enqueueEmbedSource(sourceID)
	}
}

func (s *Server) finishMobileSync(sourceID string, mySeq uint64) {
	s.mobileSyncMu.Lock()
	if s.mobileSyncClosed {
		s.mobileSyncMu.Unlock()
		return
	}
	st := s.mobileSync[sourceID]
	if st == nil || st.seq != mySeq {
		s.mobileSyncMu.Unlock()
		return
	}
	upserted := st.upserted
	uploadedFrames := st.uploadedFrames
	missingMarked := st.missingMarked
	delete(s.mobileSync, sourceID)
	s.mobileSyncWG.Add(1)
	s.mobileSyncMu.Unlock()
	defer s.mobileSyncWG.Done()

	total := 0
	if s.Store != nil {
		_ = s.Store.ReadDB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM assets WHERE source_id=? AND state='active'`, sourceID).Scan(&total)
	}
	data, _ := json.Marshal(map[string]any{
		"source_id":       sourceID,
		"upserted":        upserted,
		"uploaded_frames": uploadedFrames,
		"missing_marked":  missingMarked,
		"total":           total,
	})
	s.publish(protocol.SSEEvent{Type: "mobile.synced", SourceID: sourceID, Data: data})
	s.enqueueVisionSource(sourceID)
	s.enqueueEmbedSource(sourceID)
}

func (s *Server) cancelMobileSync(sourceID string) {
	s.mobileSyncMu.Lock()
	if st := s.mobileSync[sourceID]; st != nil {
		if st.timer != nil {
			st.timer.Stop()
		}
		delete(s.mobileSync, sourceID)
	}
	s.mobileSyncMu.Unlock()
}

func (s *Server) handleMobileFrames(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("source_id")
	src, err := s.Store.GetSource(r.Context(), sourceID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if src.Kind != protocol.SourceKindMobile {
		writeError(w, http.StatusBadRequest, "source is not a mobile source", "invalid_argument")
		return
	}
	assetID, ok := parseID(w, r.PathValue("asset_id"))
	if !ok {
		return
	}
	asset, err := s.Store.GetAsset(r.Context(), assetID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if asset.SourceID != sourceID {
		writeError(w, http.StatusBadRequest, "asset does not belong to source", "invalid_argument")
		return
	}
	if s.Previewer == nil {
		writeError(w, http.StatusInternalServerError, "previewer unavailable", "internal_error")
		return
	}
	var frames [][]byte
	var duration float64
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			writeError(w, http.StatusBadRequest, err.Error(), "invalid_multipart")
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		for _, field := range []string{"frame", "frames"} {
			if r.MultipartForm == nil {
				break
			}
			for _, fh := range r.MultipartForm.File[field] {
				f, err := fh.Open()
				if err != nil {
					writeError(w, http.StatusBadRequest, err.Error(), "invalid_multipart")
					return
				}
				b, err := io.ReadAll(f)
				f.Close()
				if err != nil {
					writeError(w, http.StatusBadRequest, err.Error(), "invalid_multipart")
					return
				}
				frames = append(frames, b)
			}
		}
		if r.MultipartForm != nil {
			if v := r.MultipartForm.Value["duration"]; len(v) > 0 {
				duration, _ = strconv.ParseFloat(v[0], 64)
			}
		}
	} else {
		var req struct {
			Frames   []string `json:"frames"`
			Duration float64  `json:"duration"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
			return
		}
		duration = req.Duration
		for _, raw := range req.Frames {
			sraw := strings.TrimSpace(raw)
			if strings.HasPrefix(sraw, "data:") {
				if i := strings.IndexByte(sraw, ','); i >= 0 {
					sraw = sraw[i+1:]
				}
			}
			b, err := base64.StdEncoding.DecodeString(sraw)
			if err != nil {
				b, err = base64.RawStdEncoding.DecodeString(sraw)
			}
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid base64 frame", "invalid_argument")
				return
			}
			frames = append(frames, b)
		}
	}
	if len(frames) == 0 {
		writeError(w, http.StatusBadRequest, "no frames provided", "invalid_argument")
		return
	}
	if len(frames) > 6 {
		frames = frames[:6]
	}
	key := asset.PreviewKey
	if key == "" {
		sum := sha1.Sum([]byte(fmt.Sprintf("%s|%s|%s", sourceID, asset.AssetKey, asset.Fingerprint)))
		key = hex.EncodeToString(sum[:])[:24]
	}
	if err := s.Previewer.SaveUploadedFrames(key, frames); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), "preview_failed")
		return
	}
	if err := s.Store.UpdatePreview(r.Context(), asset.ID, key, len(frames)); err != nil {
		writeStoreError(w, err)
		return
	}
	if duration > 0 {
		_ = s.Store.UpdateAssetDuration(r.Context(), asset.ID, duration)
		asset.Duration = duration
	}
	asset.PreviewKey = key
	asset.PreviewFrameCount = len(frames)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "asset_id": asset.ID, "preview_key": key,
		"preview_frame_count": len(frames), "duration": asset.Duration,
	})
	s.recordMobileSyncActivity(sourceID, 0, 1, 0, true)
}

func (s *Server) handleMobileAck(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("source_id")
	src, err := s.Store.GetSource(r.Context(), sourceID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if src.Kind != protocol.SourceKindMobile {
		writeError(w, http.StatusBadRequest, "source is not a mobile source", "invalid_argument")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	var acks []protocol.DeleteIntentAck
	var wrapper struct {
		Acks []protocol.DeleteIntentAck `json:"acks"`
	}
	if err := json.Unmarshal(raw, &wrapper); err == nil && len(wrapper.Acks) > 0 {
		acks = wrapper.Acks
	} else if err := json.Unmarshal(raw, &acks); err != nil || len(acks) == 0 {
		var single protocol.DeleteIntentAck
		if err2 := json.Unmarshal(raw, &single); err2 != nil {
			writeError(w, http.StatusBadRequest, err2.Error(), "invalid_json")
			return
		}
		acks = []protocol.DeleteIntentAck{single}
	}
	if err := s.Store.AckDeleteIntents(r.Context(), sourceID, acks); err != nil {
		writeStoreError(w, err)
		return
	}
	data, _ := json.Marshal(map[string]any{"source_id": sourceID, "acks": acks})
	s.publish(protocol.SSEEvent{Type: "mobile.ack", SourceID: sourceID, Data: data})
	list, _ := s.Store.ListDeleteIntents(r.Context(), sourceID, protocol.IntentStatePending)
	changedData, _ := json.Marshal(map[string]any{"source_id": sourceID, "pending_count": len(list)})
	s.publish(protocol.SSEEvent{Type: "delete_intents.changed", SourceID: sourceID, Data: changedData})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "processed": len(acks)})
}

func (s *Server) handleMobileCancelDeleteIntent(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("source_id")
	src, err := s.Store.GetSource(r.Context(), sourceID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if src.Kind != protocol.SourceKindMobile {
		writeError(w, http.StatusBadRequest, "source is not a mobile source", "invalid_argument")
		return
	}
	intentID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("intent_id")), 10, 64)
	if err != nil || intentID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid intent_id", "invalid_argument")
		return
	}
	rs, err := s.Store.GetActiveRule(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	assetID, assetKey, err := s.Store.CancelDeleteIntentAndResetDecision(r.Context(), sourceID, intentID, rs.Signature)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	list, _ := s.Store.ListDeleteIntents(r.Context(), sourceID, protocol.IntentStatePending)
	pendingCount := len(list)
	changedData, _ := json.Marshal(map[string]any{"source_id": sourceID, "pending_count": pendingCount})
	s.publish(protocol.SSEEvent{Type: "delete_intents.changed", SourceID: sourceID, Data: changedData})
	dec := &protocol.Decision{
		AssetID: assetID, SourceID: sourceID,
		RuleSetID: rs.ID, RuleSignature: rs.Signature,
		Status: protocol.StatusPending, MatchScore: nil, ReasonTag: "",
		Scores: map[string]float64{}, ManualOverride: false,
	}
	s.publish(protocol.SSEEvent{Type: "decision.updated", SourceID: sourceID, AssetID: assetID, Decision: dec})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "intent_id": intentID, "asset_id": assetID, "asset_key": assetKey,
		"status": protocol.StatusPending, "pending_count": pendingCount,
	})
}
