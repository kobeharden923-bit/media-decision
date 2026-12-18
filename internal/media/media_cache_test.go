package media

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMediaCacheDefaultsAndSafeExt(t *testing.T) {
	c := NewMediaCache(t.TempDir())
	if c.MaxMB != 512 || c.MaxFileBytes != 256<<20 {
		t.Fatalf("defaults MaxMB=%d MaxFileBytes=%d", c.MaxMB, c.MaxFileBytes)
	}
	if MediaCacheKey("s", "a", "fp") == MediaCacheKey("s", "a", "fp2") || len(MediaCacheKey("s", "a", "fp")) != 24 {
		t.Fatal("key mismatch")
	}
	cases := []struct{ name, ct, typ, want string }{
		{"clip.MOV", "", "video", ".mov"},
		{"x.unknown", "video/webm", "video", ".webm"},
		{"x", "", "video", ".mp4"},
		{"x", "image/png", "image", ".png"},
		{"x", "text/plain", "image", ".bin"},
		{"weird", "text/plain", "video", ".mp4"},
	}
	for _, tc := range cases {
		if got := SafeMediaExt(tc.name, tc.ct, tc.typ); got != tc.want {
			t.Fatalf("SafeMediaExt(%q,%q,%q)=%q want %q", tc.name, tc.ct, tc.typ, got, tc.want)
		}
	}
}

func TestMediaCachePutGetReplaceAndTooLarge(t *testing.T) {
	dir := t.TempDir()
	c := NewMediaCache(dir)

	// Temp files are ignored by Get.
	if err := os.WriteFile(filepath.Join(dir, "key1.mp4.tmp-123"), []byte("temp"), 0o644); err != nil {
		// dir may not exist yet
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "key1.mp4.tmp-123"), []byte("temp"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, ok := c.Get("key1"); ok {
		t.Fatal("Get must ignore tmp files")
	}

	n, err := c.Put("key1", ".mp4", strings.NewReader("video-data"), 100)
	if err != nil || n != 10 {
		t.Fatalf("Put n=%d err=%v", n, err)
	}
	path, mimeType, ok := c.Get("key1")
	if !ok || mimeType != "video/mp4" || filepath.Ext(path) != ".mp4" {
		t.Fatalf("Get path=%q mime=%q ok=%v", path, mimeType, ok)
	}
	// Replacing same key with different extension removes old file.
	if _, err := c.Put("key1", ".webm", strings.NewReader("webm-data"), 100); err != nil {
		t.Fatal(err)
	}
	path2, mime2, ok := c.Get("key1")
	if !ok || mime2 != "video/webm" || filepath.Ext(path2) != ".webm" {
		t.Fatalf("replace Get path=%q mime=%q ok=%v", path2, mime2, ok)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("old extension should be deleted: %v", err)
	}

	// Byte limit returns ErrMediaTooLarge and leaves no temp/final file.
	if _, err := c.Put("big", ".mp4", bytes.NewReader(make([]byte, 101)), 100); !errors.Is(err, ErrMediaTooLarge) {
		t.Fatalf("expected ErrMediaTooLarge, got %v", err)
	}
	if _, _, ok := c.Get("big"); ok {
		t.Fatal("too-large Put must not leave a cached file")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") && strings.HasPrefix(e.Name(), "big") {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}
}

func TestMediaCacheLRUAndRefresh(t *testing.T) {
	c := NewMediaCache(t.TempDir())
	c.MaxMB = 1 // 1 MiB
	chunk := bytes.Repeat([]byte{'x'}, 400*1024)
	putAt := func(key string, age time.Duration) string {
		if _, err := c.Put(key, ".mp4", bytes.NewReader(chunk), 0); err != nil {
			t.Fatal(err)
		}
		path, _, ok := c.Get(key)
		if !ok {
			t.Fatalf("missing %s after Put", key)
		}
		ts := time.Now().Add(-age)
		if err := os.Chtimes(path, ts, ts); err != nil {
			t.Fatal(err)
		}
		return path
	}
	aPath := putAt("a", 3*time.Hour)
	bPath := putAt("b", 2*time.Hour)
	cPath := putAt("c", time.Hour)
	if total := dirSize(t, c.Dir); total > 1024*1024 {
		t.Fatalf("cache exceeded max after LRU eviction: %d", total)
	}
	if _, err := os.Stat(aPath); !os.IsNotExist(err) {
		t.Fatalf("oldest a should be evicted: %v", err)
	}
	for _, p := range []string{bPath, cPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("recent file missing %s: %v", p, err)
		}
	}
	// Get refreshes b's ModTime; adding d should evict c (older modtime) not b.
	if _, _, ok := c.Get("b"); !ok {
		t.Fatal("b missing")
	}
	// Set c older than b explicitly to keep deterministic ordering.
	ts := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(cPath, ts, ts)
	dPath := putAt("d", 0)
	if _, err := os.Stat(cPath); !os.IsNotExist(err) {
		t.Fatalf("c should be evicted after b refresh: %v", err)
	}
	if _, err := os.Stat(bPath); err != nil {
		t.Fatalf("refreshed b must be kept: %v", err)
	}
	if _, err := os.Stat(dPath); err != nil {
		t.Fatalf("newly written d must never be evicted: %v", err)
	}
}

func dirSize(t *testing.T, dir string) int64 {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, e := range entries {
		info, err := e.Info()
		if err == nil {
			n += info.Size()
		}
	}
	return n
}

type gatedReader struct {
	started chan struct{}
	release chan struct{}
	sent    bool
}

func (r *gatedReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		n := copy(p, "first-chunk")
		close(r.started)
		return n, nil
	}
	<-r.release
	return 0, io.EOF
}

func TestMediaCacheSlowPutDoesNotBlockGet(t *testing.T) {
	c := NewMediaCache(t.TempDir())
	c.MaxMB = 10
	if _, err := c.Put("existing", ".jpg", strings.NewReader("cached"), 100); err != nil {
		t.Fatal(err)
	}
	reader := &gatedReader{started: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(reader.release) }) }
	defer release()
	putDone := make(chan error, 1)
	go func() {
		_, err := c.Put("slow", ".mp4", reader, 1024)
		putDone <- err
	}()
	select {
	case <-reader.started:
	case <-time.After(2 * time.Second):
		t.Fatal("slow Put did not start")
	}

	// While Put is blocked mid-stream on reader.Read, Get for another key must
	// return promptly (c.mu must not be held during io.Copy).
	getDone := make(chan bool, 1)
	go func() {
		_, _, ok := c.Get("existing")
		getDone <- ok
	}()
	select {
	case ok := <-getDone:
		if !ok {
			t.Fatal("Get existing failed during slow Put")
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("Get blocked by slow Put streaming")
	}
	release()
	select {
	case err := <-putDone:
		if err != nil {
			t.Fatalf("slow Put err: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow Put did not finish")
	}
	if _, _, ok := c.Get("slow"); !ok {
		t.Fatal("slow Put result missing")
	}
}
