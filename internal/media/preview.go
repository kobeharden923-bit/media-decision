package media

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"media-decision/internal/protocol"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	previewEvictMaxBytes       = int64(16 << 20)
	previewEvictMinBytes       = int64(256 << 10)
	previewEvictMinInterval    = 60 * time.Second
	previewEvictSyncLimitBytes = int64(32 << 20)
)

type Previewer struct {
	Dir   string
	MaxMB int
	sem   chan struct{}
	mu    sync.Mutex
	keys  map[string]*sync.Mutex

	evictMu         sync.Mutex
	bytesSinceEvict int64
	lastEvict       time.Time
	evicting        bool
}

func NewPreviewer(d string, m int) *Previewer {
	if m <= 0 {
		m = 2048
	}
	return &Previewer{Dir: d, MaxMB: m, sem: make(chan struct{}, 16), keys: map[string]*sync.Mutex{}}
}
func (p *Previewer) keyLock(k string) *sync.Mutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.keys[k] == nil {
		p.keys[k] = &sync.Mutex{}
	}
	return p.keys[k]
}
func PreviewKey(path string, st os.FileInfo, w, n int) string {
	h := sha1.Sum([]byte(fmt.Sprintf("%s|%d|%d|%d|%d", path, st.Size(), st.ModTime().UnixNano(), w, n)))
	return hex.EncodeToString(h[:])[:24]
}
func (p *Previewer) Frames(ctx context.Context, path string, w, n int) (string, []string, float64, error) {
	if w < 128 {
		w = 128
	}
	if w > 1280 {
		w = 1280
	}
	if n < 1 {
		n = 1
	}
	if n > 6 {
		n = 6
	}
	st, e := os.Stat(path)
	if e != nil {
		return "", nil, 0, e
	}
	key := PreviewKey(path, st, w, n)
	l := p.keyLock(key)
	l.Lock()
	defer l.Unlock()
	dir := filepath.Join(p.Dir, key)
	if b, e := os.ReadFile(filepath.Join(dir, "meta.json")); e == nil {
		var m struct {
			FrameCount int     `json:"frame_count"`
			Duration   float64 `json:"duration"`
		}
		if json.Unmarshal(b, &m) == nil && m.FrameCount > 0 {
			u, e := readURLs(dir, m.FrameCount)
			if e == nil {
				touch(dir)
				return key, u, m.Duration, nil
			}
		}
	}
	if e = os.MkdirAll(dir, 0755); e != nil {
		return "", nil, 0, e
	}
	p.sem <- struct{}{}
	defer func() { <-p.sem }()
	video := VideoExts[strings.ToLower(filepath.Ext(path))]
	dur := 0.0
	if video {
		dur = probeDuration(ctx, path)
		if dur <= 0 {
			dur = 1
		}
	}
	count := 1
	if video {
		count = n
	}
	var addedBytes int64
	for i := 0; i < count; i++ {
		out := filepath.Join(dir, strconv.Itoa(i)+".jpg")
		args := []string{"-y", "-v", "error"}
		if video {
			args = append(args, "-ss", fmt.Sprintf("%.3f", dur*(float64(i)+.5)/float64(count)))
		}
		args = append(args, "-i", path, "-frames:v", "1", "-vf", fmt.Sprintf("scale='min(%d,iw)':-2", w), "-q:v", "4", out)
		err := exec.CommandContext(ctx, "ffmpeg", args...).Run()
		if err == nil {
			if st, se := os.Stat(out); se != nil || st.Size() == 0 {
				err = fmt.Errorf("ffmpeg produced empty frame")
			}
		}
		if err != nil && !video {
			_ = os.Remove(out)
			if se := exec.CommandContext(ctx, "sips", "-Z", strconv.Itoa(w), "-s", "format", "jpeg", path, "--out", out).Run(); se != nil {
				return "", nil, dur, err
			}
			if st, se := os.Stat(out); se != nil || st.Size() == 0 {
				return "", nil, dur, err
			}
		} else if err != nil {
			return "", nil, dur, err
		}
		if st, se := os.Stat(out); se == nil && st.Size() > 0 {
			addedBytes += st.Size()
		}
	}
	m, _ := json.Marshal(map[string]any{"frame_count": count, "duration": dur, "created_at": protocol.NowISO()})
	_ = os.WriteFile(filepath.Join(dir, "meta.json"), m, 0644)
	addedBytes += int64(len(m))
	u, e := readURLs(dir, count)
	if e == nil {
		touch(dir)
		p.maybeEvict(addedBytes)
	}
	return key, u, dur, e
}
func probeDuration(ctx context.Context, path string) float64 {
	o, e := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "default=nw=1:nk=1", path).Output()
	if e != nil {
		return 0
	}
	v, _ := strconv.ParseFloat(strings.TrimSpace(string(o)), 64)
	return v
}
func readURLs(d string, n int) ([]string, error) {
	o := make([]string, 0, n)
	for i := 0; i < n; i++ {
		b, e := os.ReadFile(filepath.Join(d, strconv.Itoa(i)+".jpg"))
		if e != nil {
			return nil, e
		}
		o = append(o, "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(b))
	}
	return o, nil
}
func touch(d string) { now := time.Now(); _ = os.Chtimes(d, now, now) }

// FramePaths returns existing on-disk frame JPEG paths for a preview key
// (0.jpg, 1.jpg, ...) in deterministic order.
func (p *Previewer) FramePaths(k string) ([]string, error) {
	if strings.TrimSpace(k) == "" {
		return nil, os.ErrNotExist
	}
	d := filepath.Join(p.Dir, k)
	b, e := os.ReadFile(filepath.Join(d, "meta.json"))
	if e != nil {
		return nil, e
	}
	var m struct {
		FrameCount int `json:"frame_count"`
	}
	if e = json.Unmarshal(b, &m); e != nil || m.FrameCount <= 0 {
		return nil, os.ErrNotExist
	}
	paths := make([]string, 0, m.FrameCount)
	for i := 0; i < m.FrameCount; i++ {
		f := filepath.Join(d, strconv.Itoa(i)+".jpg")
		if st, err := os.Stat(f); err == nil && !st.IsDir() && st.Size() > 0 {
			paths = append(paths, f)
		}
	}
	if len(paths) == 0 {
		return nil, os.ErrNotExist
	}
	touch(d)
	return paths, nil
}

func (p *Previewer) ReadFrames(k string) ([]string, error) {
	d := filepath.Join(p.Dir, k)
	b, e := os.ReadFile(filepath.Join(d, "meta.json"))
	if e != nil {
		return nil, e
	}
	var m struct {
		FrameCount int `json:"frame_count"`
	}
	if e = json.Unmarshal(b, &m); e != nil {
		return nil, e
	}
	u, e := readURLs(d, m.FrameCount)
	if e == nil {
		touch(d)
	}
	return u, e
}

// HasThumb is a lightweight read-only existence check for a preview's 0.jpg.
// Unlike ThumbFile it never touches the directory mtime, avoiding thousands of
// Chtimes inode writes during incremental mobile sync lists.
func (p *Previewer) HasThumb(k string) bool {
	k = strings.TrimSpace(k)
	if k == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(p.Dir, k, "0.jpg"))
	return err == nil && !st.IsDir() && st.Size() > 0
}

