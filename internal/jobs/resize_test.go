package jobs

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"media-decision/internal/decision"
	"media-decision/internal/media"
	"media-decision/internal/protocol"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func resizeTestImageBytes(t *testing.T, format string, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r := uint8(0)
			g := uint8(0)
			b := uint8(0)
			if w > 1 {
				r = uint8(x * 255 / (w - 1))
			}
			if h > 1 {
				g = uint8(y * 255 / (h - 1))
			}
			b = uint8((x + y) % 256)
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var buf bytes.Buffer
	var err error
	if format == "png" {
		err = png.Encode(&buf, img)
	} else {
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85})
	}
	if err != nil {
		t.Fatalf("encode %s %dx%d: %v", format, w, h, err)
	}
	return buf.Bytes()
}

func resizeTestDataURL(format string, data []byte) string {
	return "data:image/" + format + ";base64," + base64.StdEncoding.EncodeToString(data)
}

func resizeTestDecodeDims(t *testing.T, dataURL string) (int, int, string) {
	t.Helper()
	comma := strings.IndexByte(dataURL, ',')
	if comma < 0 {
		t.Fatalf("not a data URL: %.60q", dataURL)
	}
	raw, err := base64.StdEncoding.DecodeString(dataURL[comma+1:])
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decode image config: %v", err)
	}
	return cfg.Width, cfg.Height, format
}

func resizeTestWriteJPEG(t *testing.T, path string, w, h int) []byte {
	t.Helper()
	data := resizeTestImageBytes(t, "jpeg", w, h)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return data
}

func resizeTestFileDims(t *testing.T, path string) (int, int) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		t.Fatalf("decode config %s: %v", path, err)
	}
	return cfg.Width, cfg.Height
}

