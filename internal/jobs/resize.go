package jobs

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"math"
	"strings"
	"sync"
)

const (
	scaledFrameCacheMaxBytes      = 16 << 20
	scaledFrameCacheMaxEntries    = 512
	scaledFrameCacheMaxEntryBytes = 2 << 20
)

// resizeFrameDataURL downscales a base64 image data URL so that its longest
// edge is at most maxEdge. It returns (raw, false) when no work is needed or
// when the input cannot be decoded, so legacy/mock frame payloads pass through
// untouched. The original data URL and any on-disk preview cache are never
// modified.
func resizeFrameDataURL(raw string, maxEdge int) (string, bool) {
	if maxEdge <= 0 {
		return raw, false
	}
	comma := strings.IndexByte(raw, ',')
	if comma < 0 {
		return raw, false
	}
	header := raw[:comma]
	if !strings.HasPrefix(header, "data:image/") || !strings.HasSuffix(header, ";base64") {
		return raw, false
	}
	imgBytes, err := base64.StdEncoding.DecodeString(raw[comma+1:])
	if err != nil {
		return raw, false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(imgBytes))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return raw, false
	}
	// Fast path: no pixel decode, no re-encode, no quality loss.
	if cfg.Width <= maxEdge && cfg.Height <= maxEdge {
		return raw, false
	}
	img, _, err := image.Decode(bytes.NewReader(imgBytes))
	if err != nil {
		return raw, false
	}
	bounds := img.Bounds()
	srcW, srcH := bounds.Dx(), bounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return raw, false
	}
	if srcW <= maxEdge && srcH <= maxEdge {
		return raw, false
	}
	var dstW, dstH int
	if srcW >= srcH {
		dstW = maxEdge
		dstH = int(math.Round(float64(srcH) * float64(maxEdge) / float64(srcW)))
	} else {
		dstH = maxEdge
		dstW = int(math.Round(float64(srcW) * float64(maxEdge) / float64(srcH)))
	}
	if dstW < 1 {
		dstW = 1
	}
	if dstH < 1 {
		dstH = 1
	}

	out := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	scaleX := float64(srcW) / float64(dstW)
	scaleY := float64(srcH) / float64(dstH)
	for dy := 0; dy < dstH; dy++ {
		srcY0 := float64(dy) * scaleY
		srcY1 := float64(dy+1) * scaleY
		sy0 := int(math.Floor(srcY0))
		sy1 := int(math.Ceil(srcY1))
		if sy0 < 0 {
			sy0 = 0
		}
		if sy1 > srcH {
			sy1 = srcH
		}
		if sy1 <= sy0 {
			sy1 = sy0 + 1
			if sy1 > srcH {
				sy1 = srcH
			}
		}
		for dx := 0; dx < dstW; dx++ {
			srcX0 := float64(dx) * scaleX
			srcX1 := float64(dx+1) * scaleX
			sx0 := int(math.Floor(srcX0))
			sx1 := int(math.Ceil(srcX1))
			if sx0 < 0 {
				sx0 = 0
			}
			if sx1 > srcW {
				sx1 = srcW
			}
			if sx1 <= sx0 {
				sx1 = sx0 + 1
				if sx1 > srcW {
					sx1 = srcW
				}
			}
			var sr, sg, sb, sa, sw float64
			for sy := sy0; sy < sy1; sy++ {
				wy := math.Min(float64(sy+1), srcY1) - math.Max(float64(sy), srcY0)
				if wy <= 0 {
					continue
				}
				py := bounds.Min.Y + sy
				for sx := sx0; sx < sx1; sx++ {
					wx := math.Min(float64(sx+1), srcX1) - math.Max(float64(sx), srcX0)
					if wx <= 0 {
						continue
					}
					w := wx * wy
					r16, g16, b16, a16 := img.At(bounds.Min.X+sx, py).RGBA()
					sr += float64(r16) * w
					sg += float64(g16) * w
					sb += float64(b16) * w
					sa += float64(a16) * w
					sw += w
				}
			}
			if sw <= 0 {
				continue
			}
			avgA := sa / sw
			avgR := sr / sw
			avgG := sg / sw
			avgB := sb / sw
			if avgA > 0 {
				// At().RGBA() returns alpha-premultiplied 16-bit values.
				avgR = avgR * 65535 / avgA
				avgG = avgG * 65535 / avgA
				avgB = avgB * 65535 / avgA
			}
			off := (dy-out.Rect.Min.Y)*out.Stride + (dx-out.Rect.Min.X)*4
			out.Pix[off] = clamp16To8(avgR)
			out.Pix[off+1] = clamp16To8(avgG)
			out.Pix[off+2] = clamp16To8(avgB)
			out.Pix[off+3] = 255
		}
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: 82}); err != nil {
		return raw, false
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buf.Bytes()), true
}

