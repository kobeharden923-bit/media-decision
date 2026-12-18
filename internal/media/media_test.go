package media

import (
	"bytes"
	"context"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestScanRules(t *testing.T) {
	r := t.TempDir()
	os.Mkdir(filepath.Join(r, "skip"), 0755)
	os.WriteFile(filepath.Join(r, "a.jpg"), []byte("x"), 0644)
	os.WriteFile(filepath.Join(r, ".hidden.jpg"), []byte("x"), 0644)
	os.WriteFile(filepath.Join(r, "skip", "b.jpg"), []byte("x"), 0644)
	xs, e := Scan(context.Background(), r, []string{"skip"})
	if e != nil || len(xs) != 1 || xs[0].Filename != "a.jpg" {
		t.Fatal(e, xs)
	}
}
func TestUploadedFrames(t *testing.T) {
	p := NewPreviewer(t.TempDir(), 1)
	if e := p.SaveUploadedFrames("k", [][]byte{[]byte("jpeg")}); e != nil {
		t.Fatal(e)
	}
	x, e := p.ReadFrames("k")
	if e != nil || len(x) != 1 {
		t.Fatal(e, x)
	}
	th, e := p.ThumbFile("k")
	if e != nil || filepath.Base(th) != "0.jpg" {
		t.Fatal(e, th)
	}
	_ = store.ErrNotFound
}

func addAsset(t *testing.T, ctx context.Context, st *store.Store, key, path string, size int64) {
	t.Helper()
	if _, e := st.UpsertAsset(ctx, "s", protocol.AssetInput{
		AssetKey: key, AbsPath: path, RelPath: key, Filename: filepath.Base(key),
		MediaType: protocol.MediaTypeImage, Size: size, Fingerprint: "fp-" + key,
	}); e != nil {
		t.Fatal(e)
	}
}

func TestFindDuplicatesTwoStage(t *testing.T) {
	ctx := context.Background()
	st, e := store.Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	if e = st.CreateSource(ctx, &protocol.Source{ID: "s", Name: "s", Kind: protocol.SourceKindLocal}); e != nil {
		t.Fatal(e)
	}
	root := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, data, 0644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	sameSizeA := write("a.jpg", []byte("AAAA"))
	sameSizeB := write("b.jpg", []byte("BBBB"))
	dup1 := write("d1.jpg", []byte("DUPLICATE-CONTENT"))
	dup2 := write("d2.jpg", []byte("DUPLICATE-CONTENT"))
	dup3 := write("d3.jpg", []byte("DUPLICATE-CONTENT"))
	addAsset(t, ctx, st, "a.jpg", sameSizeA, 4)
	addAsset(t, ctx, st, "b.jpg", sameSizeB, 4)
	addAsset(t, ctx, st, "d1.jpg", dup1, 17)
	addAsset(t, ctx, st, "d2.jpg", dup2, 17)
	addAsset(t, ctx, st, "d3.jpg", dup3, 17)

	groups, e := FindDuplicates(ctx, st, "s")
	if e != nil {
		t.Fatal(e)
	}
	if len(groups) != 1 || len(groups[0].Files) != 3 || groups[0].Size != 17 {
		t.Fatalf("unexpected groups: %+v", groups)
	}
	seen := map[string]bool{}
	for _, f := range groups[0].Files {
		seen[f.Filename] = true
	}
	if !seen["d1.jpg"] || !seen["d2.jpg"] || !seen["d3.jpg"] || seen["a.jpg"] || seen["b.jpg"] {
		t.Fatalf("wrong files: %+v", groups[0].Files)
	}
	// Quick hashes are persisted for all size-duplicate candidates; full
	// SHA-1 is only computed for quick-hash collisions.
	if q, f := hashCounts(t, st); q != 5 || f != 3 {
		t.Fatalf("expected quick=5 full=3 cached, got quick=%d full=%d", q, f)
	}
	// Remove files: second pass must reuse cached hashes without re-reading disk.
	for _, p := range []string{sameSizeA, sameSizeB, dup1, dup2, dup3} {
		if e := os.Remove(p); e != nil {
			t.Fatal(e)
		}
	}
	groups2, e := FindDuplicates(ctx, st, "s")
	if e != nil || len(groups2) != 1 || len(groups2[0].Files) != 3 {
		t.Fatalf("cached second pass failed: %+v %v", groups2, e)
	}
}

func hashCounts(t *testing.T, st *store.Store) (int, int) {
	t.Helper()
	var q, f int
	if e := st.ReadDB().QueryRow(`SELECT COALESCE(SUM(CASE WHEN quick_hash<>'' THEN 1 ELSE 0 END),0), COALESCE(SUM(CASE WHEN sha1_hash<>'' THEN 1 ELSE 0 END),0) FROM assets WHERE source_id='s'`).Scan(&q, &f); e != nil {
		t.Fatal(e)
	}
	return q, f
}

func TestPreviewLREvict(t *testing.T) {
	dir := t.TempDir()
	p := NewPreviewer(dir, 1) // 1 MiB budget
	mk := func(key string, age time.Duration) {
		d := filepath.Join(dir, key)
		if e := os.MkdirAll(d, 0755); e != nil {
			t.Fatal(e)
		}
		data := bytes.Repeat([]byte{'x'}, 400*1024)
		if e := os.WriteFile(filepath.Join(d, "0.jpg"), data, 0644); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(filepath.Join(d, "meta.json"), []byte(`{"frame_count":1}`), 0644); e != nil {
			t.Fatal(e)
		}
		ts := time.Now().Add(-age)
		_ = os.Chtimes(filepath.Join(d, "0.jpg"), ts, ts)
		_ = os.Chtimes(d, ts, ts)
	}
	mk("old", 3*time.Hour)
	mk("mid", 2*time.Hour)
	mk("new", time.Hour)
	p.evict()
	if _, e := os.Stat(filepath.Join(dir, "old")); !os.IsNotExist(e) {
		t.Fatalf("oldest entry should be evicted: %v", e)
	}
	for _, k := range []string{"mid", "new"} {
		if _, e := os.Stat(filepath.Join(dir, k)); e != nil {
			t.Fatalf("%s should be retained: %v", k, e)
		}
	}
}

func TestSaveUploadedFramesCleansStaleFrames(t *testing.T) {
	dir := t.TempDir()
	p := NewPreviewer(dir, 1)
	if err := p.SaveUploadedFrames("k", [][]byte{[]byte("a"), []byte("b"), []byte("c")}); err != nil {
		t.Fatal(err)
	}
	// Add a legacy frame_*.jpg leftover to ensure cleanup removes it.
	if err := os.WriteFile(filepath.Join(dir, "k", "frame_2.jpg"), []byte("legacy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.SaveUploadedFrames("k", [][]byte{[]byte("only")}); err != nil {
		t.Fatal(err)
	}
	frames, err := p.ReadFrames("k")
	if err != nil || len(frames) != 1 {
		t.Fatalf("frames=%v err=%v", frames, err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "k"))
	if err != nil {
		t.Fatal(err)
	}
	jpgs := []string{}
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".jpg" {
			jpgs = append(jpgs, e.Name())
		}
	}
	if len(jpgs) != 1 || jpgs[0] != "0.jpg" {
		t.Fatalf("stale frames not cleaned: %v", jpgs)
	}
}
