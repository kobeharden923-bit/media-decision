package media

import (
	"context"
	"crypto/sha1"
	"fmt"
	"io"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"os"
	"sort"
)

func hashPart(path string, full bool) (string, error) {
	f, e := os.Open(path)
	if e != nil {
		return "", e
	}
	defer f.Close()
	h := sha1.New()
	if full {
		return hashReader(h, f)
	}
	st, e := f.Stat()
	if e != nil {
		return "", e
	}
	n := int64(64 * 1024)
	if st.Size() < n {
		n = st.Size()
	}
	b := make([]byte, n)
	_, e = io.ReadFull(f, b)
	if e != nil && e != io.EOF && e != io.ErrUnexpectedEOF {
		return "", e
	}
	h.Write(b)
	if st.Size() > n {
		if _, e = f.Seek(-n, io.SeekEnd); e != nil {
			return "", e
		}
		b = make([]byte, n)
		_, e = io.ReadFull(f, b)
		if e != nil && e != io.EOF && e != io.ErrUnexpectedEOF {
			return "", e
		}
		h.Write(b)
	}
	return fmtHash(h), nil
}
func hashReader(h io.Writer, r io.Reader) (string, error) {
	_, e := io.Copy(h, r)
	if e != nil {
		return "", e
	}
	return fmtHash(h), nil
}
func fmtHash(h io.Writer) string {
	if x, ok := h.(interface{ Sum([]byte) []byte }); ok {
		return fmt.Sprintf("%x", x.Sum(nil))
	}
	return ""
}

type hashRow struct {
	file     protocol.DuplicateFile
	quick    string
	fullHash string
}

// FindDuplicates uses a size, quick hash, then full SHA-1 pipeline. Only files
// sharing a size with at least one other active asset are inspected; cached
// hashes stored on the asset rows are reused when present.
func FindDuplicates(ctx context.Context, st *store.Store, source string) ([]protocol.DuplicateGroup, error) {
	rows, e := st.ReadDB().QueryContext(ctx, `SELECT id,abs_path,rel_path,filename,size,media_type,folder,mtime,taken_at,COALESCE(quick_hash,''),COALESCE(sha1_hash,'') FROM assets WHERE source_id=? AND state='active' AND size IN (SELECT size FROM assets WHERE source_id=? AND state='active' AND size>0 GROUP BY size HAVING COUNT(*) >= 2) ORDER BY size,id`, source, source)
	if e != nil {
		return nil, e
	}
	bySize := map[int64][]*hashRow{}
	for rows.Next() {
		var f protocol.DuplicateFile
		var path, typ, folder, qh, sh string
		var m float64
		var t int64
		if e = rows.Scan(&f.AssetID, &path, &f.RelPath, &f.Filename, &f.Size, &typ, &folder, &m, &t, &qh, &sh); e != nil {
			rows.Close()
			return nil, e
		}
		f.Path = path
		f.Name = f.Filename
		f.Type = typ
		f.Folder = folder
		f.Mtime = m
		f.TakenAt = t
		bySize[f.Size] = append(bySize[f.Size], &hashRow{file: f, quick: qh, fullHash: sh})
	}
	rowErr := rows.Err()
	rows.Close()
	if rowErr != nil {
		return nil, rowErr
	}

	sizes := make([]int64, 0, len(bySize))
	for size := range bySize {
		sizes = append(sizes, size)
	}
	sort.Slice(sizes, func(i, j int) bool { return sizes[i] < sizes[j] })

	out := []protocol.DuplicateGroup{}
	for _, size := range sizes {
		files := bySize[size]
		if len(files) < 2 {
			continue
		}
		qhGroups := map[string][]*hashRow{}
		for _, r := range files {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
			}
			if r.quick == "" {
				h, err := hashPart(r.file.Path, false)
				if err != nil {
					continue
				}
				r.quick = h
				_ = st.UpdateHashes(ctx, r.file.AssetID, h, "")
			}
			qhGroups[r.quick] = append(qhGroups[r.quick], r)
		}
		quickKeys := make([]string, 0, len(qhGroups))
		for q := range qhGroups {
			quickKeys = append(quickKeys, q)
		}
		sort.Strings(quickKeys)
		for _, q := range quickKeys {
			qs := qhGroups[q]
			if len(qs) < 2 {
				continue
			}
			fullGroups := map[string][]protocol.DuplicateFile{}
			for _, r := range qs {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				default:
				}
				if r.fullHash == "" {
					h, err := hashPart(r.file.Path, true)
					if err != nil {
						continue
					}
					r.fullHash = h
					_ = st.UpdateHashes(ctx, r.file.AssetID, "", h)
				}
				fullGroups[r.fullHash] = append(fullGroups[r.fullHash], r.file)
			}
			hashes := make([]string, 0, len(fullGroups))
			for h := range fullGroups {
				hashes = append(hashes, h)
			}
			sort.Strings(hashes)
			for _, h := range hashes {
				dupes := fullGroups[h]
				if len(dupes) > 1 {
					out = append(out, protocol.DuplicateGroup{Size: size, Hash: h, Files: dupes})
				}
			}
		}
	}
	return out, nil
}