func TestResizeFrameDataURLAndCache(t *testing.T) {
	cases := []struct {
		name         string
		srcW, srcH   int
		maxEdge      int
		wantW, wantH int
	}{
		{name: "landscape 640x480 -> 256x192", srcW: 640, srcH: 480, maxEdge: 256, wantW: 256, wantH: 192},
		{name: "portrait 288x512 -> 144x256", srcW: 288, srcH: 512, maxEdge: 256, wantW: 144, wantH: 256},
		{name: "portrait 540x720 -> 192x256", srcW: 540, srcH: 720, maxEdge: 256, wantW: 192, wantH: 256},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := resizeTestDataURL("jpeg", resizeTestImageBytes(t, "jpeg", tc.srcW, tc.srcH))
			out, changed := resizeFrameDataURL(raw, tc.maxEdge)
			if !changed {
				t.Fatalf("expected downscale for %dx%d at maxEdge=%d", tc.srcW, tc.srcH, tc.maxEdge)
			}
			w, h, format := resizeTestDecodeDims(t, out)
			if format != "jpeg" || w != tc.wantW || h != tc.wantH {
				t.Fatalf("resized dims/format=%dx%d %s want %dx%d jpeg", w, h, format, tc.wantW, tc.wantH)
			}
		})
	}

	// Fast path: smaller images are returned verbatim with no re-encode.
	smallRaw := resizeTestDataURL("jpeg", resizeTestImageBytes(t, "jpeg", 200, 180))
	if out, changed := resizeFrameDataURL(smallRaw, 256); changed || out != smallRaw {
		t.Fatalf("small image should pass through untouched: changed=%v same=%v", changed, out == smallRaw)
	}

	// PNG input is decoded and re-encoded as JPEG.
	pngRaw := resizeTestDataURL("png", resizeTestImageBytes(t, "png", 500, 300))
	pngOut, changed := resizeFrameDataURL(pngRaw, 256)
	if !changed || !strings.HasPrefix(pngOut, "data:image/jpeg;base64,") {
		t.Fatalf("PNG downscale should output JPEG data URL: changed=%v prefix=%.40q", changed, pngOut)
	}
	if w, h, format := resizeTestDecodeDims(t, pngOut); format != "jpeg" || w != 256 || h != 154 {
		t.Fatalf("PNG resized dims/format=%dx%d %s want 256x154 jpeg", w, h, format)
	}

	// Invalid or mock payloads pass through gracefully.
	for _, raw := range []string{
		"data:image/jpeg;base64,AA==",
		"not-a-data-url",
		"data:image/jpeg;base64,!!!!",
		"data:text/plain;base64,SGVsbG8=",
	} {
		if out, changed := resizeFrameDataURL(raw, 256); changed || out != raw {
			t.Fatalf("invalid/mock payload should pass through: in=%q changed=%v out=%q", raw, changed, out)
		}
	}

	// Content-hash cache: repeated frames reuse cached output.
	largeRaw := resizeTestDataURL("jpeg", resizeTestImageBytes(t, "jpeg", 640, 480))
	var zeroRunner Runner // zero-value runner lazily initializes its cache
	in := []string{largeRaw, smallRaw}
	out1 := zeroRunner.downscaleFramesForModel(in, 256)
	out2 := zeroRunner.downscaleFramesForModel(in, 256)
	if len(out1) != 2 || len(out2) != 2 || out1[0] != out2[0] || out1[1] != out2[1] {
		t.Fatalf("cache replay mismatch")
	}
	w, h, format := resizeTestDecodeDims(t, out1[0])
	if format != "jpeg" || w != 256 || h != 192 {
		t.Fatalf("downscaled model frame=%dx%d %s want 256x192 jpeg", w, h, format)
	}
	if w, h, format := resizeTestDecodeDims(t, out1[1]); format != "jpeg" || w != 200 || h != 180 {
		t.Fatalf("small model frame=%dx%d %s want 200x180 jpeg", w, h, format)
	}
	// Returned slice is independent of the input slice.
	out1[0] = "mutated"
	if in[0] != largeRaw {
		t.Fatalf("downscaleFramesForModel mutated its input slice")
	}
	cache := zeroRunner.frameCache()
	cache.mu.Lock()
	hits, misses, entries := cache.hits, cache.misses, len(cache.entries)
	cache.mu.Unlock()
	if hits < 2 || misses < 2 || entries != 2 {
		t.Fatalf("cache stats hits=%d misses=%d entries=%d want hits>=2 misses>=2 entries=2", hits, misses, entries)
	}

	// Oversized single entries are skipped; entry count is bounded with FIFO eviction.
	single := &scaledFrameCache{}
	single.put("big", strings.Repeat("z", scaledFrameCacheMaxEntryBytes+1))
	single.mu.Lock()
	bigEntries := len(single.entries)
	single.mu.Unlock()
	if bigEntries != 0 {
		t.Fatalf("oversized entry should be skipped, got %d entries", bigEntries)
	}
	for i := 0; i < scaledFrameCacheMaxEntries+8; i++ {
		single.put(fmt.Sprintf("k-%03d", i), "v")
	}
	single.mu.Lock()
	entryCount := len(single.entries)
	totalBytes := single.totalBytes
	_, oldestPresent := single.entries["k-000"]
	_, newestPresent := single.entries[fmt.Sprintf("k-%03d", scaledFrameCacheMaxEntries+7)]
	single.mu.Unlock()
	if entryCount > scaledFrameCacheMaxEntries || totalBytes > scaledFrameCacheMaxBytes {
		t.Fatalf("cache exceeded bounds: entries=%d bytes=%d", entryCount, totalBytes)
	}
	if oldestPresent || !newestPresent || entryCount != scaledFrameCacheMaxEntries {
		t.Fatalf("FIFO eviction mismatch: oldest=%v newest=%v entries=%d", oldestPresent, newestPresent, entryCount)
	}

	// Byte budget eviction evicts oldest entries first as well.
	tiny := &scaledFrameCache{maxBytes: 30, maxEntries: 10}
	tiny.put("a", "1234567890")
	tiny.put("b", "1234567890")
	tiny.put("c", "1234567890")
	tiny.mu.Lock()
	tinyBytes := tiny.totalBytes
	_, aPresent := tiny.entries["a"]
	_, bPresent := tiny.entries["b"]
	_, cPresent := tiny.entries["c"]
	tiny.mu.Unlock()
	if tinyBytes > 30 || aPresent || !bPresent || !cPresent {
		t.Fatalf("byte budget eviction mismatch: bytes=%d a=%v b=%v c=%v", tinyBytes, aPresent, bPresent, cPresent)
	}
}

type resizeCaptureEngine struct {
	mu         sync.Mutex
	framesByID map[int64][]string
}

func (e *resizeCaptureEngine) Evaluate(ctx context.Context, a protocol.Asset, rs protocol.RuleSet, frames []string) (map[string]float64, json.RawMessage, int, int, error) {
	e.mu.Lock()
	if e.framesByID == nil {
		e.framesByID = map[int64][]string{}
	}
	e.framesByID[a.ID] = append([]string(nil), frames...)
	e.mu.Unlock()
	return map[string]float64{"matches_brief": 85}, json.RawMessage(`{"ok":true}`), 0, 0, nil
}

func (e *resizeCaptureEngine) frames(id int64) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.framesByID[id]...)
}

