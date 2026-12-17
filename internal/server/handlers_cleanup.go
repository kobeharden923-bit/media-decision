package server

import (
	"encoding/json"
	"errors"
	"media-decision/internal/media"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func (s *Server) protectedAsset(r *http.Request, assetID int64) (bool, error) {
	var n int
	err := s.Store.ReadDB().QueryRowContext(r.Context(), `SELECT COUNT(*) FROM decisions WHERE asset_id=? AND manual_override=1 AND status='kept'`, assetID).Scan(&n)
	return n > 0, err
}

type trashRequestBody struct {
	AssetID   int64                       `json:"asset_id"`
	AssetIDs  []int64                     `json:"asset_ids"`
	Path      string                      `json:"path"`
	Paths     []string                    `json:"paths"`
	Files     []protocol.TrashRequestItem `json:"files"`
	Items     []protocol.TrashRequestItem `json:"items"`
	Reason    string                      `json:"reason"`
	DryRun    bool                        `json:"dry_run"`
	BatchName string                      `json:"batch_name"`
	Batch     string                      `json:"batch"`
	BatchID   string                      `json:"batch_id"`
}

func (s *Server) handleTrash(w http.ResponseWriter, r *http.Request) {
	src, err := s.Store.GetSource(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if src.Kind != protocol.SourceKindLocal {
		writeError(w, http.StatusBadRequest, "trash is only supported for local sources", "invalid_argument")
		return
	}
	var req trashRequestBody
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	root, err := filepath.Abs(src.RootPath)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
		return
	}
	type itemRef struct {
		item    protocol.TrashRequestItem
		assetID int64
	}
	refs := []itemRef{}
	addAsset := func(assetID int64, reason string) error {
		asset, err := s.Store.GetAsset(r.Context(), assetID)
		if err != nil {
			return err
		}
		if asset.SourceID != src.ID {
			return errors.New("asset does not belong to source")
		}
		prot, err := s.protectedAsset(r, asset.ID)
		if err != nil {
			return err
		}
		if prot {
			return errProtected
		}
		refs = append(refs, itemRef{item: protocol.TrashRequestItem{Path: asset.AbsPath, Reason: reason}, assetID: asset.ID})
		return nil
	}
	addPath := func(path, reason string) error {
		abs, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		var assetID int64
		_ = s.Store.ReadDB().QueryRowContext(r.Context(), `SELECT id FROM assets WHERE source_id=? AND abs_path=? LIMIT 1`, src.ID, abs).Scan(&assetID)
		if assetID > 0 {
			prot, err := s.protectedAsset(r, assetID)
			if err != nil {
				return err
			}
			if prot {
				return errProtected
			}
		}
		refs = append(refs, itemRef{item: protocol.TrashRequestItem{Path: abs, Reason: reason}, assetID: assetID})
		return nil
	}
	if req.AssetID > 0 {
		if err := addAsset(req.AssetID, req.Reason); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeStoreError(w, err)
			} else if err == errProtected {
				writeError(w, http.StatusForbidden, "protected asset (manual override kept) cannot be trashed", "permission_error")
			} else {
				writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
			}
			return
		}
	}
	for _, id := range req.AssetIDs {
		if err := addAsset(id, req.Reason); err != nil {
			if err == errProtected {
				writeError(w, http.StatusForbidden, "protected asset (manual override kept) cannot be trashed", "permission_error")
			} else if errors.Is(err, store.ErrNotFound) {
				writeStoreError(w, err)
			} else {
				writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
			}
			return
		}
	}
	if req.Path != "" {
		if err := addPath(req.Path, req.Reason); err != nil {
			if err == errProtected {
				writeError(w, http.StatusForbidden, "protected asset (manual override kept) cannot be trashed", "permission_error")
			} else {
				writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
			}
			return
		}
	}
	for _, p := range req.Paths {
		if err := addPath(p, req.Reason); err != nil {
			if err == errProtected {
				writeError(w, http.StatusForbidden, "protected asset (manual override kept) cannot be trashed", "permission_error")
			} else {
				writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
			}
			return
		}
	}
	for _, group := range [][]protocol.TrashRequestItem{req.Files, req.Items} {
		for _, it := range group {
			reason := it.Reason
			if reason == "" {
				reason = req.Reason
			}
			if err := addPath(it.Path, reason); err != nil {
				if err == errProtected {
					writeError(w, http.StatusForbidden, "protected asset (manual override kept) cannot be trashed", "permission_error")
				} else {
					writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
				}
				return
			}
		}
	}
	if len(refs) == 0 {
		writeError(w, http.StatusBadRequest, "asset_id or path is required", "invalid_argument")
		return
	}
	items := make([]protocol.TrashRequestItem, len(refs))
	for i := range refs {
		items[i] = refs[i].item
	}
	batch := req.BatchName
	if batch == "" {
		batch = req.Batch
	}
	if batch == "" {
		batch = req.BatchID
	}
	res, err := s.Quarantine.Trash(root, batch, items, req.DryRun)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
		return
	}
	if !req.DryRun {
		for i, rr := range res.Results {
			if rr.OK && i < len(refs) && refs[i].assetID > 0 {
				_ = s.Store.UpdateAssetState(r.Context(), refs[i].assetID, protocol.AssetStateTrashed)
			}
		}
	}
	writeJSON(w, http.StatusOK, res)
}

