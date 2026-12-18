package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"media-decision/internal/media"
	"media-decision/internal/protocol"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func (s *Server) handleAssetThumb(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
		return
	}
	asset, err := s.Store.GetAsset(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	cfg, err := s.Store.GetSettings(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	width := cfg.MaxWidth
	if v := r.URL.Query().Get("max_width"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			width = n
		}
	}
	if width <= 0 {
		width = 512
	}
	if s.Previewer == nil {
		writeError(w, http.StatusInternalServerError, "previewer unavailable", "internal_error")
		return
	}
	key := asset.PreviewKey
	if asset.SourceID != "" {
		if src, e := s.Store.GetSource(r.Context(), asset.SourceID); e == nil && src.Kind == protocol.SourceKindMobile {
			if key == "" {
				writeError(w, http.StatusNotFound, "preview not available", "not_found")
				return
			}
		} else if src != nil && key == "" {
			k, frames, dur, e := s.Previewer.Frames(r.Context(), asset.AbsPath, width, 1)
			if e != nil {
				writeError(w, http.StatusNotFound, e.Error(), "preview_failed")
				return
			}
			key = k
			_ = s.Store.UpdatePreview(r.Context(), asset.ID, key, len(frames))
			if dur > 0 {
				_ = s.Store.UpdateAssetDuration(r.Context(), asset.ID, dur)
			}
		} else if src != nil && key != "" {
			if _, e := s.Previewer.ThumbFile(key); e != nil {
				k, frames, dur, fe := s.Previewer.Frames(r.Context(), asset.AbsPath, width, 1)
				if fe != nil {
					writeError(w, http.StatusNotFound, fe.Error(), "preview_failed")
					return
				}
				key = k
				_ = s.Store.UpdatePreview(r.Context(), asset.ID, key, len(frames))
				if dur > 0 {
					_ = s.Store.UpdateAssetDuration(r.Context(), asset.ID, dur)
				}
			}
		}
	}
	thumb, err := s.Previewer.ThumbFile(key)
	if err != nil {
		writeError(w, http.StatusNotFound, "preview not available", "not_found")
		return
	}
	data, err := os.ReadFile(thumb)
	if err != nil {
		writeError(w, http.StatusNotFound, "preview not available", "not_found")
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (s *Server) handleAssetFrames(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
		return
	}
	asset, err := s.Store.GetAsset(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if s.Previewer == nil {
		writeError(w, http.StatusInternalServerError, "previewer unavailable", "internal_error")
		return
	}
	cfg, err := s.Store.GetSettings(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	width, count := cfg.MaxWidth, cfg.FrameCount
	if width <= 0 {
		width = 512
	}
	if count <= 0 {
		count = 4
	}
	if v := r.URL.Query().Get("max_width"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			width = n
		}
	}
	if v := r.URL.Query().Get("count"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			count = n
		}
	}
	src, err := s.Store.GetSource(r.Context(), asset.SourceID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var frames []string
	duration := asset.Duration
	if src.Kind == protocol.SourceKindLocal {
		key, fs, dur, e := s.Previewer.Frames(r.Context(), asset.AbsPath, width, count)
		if e != nil {
			writeError(w, http.StatusNotFound, e.Error(), "preview_failed")
			return
		}
		frames = fs
		duration = dur
		_ = s.Store.UpdatePreview(r.Context(), asset.ID, key, len(frames))
		if dur > 0 {
			_ = s.Store.UpdateAssetDuration(r.Context(), asset.ID, dur)
		}
	} else {
		if strings.TrimSpace(asset.PreviewKey) == "" {
			writeError(w, http.StatusNotFound, "preview frames unavailable", "not_found")
			return
		}
		fs, e := s.Previewer.ReadFrames(asset.PreviewKey)
		if e != nil || len(fs) == 0 {
			writeError(w, http.StatusNotFound, "preview frames unavailable", "not_found")
			return
		}
		frames = fs
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"asset_id": asset.ID, "media_type": asset.MediaType, "duration": duration, "frames": frames,
	})
}

func (s *Server) handleAssetMedia(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
		return
	}
	asset, err := s.Store.GetAsset(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	src, err := s.Store.GetSource(r.Context(), asset.SourceID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if src.Kind == protocol.SourceKindMobile {
		cache := s.mediaCache()
		if cache == nil {
			writeError(w, http.StatusNotFound, "media_not_cached", "media_not_cached")
			return
		}
		key := media.MediaCacheKey(asset.SourceID, asset.AssetKey, asset.Fingerprint)
		path, mimeType, ok := cache.Get(key)
		if !ok {
			writeError(w, http.StatusNotFound, "media_not_cached", "media_not_cached")
			return
		}
		f, err := os.Open(path)
		if err != nil {
			writeError(w, http.StatusNotFound, "media_not_cached", "media_not_cached")
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			writeError(w, http.StatusNotFound, "media_not_cached", "media_not_cached")
			return
		}
		if mimeType == "" {
			mimeType = mime.TypeByExtension(filepath.Ext(path))
		}
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		w.Header().Set("Content-Type", mimeType)
		http.ServeContent(w, r, asset.Filename, st.ModTime(), f)
		return
	}
	if src.Kind != protocol.SourceKindLocal {
		writeError(w, http.StatusBadRequest, "media endpoint only serves local or mobile sources", "invalid_argument")
		return
	}
	root, err := filepath.Abs(src.RootPath)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
		return
	}
	abs, err := filepath.Abs(asset.AbsPath)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
		return
	}
	if !pathWithin(abs, root) || pathWithin(abs, filepath.Join(root, s.Quarantine.TrashName)) {
		writeError(w, http.StatusForbidden, "path outside source root", "permission_error")
		return
	}
	st, err := os.Stat(abs)
	if err != nil || !st.Mode().IsRegular() {
		if errors.Is(err, os.ErrNotExist) || err == nil {
			writeError(w, http.StatusNotFound, "file not found", "not_found")
		} else {
			writeError(w, http.StatusNotFound, "file unavailable", "not_found")
		}
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		writeError(w, http.StatusNotFound, "file unavailable", "not_found")
		return
	}
	defer f.Close()
	ctype := mime.TypeByExtension(strings.ToLower(filepath.Ext(abs)))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	http.ServeContent(w, r, asset.Filename, st.ModTime(), f)
}