func (p *Previewer) ThumbFile(k string) (string, error) {
	d := filepath.Join(p.Dir, k)
	f := filepath.Join(d, "0.jpg")
	if _, e := os.Stat(f); e != nil {
		return "", e
	}
	touch(d)
	return f, nil
}
func (p *Previewer) SaveUploadedFrames(k string, j [][]byte) error {
	d := filepath.Join(p.Dir, k)
	_, statErr := os.Stat(d)
	existed := statErr == nil
	if e := os.MkdirAll(d, 0755); e != nil {
		return e
	}
	var addedBytes int64
	for i, b := range j {
		if e := os.WriteFile(filepath.Join(d, strconv.Itoa(i)+".jpg"), b, 0644); e != nil {
			return e
		}
		addedBytes += int64(len(b))
	}
	// Only existing preview directories can contain stale frames; newly created
	// directories skip this readdir entirely.
	if existed {
		// Drop stale frame files: numeric indices >= len(j), plus any legacy
		// frame_*.jpg or other .jpg names not part of the current frame set.
		if entries, err := os.ReadDir(d); err == nil {
			for _, ent := range entries {
				name := ent.Name()
				if !strings.HasSuffix(strings.ToLower(name), ".jpg") {
					continue
				}
				base := strings.TrimSuffix(name, filepath.Ext(name))
				n, err := strconv.Atoi(base)
				if err == nil && n >= 0 && n < len(j) {
					continue
				}
				_ = os.Remove(filepath.Join(d, name))
			}
		}
	}
	b, _ := json.Marshal(map[string]any{"frame_count": len(j), "duration": 0, "created_at": protocol.NowISO()})
	if e := os.WriteFile(filepath.Join(d, "meta.json"), b, 0644); e != nil {
		return e
	}
	addedBytes += int64(len(b))
	touch(d)
	p.maybeEvict(addedBytes)
	return nil
}
func (p *Previewer) maxBytes() int64 {
	mb := p.MaxMB
	if mb <= 0 {
		mb = 2048
	}
	return int64(mb) * 1024 * 1024
}

