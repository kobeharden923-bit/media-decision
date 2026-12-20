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
	"strconv"
	"strings"
	"sync"
	"time"
)

type Previewer struct {
	Dir   string
	MaxMB int
	sem   chan struct{}
	mu    sync.Mutex
	keys  map[string]*sync.Mutex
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
	}
	m, _ := json.Marshal(map[string]any{"frame_count": count, "duration": dur, "created_at": protocol.NowISO()})
	_ = os.WriteFile(filepath.Join(dir, "meta.json"), m, 0644)
	u, e := readURLs(dir, count)
	if e == nil {
		touch(dir)
		p.evict()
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
	if e := os.MkdirAll(d, 0755); e != nil {
		return e
	}
	for i, b := range j {
		if e := os.WriteFile(filepath.Join(d, strconv.Itoa(i)+".jpg"), b, 0644); e != nil {
			return e
		}
	}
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
	b, _ := json.Marshal(map[string]any{"frame_count": len(j), "duration": 0, "created_at": protocol.NowISO()})
	if e := os.WriteFile(filepath.Join(d, "meta.json"), b, 0644); e != nil {
		return e
	}
	touch(d)
	p.evict()
	return nil
}
func (p *Previewer) evict() {
	ents, _ := os.ReadDir(p.Dir)
	type x struct {
		d string
		t time.Time
		s int64
	}
	all := []x{}
	var total int64
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		d := filepath.Join(p.Dir, e.Name())
		var s int64
		_ = filepath.Walk(d, func(_ string, i os.FileInfo, er error) error {
			if er == nil && i != nil {
				s += i.Size()
			}
			return nil
		})
		st, er := os.Stat(d)
		if er == nil {
			all = append(all, x{d, st.ModTime(), s})
			total += s
		}
	}
	lim := int64(p.MaxMB) * 1024 * 1024
	for total > lim && len(all) > 0 {
		z := 0
		for i := range all {
			if all[i].t.Before(all[z].t) {
				z = i
			}
		}
		_ = os.RemoveAll(all[z].d)
		total -= all[z].s
		all = append(all[:z], all[z+1:]...)
	}
}