func TestRunnerMobileDownscalesFramesToMaxWidthWithoutMutatingDisk(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not available")
	}
	ctx := context.Background()
	st := newTestStore(t)
	root := t.TempDir()
	if err := st.CreateSource(ctx, &protocol.Source{ID: "local-resize", Name: "local-resize", Kind: protocol.SourceKindLocal, RootPath: root}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSource(ctx, &protocol.Source{ID: "mob-resize", Name: "mob-resize", Kind: protocol.SourceKindMobile}); err != nil {
		t.Fatal(err)
	}

	widePath := filepath.Join(root, "wide.jpg")
	smallPath := filepath.Join(root, "small.jpg")
	wideBytes := resizeTestWriteJPEG(t, widePath, 640, 480)
	smallBytes := resizeTestWriteJPEG(t, smallPath, 200, 180)
	wideID, err := st.UpsertAsset(ctx, "local-resize", protocol.AssetInput{
		AssetKey: "wide.jpg", AbsPath: widePath, RelPath: "wide.jpg", Filename: "wide.jpg",
		MediaType: protocol.MediaTypeImage, Size: int64(len(wideBytes)), Fingerprint: "fp-wide",
	})
	if err != nil {
		t.Fatal(err)
	}
	smallID, err := st.UpsertAsset(ctx, "local-resize", protocol.AssetInput{
		AssetKey: "small.jpg", AbsPath: smallPath, RelPath: "small.jpg", Filename: "small.jpg",
		MediaType: protocol.MediaTypeImage, Size: int64(len(smallBytes)), Fingerprint: "fp-small",
	})
	if err != nil {
		t.Fatal(err)
	}

	videoPath := filepath.Join(t.TempDir(), "portrait.mp4")
	cmd := exec.Command("ffmpeg", "-y", "-v", "error", "-f", "lavfi", "-i", "color=c=blue:s=288x512:r=10:d=2", "-c:v", "mpeg4", "-pix_fmt", "yuv420p", videoPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate 288x512 video: %v: %s", err, out)
	}
	pv := media.NewPreviewer(t.TempDir(), 64)
	videoKey, videoFrames, _, err := pv.Frames(ctx, videoPath, 512, 4)
	if err != nil {
		t.Fatalf("preview video: %v", err)
	}
	if len(videoFrames) != 4 {
		t.Fatalf("video preview frames=%d want 4", len(videoFrames))
	}
	for i, f := range videoFrames {
		if w, h, format := resizeTestDecodeDims(t, f); format != "jpeg" || w != 288 || h != 512 {
			t.Fatalf("video frame %d=%dx%d %s want 288x512 jpeg", i, w, h, format)
		}
	}
	mobileID, err := st.UpsertAsset(ctx, "mob-resize", protocol.AssetInput{
		AssetKey: "portrait.mp4", RelPath: "DCIM/portrait.mp4", Filename: "portrait.mp4", Folder: "DCIM",
		MediaType: protocol.MediaTypeVideo, Size: 2048, Fingerprint: "fp-video",
		PreviewKey: videoKey, PreviewFrameCount: 4,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Establish baseline on-disk preview cache (512px floor for local frames).
	wideKey, wideFrames, _, err := pv.Frames(ctx, widePath, 512, 2)
	if err != nil {
		t.Fatalf("preview wide: %v", err)
	}
	if len(wideFrames) != 1 {
		t.Fatalf("wide preview frames=%d want 1", len(wideFrames))
	}
	smallKey, smallFrames, _, err := pv.Frames(ctx, smallPath, 512, 2)
	if err != nil {
		t.Fatalf("preview small: %v", err)
	}
	if len(smallFrames) != 1 {
		t.Fatalf("small preview frames=%d want 1", len(smallFrames))
	}
	wideDisk0 := filepath.Join(pv.Dir, wideKey, "0.jpg")
	smallDisk0 := filepath.Join(pv.Dir, smallKey, "0.jpg")
	videoDisk0 := filepath.Join(pv.Dir, videoKey, "0.jpg")
	wideBytesBefore, err := os.ReadFile(wideDisk0)
	if err != nil {
		t.Fatal(err)
	}
	videoBytesBefore, err := os.ReadFile(videoDisk0)
	if err != nil {
		t.Fatal(err)
	}
	if w, h := resizeTestFileDims(t, wideDisk0); w != 512 || h != 384 {
		t.Fatalf("wide disk frame=%dx%d want 512x384", w, h)
	}
	if w, h := resizeTestFileDims(t, smallDisk0); w != 200 || h != 180 {
		t.Fatalf("small disk frame=%dx%d want 200x180", w, h)
	}
	if w, h := resizeTestFileDims(t, videoDisk0); w != 288 || h != 512 {
		t.Fatalf("video disk frame=%dx%d want 288x512", w, h)
	}

	runTask := func(sourceID string, maxWidth int) *resizeCaptureEngine {
		tk, _ := createTask(t, ctx, st, sourceID, protocol.TaskStatusQueued, protocol.TaskScope{
			Concurrency: 1, FrameCount: 2, MaxWidth: maxWidth, Force: true,
		})
		eng := &resizeCaptureEngine{}
		r := NewRunner(st, NewBroker(), pv)
		r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
		if err := r.Start(ctx, tk.ID); err != nil {
			t.Fatalf("start task %s: %v", tk.ID, err)
		}
		done := waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
		if done.DoneCount == 0 || done.ErrorCount != 0 {
			t.Fatalf("task %s stats: %+v", tk.ID, done)
		}
		return eng
	}
	assertFrameDims := func(label, dataURL string, wantW, wantH int) {
		t.Helper()
		w, h, format := resizeTestDecodeDims(t, dataURL)
		if format != "jpeg" || w != wantW || h != wantH {
			t.Fatalf("%s=%dx%d %s want %dx%d jpeg", label, w, h, format, wantW, wantH)
		}
	}

	// Round 1: model inference receives max 256px frames; disk cache stays 512px floor.
	local1 := runTask("local-resize", 256)
	wideFrames1 := local1.frames(wideID)
	if len(wideFrames1) != 1 {
		t.Fatalf("wide round1 frames=%d want 1", len(wideFrames1))
	}
	assertFrameDims("wide round1 model frame", wideFrames1[0], 256, 192)
	smallFrames1 := local1.frames(smallID)
	if len(smallFrames1) != 1 || smallFrames1[0] != smallFrames[0] {
		t.Fatalf("small image should be untouched at max_width=256")
	}
	assertFrameDims("small round1 model frame", smallFrames1[0], 200, 180)

	mobile1 := runTask("mob-resize", 256)
	videoFrames1 := mobile1.frames(mobileID)
	if len(videoFrames1) != 2 {
		t.Fatalf("mobile round1 frames=%d want 2", len(videoFrames1))
	}
	assertFrameDims("mobile round1 frame 0", videoFrames1[0], 144, 256)
	assertFrameDims("mobile round1 frame 1", videoFrames1[1], 144, 256)

	wideBytesAfter, err := os.ReadFile(wideDisk0)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(wideBytesAfter, wideBytesBefore) {
		t.Fatalf("disk wide 0.jpg bytes changed after model downscale")
	}
	if w, h := resizeTestFileDims(t, wideDisk0); w != 512 || h != 384 {
		t.Fatalf("disk wide 0.jpg dims changed to %dx%d", w, h)
	}
	videoBytesAfter, err := os.ReadFile(videoDisk0)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(videoBytesAfter, videoBytesBefore) {
		t.Fatalf("disk video 0.jpg bytes changed after model downscale")
	}
	if w, h := resizeTestFileDims(t, videoDisk0); w != 288 || h != 512 {
		t.Fatalf("disk video 0.jpg dims changed to %dx%d", w, h)
	}

	// Round 2 at 512px: model receives the untouched cached frames again.
	local2 := runTask("local-resize", 512)
	wideFrames2 := local2.frames(wideID)
	if len(wideFrames2) != 1 || wideFrames2[0] != wideFrames[0] {
		t.Fatalf("wide round2 should reuse untouched 512x384 cached frame")
	}
	assertFrameDims("wide round2 model frame", wideFrames2[0], 512, 384)
	smallFrames2 := local2.frames(smallID)
	if len(smallFrames2) != 1 || smallFrames2[0] != smallFrames[0] {
		t.Fatalf("small round2 should stay unchanged at 200x180")
	}
	assertFrameDims("small round2 model frame", smallFrames2[0], 200, 180)

	mobile2 := runTask("mob-resize", 512)
	videoFrames2 := mobile2.frames(mobileID)
	if len(videoFrames2) != 2 {
		t.Fatalf("mobile round2 frames=%d want 2", len(videoFrames2))
	}
	if videoFrames2[0] != videoFrames[0] || videoFrames2[1] != videoFrames[3] {
		t.Fatalf("mobile round2 should reuse untouched 288x512 cached frames")
	}
	assertFrameDims("mobile round2 frame 0", videoFrames2[0], 288, 512)
	assertFrameDims("mobile round2 frame 1", videoFrames2[1], 288, 512)
}