func (p *Previewer) evictByteThreshold() int64 {
	lim := p.maxBytes()
	threshold := previewEvictMaxBytes
	if lim/4 < threshold {
		threshold = lim / 4
	}
	if threshold < previewEvictMinBytes {
		threshold = previewEvictMinBytes
	}
	return threshold
}

// maybeEvict accumulates written bytes and triggers at most one single-flight
// eviction when the byte threshold, first-use condition or 60s interval is met.
// Large production caches evict asynchronously; small caches (tests) evict
// synchronously so existing deterministic eviction expectations still hold.
func (p *Previewer) maybeEvict(addedBytes int64) {
	if addedBytes < 0 {
		addedBytes = 0
	}
	threshold := p.evictByteThreshold()
	lim := p.maxBytes()
	p.evictMu.Lock()
	p.bytesSinceEvict += addedBytes
	shouldEvict := false
	if !p.evicting && (p.bytesSinceEvict >= threshold || p.lastEvict.IsZero() || time.Since(p.lastEvict) >= previewEvictMinInterval) {
		p.evicting = true
		p.bytesSinceEvict = 0
		shouldEvict = true
	}
	p.evictMu.Unlock()
	if !shouldEvict {
		return
	}
	if lim <= previewEvictSyncLimitBytes {
		p.runEvict()
		return
	}
	go p.runEvict()
}

func (p *Previewer) runEvict() {
	defer func() {
		p.evictMu.Lock()
		p.evicting = false
		p.lastEvict = time.Now()
		p.evictMu.Unlock()
	}()
	p.evict()
}

func (p *Previewer) evict() {
	ents, _ := os.ReadDir(p.Dir)
	type x struct {
		d string
		t time.Time
		s int64
	}
	all := make([]x, 0, len(ents))
	var total int64
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		info, er := e.Info()
		if er != nil {
			continue
		}
		d := filepath.Join(p.Dir, e.Name())
		var s int64
		if files, err := os.ReadDir(d); err == nil {
			for _, f := range files {
				if f.IsDir() {
					continue
				}
				if fi, ierr := f.Info(); ierr == nil {
					s += fi.Size()
				}
			}
		}
		all = append(all, x{d: d, t: info.ModTime(), s: s})
		total += s
	}
	lim := p.maxBytes()
	if total <= lim {
		return
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
	for i := range all {
		if total <= lim {
			break
		}
		if err := os.RemoveAll(all[i].d); err == nil {
			total -= all[i].s
		}
	}
}

// validPreviewKey accepts only safe hex/slug keys (no path separators or dots)
// so RemoveKeys can never escape the previews directory.
func validPreviewKey(k string) bool {
	if k == "" || len(k) > 128 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// RemoveKeys deletes preview cache artefacts for the given keys without ever
// touching source original media. It removes both the current per-key
// directory (<Dir>/<key>/) and legacy flat files (<Dir>/<key>_*.jpg). Invalid
// or unsafe keys are ignored. Returns the number of cache entries removed.
func (p *Previewer) RemoveKeys(keys []string) int {
	if p == nil || strings.TrimSpace(p.Dir) == "" || len(keys) == 0 {
		return 0
	}
	validKeys := make([]string, 0, len(keys))
	keySet := make(map[string]bool, len(keys))
	for _, raw := range keys {
		key := strings.TrimSpace(raw)
		if !validPreviewKey(key) || keySet[key] {
			continue
		}
		keySet[key] = true
		validKeys = append(validKeys, key)
	}
	if len(validKeys) == 0 {
		return 0
	}
	// Scan Dir once to map any legacy flat preview frames (<key>_*.jpg) in O(N).
	legacyByKey := map[string][]string{}
	if entries, err := os.ReadDir(p.Dir); err == nil {
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if !strings.HasSuffix(strings.ToLower(name), ".jpg") {
				continue
			}
			idx := strings.LastIndexByte(name, '_')
			if idx <= 0 {
				continue
			}
			prefix := name[:idx]
			if keySet[prefix] {
				legacyByKey[prefix] = append(legacyByKey[prefix], name)
			}
		}
	}
	removed := 0
	for _, key := range validKeys {
		lock := p.keyLock(key)
		lock.Lock()
		dir := filepath.Join(p.Dir, key)
		if _, err := os.Lstat(dir); err == nil {
			if err := os.RemoveAll(dir); err == nil {
				removed++
			}
		}
		for _, name := range legacyByKey[key] {
			if err := os.Remove(filepath.Join(p.Dir, name)); err == nil {
				removed++
			}
		}
		lock.Unlock()
	}
	return removed
}
