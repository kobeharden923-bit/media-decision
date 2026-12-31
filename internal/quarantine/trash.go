package quarantine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"media-decision/internal/protocol"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var batchRE = regexp.MustCompile(`^[0-9A-Za-z_-]{1,80}$`)

func within(p, root string) bool {
	r, e := filepath.Rel(root, p)
	return e == nil && r != ".." && !strings.HasPrefix(r, ".."+string(os.PathSeparator))
}
func unique(p string) string {
	if _, e := os.Lstat(p); e != nil {
		return p
	}
	ext := filepath.Ext(p)
	stem := strings.TrimSuffix(filepath.Base(p), ext)
	for i := 1; ; i++ {
		x := filepath.Join(filepath.Dir(p), fmt.Sprintf("%s (%d)%s", stem, i, ext))
		if _, e := os.Lstat(x); e != nil {
			return x
		}
	}
}
func manifest(dir string) (protocol.TrashManifest, error) {
	b, e := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if e != nil {
		return protocol.TrashManifest{}, e
	}
	var m protocol.TrashManifest
	e = json.Unmarshal(b, &m)
	if m.Entries == nil {
		m.Entries = []protocol.TrashEntry{}
	}
	return m, e
}
func save(dir string, m protocol.TrashManifest) error {
	b, e := json.MarshalIndent(m, "", " ")
	if e != nil {
		return e
	}
	if e = os.MkdirAll(dir, 0755); e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, ".manifest-*.tmp")
	if e != nil {
		return e
	}
	tmp := f.Name()
	if _, e = f.Write(b); e == nil {
		e = f.Sync()
	}
	if ce := f.Close(); e == nil {
		e = ce
	}
	if e != nil {
		_ = os.Remove(tmp)
		return e
	}
	if e = os.Rename(tmp, filepath.Join(dir, "manifest.json")); e != nil {
		_ = os.Remove(tmp)
		return e
	}
	return nil
}

type Manager struct{ TrashName string }

