package server

import (
	"encoding/json"
	"errors"
	"media-decision/internal/media"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"net/http"
	"time"
)

type createSourceRequest struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Kind        string          `json:"kind"`
	RootPath    string          `json:"root_path"`
	ExcludeDirs json.RawMessage `json:"exclude_dirs"`
	DeviceInfo  map[string]any  `json:"device_info"`
}

func (s *Server) handleListSources(w http.ResponseWriter, r *http.Request) {
	list, err := s.Store.ListSources(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if list == nil {
		list = []protocol.Source{}
	}
	for i := range list {
		if list[i].Kind == protocol.SourceKindMobile {
			list[i].Online = s.IsMobileOnline(list[i].ID)
		}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleCreateSource(w http.ResponseWriter, r *http.Request) {
	var req createSourceRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	if req.Kind == "" {
		req.Kind = protocol.SourceKindLocal
	}
	var excl []string
	if len(req.ExcludeDirs) > 0 {
		var err error
		excl, err = store.ParseExcludeDirs(req.ExcludeDirs)
		if err != nil {
			writeStoreError(w, err)
			return
		}
	} else {
		excl = []string{}
	}
	root := req.RootPath
	if req.Kind == protocol.SourceKindLocal {
		norm, err := store.NormalizeLocalRoot(root)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		root = norm
	}
	src := &protocol.Source{ID: req.ID, Name: req.Name, Kind: req.Kind, RootPath: root, ExcludeDirs: excl, DeviceInfo: req.DeviceInfo}
	if err := s.Store.CreateSource(r.Context(), src); err != nil {
		writeStoreError(w, err)
		return
	}
	data, _ := json.Marshal(map[string]any{
		"source_id": src.ID, "action": "created", "kind": src.Kind, "name": src.Name,
	})
	s.publish(protocol.SSEEvent{Type: "sources.changed", SourceID: src.ID, Data: data})
	writeJSON(w, http.StatusCreated, src)
}

func (s *Server) handleGetSource(w http.ResponseWriter, r *http.Request) {
	src, err := s.Store.GetSource(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if src.Kind == protocol.SourceKindMobile {
		src.Online = s.IsMobileOnline(src.ID)
	}
	writeJSON(w, http.StatusOK, src)
}

func (s *Server) handleDeleteSource(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.Runner != nil {
		s.Runner.CancelBySource(id)
	}
	s.cancelMobileSync(id)
	s.failPendingStreams(id)
	previewKeys, err := s.Store.DeleteSourceReturningPreviewKeys(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	removedPreviews := 0
	if s.Previewer != nil && len(previewKeys) > 0 {
		removedPreviews = s.Previewer.RemoveKeys(previewKeys)
	}
	data, _ := json.Marshal(map[string]any{
		"source_id": id, "action": "deleted", "removed_previews": removedPreviews,
	})
	s.publish(protocol.SSEEvent{Type: "sources.changed", SourceID: id, Data: data})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "source_id": id, "removed_previews": removedPreviews,
		"removed_preview_keys": len(previewKeys),
	})
}

func (s *Server) handleScanSource(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	src, err := s.Store.GetSource(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if src.Kind != protocol.SourceKindLocal {
		writeError(w, http.StatusBadRequest, "only local sources can be scanned on the hub", "invalid_argument")
		return
	}
	gen := time.Now().UnixNano()
	n, err := media.ScanAndUpsert(r.Context(), s.Store, id, src.RootPath, src.ExcludeDirs, gen)
	if err != nil {
		if errors.Is(err, store.ErrInvalidArgument) || errors.Is(err, store.ErrNotFound) {
			writeStoreError(w, err)
		} else {
			writeError(w, http.StatusInternalServerError, err.Error(), "scan_failed")
		}
		return
	}
	data, _ := json.Marshal(map[string]any{"scanned": n, "generation": gen})
	s.publish(protocol.SSEEvent{Type: "source.scanned", SourceID: id, Data: data})
	s.enqueueVisionSource(id)
	s.enqueueEmbedSource(id)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "source_id": id, "scanned": n, "total": n, "generation": gen,
	})
}

func (s *Server) handleSourceFolders(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.Store.GetSource(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	folders, err := s.Store.ListFolders(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if folders == nil {
		folders = []string{}
	}
	writeJSON(w, http.StatusOK, folders)
}