func (s *Server) handleRequestMedia(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r.PathValue("id"))
	if !ok {
		return
	}
	asset, err := s.Store.GetAsset(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	src, err := s.Store.GetSource(r.Context(), asset.SourceID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	mediaURL := fmt.Sprintf("/api/v1/assets/%d/media", asset.ID)
	if src.Kind == protocol.SourceKindLocal {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ready", "cached": true, "media_url": mediaURL})
		return
	}
	if src.Kind == protocol.SourceKindMobile {
		key := media.MediaCacheKey(asset.SourceID, asset.AssetKey, asset.Fingerprint)
		if cache := s.mediaCache(); cache != nil {
			if _, _, ok := cache.Get(key); ok {
				writeJSON(w, http.StatusOK, map[string]any{"status": "ready", "cached": true, "media_url": mediaURL})
				return
			}
		}
		requestID := protocol.NewHexID()
		data, _ := json.Marshal(map[string]any{
			"source_id":  asset.SourceID,
			"request_id": requestID,
			"asset_id":   asset.ID,
			"asset_key":  asset.AssetKey,
			"media_type": asset.MediaType,
			"filename":   asset.Filename,
		})
		s.publish(protocol.SSEEvent{Type: "media.requested", SourceID: asset.SourceID, AssetID: asset.ID, Data: data})
		writeJSON(w, http.StatusAccepted, map[string]any{"status": "requested", "request_id": requestID})
		return
	}
	writeError(w, http.StatusBadRequest, "unsupported source kind for media request", "invalid_argument")
}