var errProtected = errors.New("protected asset")

func (s *Server) handleTrashList(w http.ResponseWriter, r *http.Request) {
	src, err := s.Store.GetSource(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if src.Kind != protocol.SourceKindLocal {
		writeError(w, http.StatusBadRequest, "trash is only supported for local sources", "invalid_argument")
		return
	}
	root, _ := filepath.Abs(src.RootPath)
	entries, err := s.Quarantine.List(root)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var total int64
	for _, e := range entries {
		total += e.Size
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"source_id": src.ID, "root": root, "entries": entries, "total_size": total,
	})
}

type restorePurgeRequest struct {
	BatchID   string               `json:"batch_id"`
	Batch     string               `json:"batch"`
	BatchName string               `json:"batch_name"`
	TrashPath string               `json:"trash_path"`
	Entry     *protocol.TrashEntry `json:"entry"`
	AssetID   int64                `json:"asset_id"`
}

func (s *Server) parseQuarantineRequest(r *http.Request, root string) (string, string, protocol.TrashEntry, error) {
	var req restorePurgeRequest
	if err := decodeJSON(r, &req); err != nil {
		return "", "", protocol.TrashEntry{}, err
	}
	trashPath := req.TrashPath
	if trashPath == "" && req.Entry != nil {
		trashPath = req.Entry.TrashPath
	}
	if trashPath == "" {
		return "", "", protocol.TrashEntry{}, errors.New("trash_path is required")
	}
	abs, err := filepath.Abs(trashPath)
	if err != nil {
		return "", "", protocol.TrashEntry{}, err
	}
	batch := req.BatchID
	if batch == "" {
		batch = req.Batch
	}
	if batch == "" {
		batch = req.BatchName
	}
	if batch == "" {
		base := filepath.Join(root, s.Quarantine.TrashName)
		rel, err := filepath.Rel(base, abs)
		if err != nil || !pathWithin(abs, base) {
			return "", "", protocol.TrashEntry{}, errors.New("invalid trash path")
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) < 2 {
			return "", "", protocol.TrashEntry{}, errors.New("cannot determine batch_id")
		}
		batch = parts[0]
	}
	return batch, abs, protocol.TrashEntry{TrashPath: abs}, nil
}

func readManifestEntry(root, batch, trashPath string) (protocol.TrashEntry, error) {
	dir := filepath.Join(root, ".decision_studio_trash")
	// Prefer the configured trash name via path relationship.
	if rel, err := filepath.Rel(root, trashPath); err == nil {
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) >= 3 {
			dir = filepath.Join(root, parts[0], batch)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return protocol.TrashEntry{}, err
	}
	var man protocol.TrashManifest
	if err := json.Unmarshal(b, &man); err != nil {
		return protocol.TrashEntry{}, err
	}
	abs, _ := filepath.Abs(trashPath)
	for _, e := range man.Entries {
		tp, _ := filepath.Abs(e.TrashPath)
		if tp == abs {
			return e, nil
		}
	}
	return protocol.TrashEntry{}, os.ErrNotExist
}