func New() Manager { return Manager{TrashName: ".decision_studio_trash"} }
func (m Manager) Trash(root, batch string, items []protocol.TrashRequestItem, dry bool) (protocol.TrashBatchResult, error) {
	root, e := filepath.Abs(root)
	if e != nil {
		return protocol.TrashBatchResult{}, e
	}
	if batch == "" {
		batch = time.Now().Format("20060102-150405") + "-" + protocol.NewHexID()[:4]
	}
	if !batchRE.MatchString(batch) {
		return protocol.TrashBatchResult{}, errors.New("invalid batch_id")
	}
	dir := filepath.Join(root, m.TrashName, batch)
	man := protocol.TrashManifest{BatchID: batch, Root: root, CreatedAt: protocol.NowISO(), Entries: []protocol.TrashEntry{}}
	if !dry {
		if x, e := manifest(dir); e == nil {
			man = x
			if man.Entries == nil {
				man.Entries = []protocol.TrashEntry{}
			}
		}
	}
	out := protocol.TrashBatchResult{OK: true, BatchID: batch, BatchDir: dir, DryRun: dry}
	for _, it := range items {
		src, e := filepath.Abs(it.Path)
		r := protocol.TrashResultItem{Path: it.Path}
		if e != nil || !within(src, root) || within(src, filepath.Join(root, m.TrashName)) {
			r.Error = "path outside root"
			out.Results = append(out.Results, r)
			continue
		}
		st, e := os.Stat(src)
		if e != nil || !st.Mode().IsRegular() {
			r.Error = "file unavailable"
			out.Results = append(out.Results, r)
			continue
		}
		rel, _ := filepath.Rel(root, src)
		dst := unique(filepath.Join(dir, rel))
		r.RelPath = rel
		r.Size = st.Size()
		if dry {
			r.DryRun = true
			r.PlannedTrashPath = dst
		} else {
			if e = os.MkdirAll(filepath.Dir(dst), 0755); e == nil {
				e = os.Rename(src, dst)
				if e != nil {
					e = copyRemove(src, dst)
				}
			}
			if e == nil {
				man.Entries = append(man.Entries, protocol.TrashEntry{ID: protocol.NewHexID(), OriginalPath: src, RelPath: rel, TrashPath: dst, Size: st.Size(), Reason: it.Reason, MatchScore: it.MatchScore, Status: "active", TrashedAt: protocol.NowISO()})
				_ = save(dir, man)
				r.TrashPath = dst
				r.BatchID = batch
			} else {
				r.Error = e.Error()
			}
		}
		r.OK = r.Error == ""
		out.Results = append(out.Results, r)
	}
	return out, nil
}
func copyRemove(src, dst string) error {
	in, e := os.Open(src)
	if e != nil {
		return e
	}
	defer in.Close()
	out, e := os.Create(dst)
	if e != nil {
		return e
	}
	if _, e = io.Copy(out, in); e == nil {
		e = out.Close()
	}
	if e != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return e
	}
	return os.Remove(src)
}
func (m Manager) List(root string) ([]protocol.TrashListItem, error) {
	root, _ = filepath.Abs(root)
	base := filepath.Join(root, m.TrashName)
	ents, e := os.ReadDir(base)
	if errors.Is(e, os.ErrNotExist) {
		return []protocol.TrashListItem{}, nil
	}
	if e != nil {
		return nil, e
	}
	o := []protocol.TrashListItem{}
	for _, x := range ents {
		if !x.IsDir() {
			continue
		}
		man, e := manifest(filepath.Join(base, x.Name()))
		if e != nil {
			continue
		}
		for _, v := range man.Entries {
			if v.Status == "active" {
				_, e = os.Stat(v.TrashPath)
				o = append(o, protocol.TrashListItem{BatchID: man.BatchID, OriginalPath: v.OriginalPath, RelPath: v.RelPath, TrashPath: v.TrashPath, Size: v.Size, Reason: v.Reason, MatchScore: v.MatchScore, TrashedAt: v.TrashedAt, Exists: e == nil})
			}
		}
	}
	return o, nil
}
func cleanEmptyDirs(dir string) {
	var dirs []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d != nil && d.IsDir() && p != dir {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
}

// findActive locates the manifest entry identified by e.TrashPath inside the
// given batch directory and validates that both the manifest path and the
// original path are safe.
func (m Manager) findActive(root, batch, trashPath string) (dir string, man protocol.TrashManifest, idx int, err error) {
	root, _ = filepath.Abs(root)
	if !batchRE.MatchString(batch) {
		return "", protocol.TrashManifest{}, -1, errors.New("invalid batch")
	}
	dir = filepath.Join(root, m.TrashName, batch)
	tp, e := filepath.Abs(trashPath)
	if e != nil || !within(tp, dir) {
		return "", protocol.TrashManifest{}, -1, errors.New("invalid trash path")
	}
	if man, err = manifest(dir); err != nil {
		return "", man, -1, err
	}
	for i := range man.Entries {
		if man.Entries[i].TrashPath != tp {
			continue
		}
		if man.Entries[i].Status != "active" {
			return "", man, -1, errors.New("entry is not active")
		}
		orig, e := filepath.Abs(man.Entries[i].OriginalPath)
		if e != nil || !within(orig, root) || within(orig, filepath.Join(root, m.TrashName)) {
			return "", man, -1, errors.New("original path outside root")
		}
		man.Entries[i].OriginalPath = orig
		man.Entries[i].TrashPath = tp
		return dir, man, i, nil
	}
	return dir, man, -1, os.ErrNotExist
}

// Restore moves one quarantined file back to its recorded original path. The
// target path always comes from the manifest, never from caller input.
func (m Manager) Restore(root, batch string, e protocol.TrashEntry) (string, bool, error) {
	dir, man, i, err := m.findActive(root, batch, e.TrashPath)
	if err != nil {
		return "", false, err
	}
	entry := &man.Entries[i]
	if _, e := os.Stat(entry.TrashPath); e != nil {
		return "", false, e
	}
	dest := unique(entry.OriginalPath)
	if err = os.MkdirAll(filepath.Dir(dest), 0755); err == nil {
		err = os.Rename(entry.TrashPath, dest)
		if err != nil {
			err = copyRemove(entry.TrashPath, dest)
		}
	}
	if err != nil {
		return "", false, err
	}
	entry.Status = "restored"
	entry.RestoredTo = dest
	entry.RestoredAt = protocol.NowISO()
	if err = save(dir, man); err != nil {
		return "", false, err
	}
	cleanEmptyDirs(dir)
	return dest, dest != entry.OriginalPath, nil
}

// Purge permanently deletes one quarantined file and reports freed bytes.
func (m Manager) Purge(root, batch string, e protocol.TrashEntry) (int64, error) {
	dir, man, i, err := m.findActive(root, batch, e.TrashPath)
	if err != nil {
		return 0, err
	}
	entry := &man.Entries[i]
	var freed int64
	if st, e := os.Stat(entry.TrashPath); e == nil {
		freed = st.Size()
		if err = os.Remove(entry.TrashPath); err != nil {
			return 0, err
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return 0, e
	}
	entry.Status = "purged"
	entry.PurgedAt = protocol.NowISO()
	if err = save(dir, man); err != nil {
		return 0, err
	}
	cleanEmptyDirs(dir)
	return freed, nil
}

// Resolve is a compatibility wrapper around Restore/Purge returning the
// restored target path (or the original path on purge).
func (m Manager) Resolve(root, batch string, e protocol.TrashEntry, purge bool) (string, error) {
	if purge {
		if _, err := m.Purge(root, batch, e); err != nil {
			return "", err
		}
		dir, man, i, err := m.findActiveIncludingResolved(root, batch, e.TrashPath)
		if err == nil && i >= 0 {
			_ = dir
			return man.Entries[i].OriginalPath, nil
		}
		return e.OriginalPath, nil
	}
	dest, _, err := m.Restore(root, batch, e)
	return dest, err
}

func (m Manager) findActiveIncludingResolved(root, batch, trashPath string) (string, protocol.TrashManifest, int, error) {
	root, _ = filepath.Abs(root)
	dir := filepath.Join(root, m.TrashName, batch)
	man, err := manifest(dir)
	if err != nil {
		return dir, man, -1, err
	}
	tp, _ := filepath.Abs(trashPath)
	for i := range man.Entries {
		if man.Entries[i].TrashPath == tp {
			return dir, man, i, nil
		}
	}
	return dir, man, -1, os.ErrNotExist
}