func clamp16To8(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 65535 {
		return 255
	}
	n := int(math.Round(v * 255 / 65535))
	if n < 0 {
		return 0
	}
	if n > 255 {
		return 255
	}
	return uint8(n)
}

type scaledCacheEntry struct {
	value string
	size  int
}

// scaledFrameCache is a bounded, thread-safe, FIFO content-addressed cache for
// model-sized frame data URLs. Its zero value is ready for use through the
// cache helper methods below.
type scaledFrameCache struct {
	mu         sync.Mutex
	entries    map[string]*scaledCacheEntry
	order      []string
	totalBytes int
	maxBytes   int
	maxEntries int
	hits       int
	misses     int
}

func newScaledFrameCache() *scaledFrameCache {
	return &scaledFrameCache{
		entries:    map[string]*scaledCacheEntry{},
		maxBytes:   scaledFrameCacheMaxBytes,
		maxEntries: scaledFrameCacheMaxEntries,
	}
}

func (c *scaledFrameCache) ensureInitLocked() {
	if c.entries == nil {
		c.entries = map[string]*scaledCacheEntry{}
	}
	if c.maxBytes <= 0 {
		c.maxBytes = scaledFrameCacheMaxBytes
	}
	if c.maxEntries <= 0 {
		c.maxEntries = scaledFrameCacheMaxEntries
	}
}

func (c *scaledFrameCache) get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()
	if entry, ok := c.entries[key]; ok {
		c.hits++
		return entry.value, true
	}
	c.misses++
	return "", false
}

func (c *scaledFrameCache) put(key, value string) {
	if len(value) > scaledFrameCacheMaxEntryBytes {
		return
	}
	size := len(key) + len(value)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()
	if entry, ok := c.entries[key]; ok {
		c.totalBytes += size - entry.size
		entry.value = value
		entry.size = size
		c.evictLocked()
		return
	}
	c.entries[key] = &scaledCacheEntry{value: value, size: size}
	c.order = append(c.order, key)
	c.totalBytes += size
	c.evictLocked()
}

func (c *scaledFrameCache) evictLocked() {
	for (len(c.entries) > c.maxEntries || c.totalBytes > c.maxBytes) && len(c.order) > 0 {
		key := c.order[0]
		c.order = c.order[1:]
		entry, ok := c.entries[key]
		if !ok {
			continue
		}
		delete(c.entries, key)
		c.totalBytes -= entry.size
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
	}
}

// frameCache returns the runner's cache, lazily initializing it for zero-value
// Runners as well.
func (r *Runner) frameCache() *scaledFrameCache {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.scaledFrameCache == nil {
		r.scaledFrameCache = newScaledFrameCache()
	}
	return r.scaledFrameCache
}

// downscaleFramesForModel returns a fresh slice of frames sized for model
// inference. Input frames and their on-disk preview cache remain untouched.
func (r *Runner) downscaleFramesForModel(frames []string, maxEdge int) []string {
	out := make([]string, len(frames))
	if maxEdge <= 0 {
		copy(out, frames)
		return out
	}
	cache := r.frameCache()
	for i, raw := range frames {
		key := fmt.Sprintf("%x|%d", sha256.Sum256([]byte(raw)), maxEdge)
		if cached, ok := cache.get(key); ok {
			out[i] = cached
			continue
		}
		scaled, _ := resizeFrameDataURL(raw, maxEdge)
		cache.put(key, scaled)
		out[i] = scaled
	}
	return out
}
