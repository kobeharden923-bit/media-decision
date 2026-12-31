package media

import (
	"bytes"
	"context"
	"errors"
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
	if _, e := os.Stat(filepath.Join(dir, "old")); !errors.Is(e, os.ErrNotExist) {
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

func TestPreviewerEvictThrottleAndThresholdLRU(t *testing.T) {
	dir := t.TempDir()
	p := NewPreviewer(dir, 1) // 1 MiB budget, 256 KiB evict byte threshold, sync eviction
	small := bytes.Repeat([]byte{'a'}, 100)
	if err := p.SaveUploadedFrames("k1", [][]byte{small}); err != nil {
		t.Fatal(err)
	}
	p.evictMu.Lock()
	last1 := p.lastEvict
	p.evictMu.Unlock()
	if last1.IsZero() {
		t.Fatal("first write should have run initial eviction")
	}

	// Create an oversized stale directory after the first eviction.
	staleDir := filepath.Join(dir, "stale")
	if err := os.MkdirAll(staleDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "0.jpg"), bytes.Repeat([]byte{'s'}, 1100*1024), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "meta.json"), []byte(`{"frame_count":1}`), 0644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	_ = os.Chtimes(filepath.Join(staleDir, "0.jpg"), old, old)
	_ = os.Chtimes(staleDir, old, old)

	// Small write below byte threshold and within 60s must NOT trigger another
	// full-directory eviction pass.
	if err := p.SaveUploadedFrames("k2", [][]byte{bytes.Repeat([]byte{'b'}, 1024)}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staleDir); err != nil {
		t.Fatalf("stale dir should survive throttled small write: %v", err)
	}
	p.evictMu.Lock()
	last2 := p.lastEvict
	bytesSince := p.bytesSinceEvict
	p.evictMu.Unlock()
	if !last2.Equal(last1) {
		t.Fatalf("eviction ran again below threshold: last %v -> %v", last1, last2)
	}
	if bytesSince <= 0 || bytesSince >= p.evictByteThreshold() {
		t.Fatalf("bytesSinceEvict=%d threshold=%d unexpected", bytesSince, p.evictByteThreshold())
	}

	// Crossing the byte threshold triggers synchronous eviction; the oldest
	// oversized stale directory is removed first (LRU) while newer k1/k2/k3 stay.
	if err := p.SaveUploadedFrames("k3", [][]byte{bytes.Repeat([]byte{'c'}, 300*1024)}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staleDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale dir should be evicted after threshold crossed: %v", err)
	}
	for _, k := range []string{"k1", "k2", "k3"} {
		if _, err := os.Stat(filepath.Join(dir, k, "0.jpg")); err != nil {
			t.Fatalf("newer preview %s should be retained: %v", k, err)
		}
	}
	p.evictMu.Lock()
	last3 := p.lastEvict
	p.evictMu.Unlock()
	if !last3.After(last1) {
		t.Fatal("eviction timestamp did not advance after threshold eviction")
	}
}

func TestPreviewerHasThumbReadOnly(t *testing.T) {
	dir := t.TempDir()
	p := NewPreviewer(dir, 1)
	if p.HasThumb("") || p.HasThumb("missing") {
		t.Fatal("HasThumb should report false for empty/missing preview keys")
	}
	if err := p.SaveUploadedFrames("thumbkey", [][]byte{[]byte("jpeg")}); err != nil {
		t.Fatal(err)
	}
	keyDir := filepath.Join(dir, "thumbkey")
	thumbPath := filepath.Join(keyDir, "0.jpg")
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(thumbPath, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(keyDir, old, old); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	beforeMtime := before.ModTime()
	if !p.HasThumb("thumbkey") {
		t.Fatal("HasThumb should find existing 0.jpg")
	}
	after, err := os.Stat(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(beforeMtime) {
		t.Fatalf("HasThumb modified directory mtime: %v -> %v", beforeMtime, after.ModTime())
	}
	if err := os.Remove(thumbPath); err != nil {
		t.Fatal(err)
	}
	if p.HasThumb("thumbkey") {
		t.Fatal("HasThumb should be false after 0.jpg is removed")
	}
}

func TestPreviewerRemoveKeysValidationAndLegacyFiles(t *testing.T) {
	root := t.TempDir()
	previewDir := filepath.Join(root, "previews")
	sourceDir := filepath.Join(root, "source")
	preview := NewPreviewer(previewDir, 8)
	if err := os.MkdirAll(filepath.Join(previewDir, "key-a"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(previewDir, "key-a", "0.jpg"), []byte("a"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(previewDir, "key-b"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(previewDir, "key-b", "0.jpg"), []byte("b"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(previewDir, "key-b_0.jpg"), []byte("legacy"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(previewDir, "other-key_0.jpg"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sourceDir, 0755); err != nil {
		t.Fatal(err)
	}
	orig := filepath.Join(sourceDir, "orig.jpg")
	if err := os.WriteFile(orig, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}

	// Invalid path traversal / separator keys are ignored and source originals
	// are never deleted.
	removed := preview.RemoveKeys([]string{"key-a", "../source/orig.jpg", "..", "a/b", ".", "", "key-a"})
	if removed != 1 {
		t.Fatalf("removed=%d want 1", removed)
	}
	if _, err := os.Stat(filepath.Join(previewDir, "key-a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("key-a directory still exists: %v", err)
	}
	if _, err := os.Stat(orig); err != nil {
		t.Fatalf("source original was touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(previewDir, "key-b", "0.jpg")); err != nil {
		t.Fatalf("other preview dir touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(previewDir, "other-key_0.jpg")); err != nil {
		t.Fatalf("other flat preview touched: %v", err)
	}

	// Remove directory + legacy flat file for key-b.
	removed = preview.RemoveKeys([]string{"key-b"})
	if removed != 2 {
		t.Fatalf("removed=%d want 2 (dir + legacy flat file)", removed)
	}
	if _, err := os.Stat(filepath.Join(previewDir, "key-b")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("key-b directory still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(previewDir, "key-b_0.jpg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("key-b legacy file still exists: %v", err)
	}
	if _, err := os.Stat(orig); err != nil {
		t.Fatalf("source original was touched after second removal: %v", err)
	}
}
