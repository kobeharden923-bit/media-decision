package media

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultMediaCacheMaxMB       = 512
	defaultMediaCacheMaxFileSize = int64(256 << 20)
)

// ErrMediaTooLarge is returned when an uploaded media stream exceeds maxBytes.
var ErrMediaTooLarge = errors.New("media exceeds max file size")

var mediaExtMIME = map[string]string{
	".mp4":  "video/mp4",
	".mov":  "video/quicktime",
	".m4v":  "video/x-m4v",
	".webm": "video/webm",
	".mkv":  "video/x-matroska",
	".avi":  "video/x-msvideo",
	".3gp":  "video/3gpp",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
	".heic": "image/heic",
}

var contentTypeToExt = map[string]string{
	"video/mp4":        ".mp4",
	"video/quicktime":  ".mov",
	"video/x-m4v":      ".m4v",
	"video/webm":       ".webm",
	"video/x-matroska": ".mkv",
	"video/x-msvideo":  ".avi",
	"video/3gpp":       ".3gp",
	"image/jpeg":       ".jpg",
	"image/jpg":        ".jpg",
	"image/png":        ".png",
	"image/webp":       ".webp",
	"image/heic":       ".heic",
}

// MediaCacheKey derives the cache key for an asset. A fingerprint change makes
// the old cached original unreachable.
func MediaCacheKey(sourceID, assetKey, fingerprint string) string {
	sum := sha1.Sum([]byte(fmt.Sprintf("%s|%s|%s", sourceID, assetKey, fingerprint)))
	return hex.EncodeToString(sum[:])[:24]
}

// SafeMediaExt chooses a safe extension from filename, Content-Type or media
// type using the whitelist. Video falls back to .mp4, anything else to .bin.
func SafeMediaExt(filename, contentType, mediaType string) string {
	if ext := strings.ToLower(strings.TrimSpace(filepath.Ext(strings.TrimSpace(filename)))); ext != "" {
		if _, ok := mediaExtMIME[ext]; ok {
			return ext
		}
	}
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if ext, ok := contentTypeToExt[ct]; ok {
		return ext
	}
	if strings.EqualFold(strings.TrimSpace(mediaType), "video") {
		return ".mp4"
	}
	return ".bin"
}

func mediaMIME(ext string) string {
	ext = strings.ToLower(ext)
	if m, ok := mediaExtMIME[ext]; ok {
		return m
	}
	if m := mime.TypeByExtension(ext); m != "" {
		return m
	}
	return "application/octet-stream"
}

// MediaCache is a small disk-backed LRU cache for on-demand original media.
type MediaCache struct {
	mu           sync.Mutex
	Dir          string
	MaxMB        int
	MaxFileBytes int64
}

// NewMediaCache creates a cache rooted at dir with default limits (512 MB,
// 256 MB per file). The directory is created lazily on first Put.
func NewMediaCache(dir string) *MediaCache {
	return &MediaCache{Dir: dir, MaxMB: defaultMediaCacheMaxMB, MaxFileBytes: defaultMediaCacheMaxFileSize}
}

func (c *MediaCache) limits() (int, int64) {
	maxMB := c.MaxMB
	if maxMB <= 0 {
		maxMB = defaultMediaCacheMaxMB
	}
	maxFile := c.MaxFileBytes
	if maxFile <= 0 {
		maxFile = defaultMediaCacheMaxFileSize
	}
	return maxMB, maxFile
}

func validKey(key string) bool {
	return key != "" && !strings.ContainsAny(key, `/\`) && !strings.Contains(key, "..")
}

// Get finds <key>.* (ignoring temporary files), refreshes its ModTime for LRU,
// and returns the path and MIME type.
func (c *MediaCache) Get(key string) (string, string, bool) {
	if c == nil || c.Dir == "" || !validKey(key) {
		return "", "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, err := os.ReadDir(c.Dir)
	if err != nil {
		return "", "", false
	}
	prefix := key + "."
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasPrefix(name, prefix) || strings.Contains(name, ".tmp") {
			continue
		}
		full := filepath.Join(c.Dir, name)
		now := time.Now()
		if err := os.Chtimes(full, now, now); err != nil {
			continue
		}
		ext := strings.TrimPrefix(name, key)
		return full, mediaMIME(ext), true
	}
	return "", "", false
}

// Put streams r into <key><ext>.tmp-* and atomically installs it as <key><ext>,
// deleting stale extensions for the same key and evicting oldest files until
// the cache is within MaxMB (never evicting the newly written file).
func (c *MediaCache) Put(key, ext string, r io.Reader, maxBytes int64) (int64, error) {
	if c == nil || c.Dir == "" || r == nil {
		return 0, errors.New("invalid media cache put")
	}
	if !validKey(key) {
		return 0, errors.New("invalid media cache key")
	}
	ext = strings.ToLower(strings.TrimSpace(ext))
	if _, ok := mediaExtMIME[ext]; !ok {
		ext = ".bin"
	}
	_, defaultMax := c.limits()
	if maxBytes <= 0 {
		maxBytes = defaultMax
	}
	// Stream the body outside c.mu so slow Wi-Fi uploads do not block Get()
	// or other media reads while bytes are arriving.
	if err := os.MkdirAll(c.Dir, 0o755); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(c.Dir, key+ext+".tmp-")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	n, err := io.Copy(tmp, io.LimitReader(r, maxBytes+1))
	if err != nil {
		_ = tmp.Close()
		return 0, err
	}
	if n > maxBytes {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		cleanup = false
		return 0, ErrMediaTooLarge
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}

	finalBase := key + ext
	finalPath := filepath.Join(c.Dir, finalBase)
	// Only the quick install/cleanup/eviction section holds the mutex.
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, _ := os.ReadDir(c.Dir)
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if name == finalBase || strings.Contains(name, ".tmp") {
			continue
		}
		if strings.HasPrefix(name, key+".") {
			_ = os.Remove(filepath.Join(c.Dir, name))
		}
	}
	if err := os.Rename(tmpName, finalPath); err != nil {
		return 0, err
	}
	cleanup = false
	c.evictLocked(finalBase)
	return n, nil
}

func (c *MediaCache) evictLocked(keepBase string) {
	maxMB, _ := c.limits()
	limit := int64(maxMB) * 1024 * 1024
	entries, err := os.ReadDir(c.Dir)
	if err != nil {
		return
	}
	type item struct {
		name string
		size int64
		mod  int64
	}
	items := make([]item, 0, len(entries))
	var total int64
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.Contains(name, ".tmp") {
			continue
		}
		info, err := ent.Info()
		if err != nil {
			continue
		}
		items = append(items, item{name: name, size: info.Size(), mod: info.ModTime().UnixNano()})
		total += info.Size()
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].mod != items[j].mod {
			return items[i].mod < items[j].mod
		}
		return items[i].name < items[j].name
	})
	for total > limit {
		removed := false
		for i := range items {
			if items[i].name == keepBase {
				continue
			}
			_ = os.Remove(filepath.Join(c.Dir, items[i].name))
			total -= items[i].size
			items = append(items[:i], items[i+1:]...)
			removed = true
			break
		}
		if !removed {
			break
		}
	}
}