func (s *Server) markAssetByOriginal(r *http.Request, sourceID string, assetID int64, root, original, newState string, fromStates ...string) {
	if original == "" && assetID == 0 {
		return
	}
	rel := ""
	if original != "" {
		if relPath, err := filepath.Rel(root, original); err == nil {
			rel = filepath.ToSlash(relPath)
		}
	}
	now := protocol.NowISO()
	if assetID > 0 {
		_, _ = s.Store.WriteDB().ExecContext(r.Context(), `UPDATE assets SET state=?,updated_at=? WHERE id=? AND source_id=?`, newState, now, assetID, sourceID)
	}
	if original != "" {
		_, _ = s.Store.WriteDB().ExecContext(r.Context(), `UPDATE assets SET state=?,updated_at=? WHERE source_id=? AND abs_path=?`, newState, now, sourceID, original)
		if rel != "" {
			_, _ = s.Store.WriteDB().ExecContext(r.Context(), `UPDATE assets SET state=?,updated_at=? WHERE source_id=? AND rel_path=?`, newState, now, sourceID, rel)
		}
	}
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	src, err := s.Store.GetSource(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if src.Kind != protocol.SourceKindLocal {
		writeError(w, http.StatusBadRequest, "trash is only supported for local sources", "invalid_argument")
		return
	}
	root, _ := filepath.Abs(src.RootPath)
	batch, trashPath, entry, err := s.parseQuarantineRequest(r, root)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
		return
	}
	manEntry, merr := readManifestEntry(root, batch, trashPath)
	restoredTo, renamed, err := s.Quarantine.Restore(root, batch, entry)
	if err != nil {
		if os.IsNotExist(err) {
			writeError(w, http.StatusNotFound, err.Error(), "not_found")
		} else {
			writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
		}
		return
	}
	if merr == nil {
		s.markAssetByOriginal(r, src.ID, 0, root, manEntry.OriginalPath, protocol.AssetStateActive)
	} else {
		s.markAssetByOriginal(r, src.ID, 0, root, restoredTo, protocol.AssetStateActive)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "restored_to": restoredTo, "renamed": renamed, "batch_id": batch,
	})
}

func (s *Server) handlePurge(w http.ResponseWriter, r *http.Request) {
	src, err := s.Store.GetSource(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if src.Kind != protocol.SourceKindLocal {
		writeError(w, http.StatusBadRequest, "trash is only supported for local sources", "invalid_argument")
		return
	}
	root, _ := filepath.Abs(src.RootPath)
	batch, trashPath, entry, err := s.parseQuarantineRequest(r, root)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
		return
	}
	manEntry, merr := readManifestEntry(root, batch, trashPath)
	freed, err := s.Quarantine.Purge(root, batch, entry)
	if err != nil {
		if os.IsNotExist(err) {
			writeError(w, http.StatusNotFound, err.Error(), "not_found")
		} else {
			writeError(w, http.StatusBadRequest, err.Error(), "invalid_argument")
		}
		return
	}
	if merr == nil {
		original := manEntry.OriginalPath
		rel := ""
		if relPath, e := filepath.Rel(root, original); e == nil {
			rel = filepath.ToSlash(relPath)
		}
		now := protocol.NowISO()
		_, _ = s.Store.WriteDB().ExecContext(r.Context(), `UPDATE assets SET state=?,updated_at=? WHERE source_id=? AND state IN ('trashed','missing') AND (abs_path=? OR rel_path=?)`, protocol.AssetStatePurged, now, src.ID, original, rel)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "freed_bytes": freed, "batch_id": batch})
}

func (s *Server) handleDuplicates(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.Store.GetSource(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	groups, err := media.FindDuplicates(r.Context(), s.Store, id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if groups == nil {
		groups = []protocol.DuplicateGroup{}
	}
	var dupFiles int
	var reclaimable int64
	for _, g := range groups {
		dupFiles += len(g.Files)
		if len(g.Files) > 1 {
			reclaimable += int64(len(g.Files)-1) * g.Size
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"source_id": id, "groups": groups, "total_groups": len(groups),
		"duplicate_files": dupFiles, "reclaimable_bytes": reclaimable,
	})
}
