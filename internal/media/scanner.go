// Package media provides fast media discovery, previews and deduplication.
package media

import (
	"cmp"
	"context"
	"io/fs"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var ImageExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".bmp": true, ".heic": true, ".heif": true, ".tif": true, ".tiff": true}
var VideoExts = map[string]bool{".mp4": true, ".mov": true, ".m4v": true, ".webm": true, ".mkv": true, ".avi": true, ".3gp": true, ".mts": true, ".m2ts": true}

func MediaType(name string) string {
	e := strings.ToLower(filepath.Ext(name))
	if VideoExts[e] {
		return protocol.MediaTypeVideo
	}
	if ImageExts[e] {
		return protocol.MediaTypeImage
	}
	return ""
}
func excluded(rel string, ex []string) bool {
	rel = filepath.ToSlash(rel)
	for _, x := range ex {
		x = strings.Trim(filepath.ToSlash(x), "/")
		if x == "" {
			continue
		}
		if rel == x || strings.HasPrefix(rel, x+"/") || filepath.Base(rel) == x {
			return true
		}
	}
	return false
}

// Scan walks root without following links and never invokes ffprobe.
func Scan(ctx context.Context, root string, exclude []string) ([]protocol.AssetInput, error) {
	root, err := store.NormalizeLocalRoot(root)
	if err != nil {
		return nil, err
	}
	out := []protocol.AssetInput{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		rel, _ := filepath.Rel(root, path)
		if rel != "." && strings.HasPrefix(filepath.Base(path), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if rel != "." && excluded(rel, exclude) {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		typ := MediaType(path)
		if typ == "" {
			return nil
		}
		st, e := d.Info()
		if e != nil || !st.Mode().IsRegular() {
			return nil
		}
		rel = filepath.ToSlash(rel)
		out = append(out, protocol.AssetInput{AssetKey: rel, AbsPath: path, RelPath: rel, Filename: st.Name(), Folder: protocol.FolderOf(rel), MediaType: typ, Size: st.Size(), Mtime: float64(st.ModTime().UnixNano()) / 1e9, TakenAt: st.ModTime().Unix(), Fingerprint: protocol.Fingerprint(st.Size(), float64(st.ModTime().UnixNano())/1e9)})
		return nil
	})
	slices.SortFunc(out, func(a, b protocol.AssetInput) int {
		return cmp.Compare(strings.ToLower(a.RelPath), strings.ToLower(b.RelPath))
	})
	return out, err
}

// ScanAndUpsert performs an incremental scan and marks disappeared assets missing.
func ScanAndUpsert(ctx context.Context, st *store.Store, sourceID, root string, exclude []string, generation int64) (int, error) {
	files, e := Scan(ctx, root, exclude)
	if e != nil {
		return 0, e
	}
	for i := range files {
		files[i].SeenGeneration = generation
		if _, e = st.UpsertAsset(ctx, sourceID, files[i]); e != nil {
			return i, e
		}
	}
	_, e = st.MarkMissing(ctx, sourceID, generation)
	if e != nil {
		return len(files), e
	}
	_ = st.TouchSourceScan(ctx, sourceID)
	return len(files), nil
}
