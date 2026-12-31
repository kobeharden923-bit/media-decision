package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"media-decision/internal/protocol"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func installSyntheticTranscoder(e *testEnv, calls *int32) {
	e.srv.ImageTranscoder = func(ctx context.Context, srcPath, dstPath string) error {
		atomic.AddInt32(calls, 1)
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		raw, err := os.ReadFile(srcPath)
		if err != nil {
			return err
		}
		out := append([]byte("JPEG:"), raw...)
		return os.WriteFile(dstPath, out, 0644)
	}
}

func TestLocalImageMediaTranscodesHEICToJPEGAndHonorsRaw(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	var calls int32
	installSyntheticTranscoder(e, &calls)

	root := t.TempDir()
	original := []byte("local-synthetic-heic-bytes")
	if err := os.WriteFile(filepath.Join(root, "photo.HEIC"), original, 0644); err != nil {
		t.Fatal(err)
	}
	rec := e.do("POST", "/api/v1/sources", map[string]any{
		"name": "local-heic", "kind": protocol.SourceKindLocal, "root_path": root,
	}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/scan", nil, nil)
	mustStatus(t, rec, 200)
	rec = e.do("GET", "/api/v1/assets?source_id="+src.ID+"&page_size=10", nil, nil)
	mustStatus(t, rec, 200)
	var page protocol.AssetPage
	decodeJSONBody(t, rec, &page)
	if len(page.Items) != 1 {
		t.Fatalf("assets=%d want 1", len(page.Items))
	}
	id := page.Items[0].ID

	// Default media request transcodes HEIC to original-resolution JPEG bytes.
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d/media", id), nil, nil)
	mustStatus(t, rec, 200)
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "image/jpeg") {
		t.Fatalf("transcoded local content-type=%q want image/jpeg", ct)
	}
	wantOut := append([]byte("JPEG:"), original...)
	if !bytes.Equal(rec.Body.Bytes(), wantOut) {
		t.Fatalf("transcoded local body=%q want %q", rec.Body.String(), string(wantOut))
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("transcode calls=%d want 1", calls)
	}

	// raw=1 keeps original HEIC bytes without invoking the transcoder.
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d/media?raw=1", id), nil, nil)
	mustStatus(t, rec, 200)
	if !bytes.Equal(rec.Body.Bytes(), original) {
		t.Fatalf("raw=1 local body mismatch: %q", rec.Body.String())
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("raw=1 should not transcode, calls=%d", calls)
	}
}

func TestMobileStreamMediaTranscodesHEICByExtHeaderAndMagicAndPassesThroughJPEGPNG(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	var calls int32
	installSyntheticTranscoder(e, &calls)

	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": "heic-phone", "kind": protocol.SourceKindMobile}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)
	rec = e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", protocol.MobileSyncRequest{
		SeenGeneration: 77,
		Assets: []protocol.MobileAsset{
			{AssetKey: "PHOTO.HEIC", RelPath: "DCIM/PHOTO.HEIC", Filename: "PHOTO.HEIC", MediaType: "image", Size: 100, Mtime: 1700000001, Fingerprint: "fp-heic"},
			{AssetKey: "SNIFF.BIN", RelPath: "DCIM/SNIFF.BIN", Filename: "SNIFF.BIN", MediaType: "image", Size: 100, Mtime: 1700000002, Fingerprint: "fp-sniff"},
			{AssetKey: "PLAIN.JPG", RelPath: "DCIM/PLAIN.JPG", Filename: "PLAIN.JPG", MediaType: "image", Size: 100, Mtime: 1700000003, Fingerprint: "fp-jpg"},
			{AssetKey: "SHOT.PNG", RelPath: "DCIM/SHOT.PNG", Filename: "SHOT.PNG", MediaType: "image", Size: 100, Mtime: 1700000004, Fingerprint: "fp-png"},
		},
	}, nil)
	mustStatus(t, rec, 200)
	var syncRes protocol.MobileSyncResponse
	decodeJSONBody(t, rec, &syncRes)
	heicID := syncRes.AssetMap["PHOTO.HEIC"].ID
	sniffID := syncRes.AssetMap["SNIFF.BIN"].ID
	jpgID := syncRes.AssetMap["PLAIN.JPG"].ID
	pngID := syncRes.AssetMap["SHOT.PNG"].ID
	if heicID == 0 || sniffID == 0 || jpgID == 0 || pngID == 0 {
		t.Fatalf("missing synced IDs: %+v", syncRes.AssetMap)
	}

	e.srv.registerMobileConn(src.ID)
	defer e.srv.unregisterMobileConn(src.ID)
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	streamGet := func(assetID int64, query string, contentType string, payload []byte) *httptest.ResponseRecorder {
		t.Helper()
		before := len(eventsOfType(col.snapshot(), "media.stream_request", src.ID))
		mediaCh := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			mediaCh <- e.do("GET", fmt.Sprintf("/api/v1/assets/%d/media%s", assetID, query), nil, nil)
		}()
		evs := waitForEvents(t, col, 3*time.Second, func(evs []protocol.SSEEvent) bool {
			return len(eventsOfType(evs, "media.stream_request", src.ID)) > before
		})
		list := eventsOfType(evs, "media.stream_request", src.ID)
		ev := list[len(list)-1]
		data := eventDataObject(t, ev)
		streamID, _ := data["stream_id"].(string)
		if streamID == "" {
			t.Fatalf("missing stream id in %+v", data)
		}
		pushRec := e.do("POST", fmt.Sprintf("/api/v1/mobile/%s/streams/%s", src.ID, streamID), payload, map[string]string{
			"Content-Type":            "application/octet-stream",
			"X-Stream-Status":         "200",
			"X-Stream-Content-Type":   contentType,
			"X-Stream-Content-Length": strconv.Itoa(len(payload)),
			"X-Stream-Accept-Ranges":  "bytes",
		})
		mustStatus(t, pushRec, 200)
		select {
		case mediaRec := <-mediaCh:
			return mediaRec
		case <-time.After(3 * time.Second):
			t.Fatal("media handler did not finish")
			return nil
		}
	}

	heicBytes := []byte("synthetic-heic-payload-1234567890")
	// 1) HEIC by extension + Content-Type header -> JPEG transcode.
	rec = streamGet(heicID, "", "image/heic", heicBytes)
	mustStatus(t, rec, 200)
	wantHeicJPEG := append([]byte("JPEG:"), heicBytes...)
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "image/jpeg") {
		t.Fatalf("mobile heic content-type=%q want image/jpeg", ct)
	}
	if !bytes.Equal(rec.Body.Bytes(), wantHeicJPEG) {
		t.Fatalf("mobile heic body=%q want %q", rec.Body.String(), string(wantHeicJPEG))
	}
	if rec.Header().Get("Content-Length") != strconv.Itoa(len(wantHeicJPEG)) {
		t.Fatalf("mobile heic content-length=%q want %d", rec.Header().Get("Content-Length"), len(wantHeicJPEG))
	}
	if rec.Header().Get("ETag") != `"fp-heic"` || !strings.Contains(rec.Header().Get("Cache-Control"), "max-age=300") {
		t.Fatalf("mobile heic headers wrong: %+v", rec.Header())
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("transcode calls=%d want 1 after header/ext heic", calls)
	}

	// 2) HEIC by magic sniff even when extension/content-type look generic.
	magicPayload := append([]byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c'}, []byte("-sniffed-heic-body")...)
	rec = streamGet(sniffID, "", "application/octet-stream", magicPayload)
	mustStatus(t, rec, 200)
	wantMagicJPEG := append([]byte("JPEG:"), magicPayload...)
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "image/jpeg") {
		t.Fatalf("magic sniff content-type=%q want image/jpeg", ct)
	}
	if !bytes.Equal(rec.Body.Bytes(), wantMagicJPEG) {
		t.Fatalf("magic sniff body mismatch: len=%d", rec.Body.Len())
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("transcode calls=%d want 2 after magic sniff", calls)
	}

	// 3) raw=1 returns original HEIC bytes/content-type without transcode.
	rec = streamGet(heicID, "?raw=1", "image/heic", heicBytes)
	mustStatus(t, rec, 200)
	if !strings.Contains(rec.Header().Get("Content-Type"), "image/heic") || !bytes.Equal(rec.Body.Bytes(), heicBytes) {
		t.Fatalf("raw=1 mobile response wrong ct=%q len=%d", rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("raw=1 should not transcode, calls=%d", calls)
	}

	// 4) Plain JPEG and PNG pass through unchanged with zero transcoding.
	jpgBytes := []byte("plain-jpeg-bytes")
	rec = streamGet(jpgID, "", "image/jpeg", jpgBytes)
	mustStatus(t, rec, 200)
	if !strings.Contains(rec.Header().Get("Content-Type"), "image/jpeg") || !bytes.Equal(rec.Body.Bytes(), jpgBytes) {
		t.Fatalf("jpeg passthrough wrong: ct=%q len=%d", rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	pngBytes := []byte("plain-png-bytes")
	rec = streamGet(pngID, "", "image/png", pngBytes)
	mustStatus(t, rec, 200)
	if !strings.Contains(rec.Header().Get("Content-Type"), "image/png") || !bytes.Equal(rec.Body.Bytes(), pngBytes) {
		t.Fatalf("png passthrough wrong: ct=%q len=%d", rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("jpeg/png should not transcode, calls=%d", calls)
	}

	// 5) Transcoder failure falls back to original bytes instead of an empty response.
	e.srv.ImageTranscoder = func(ctx context.Context, srcPath, dstPath string) error {
		return errors.New("synthetic transcode failure")
	}
	rec = streamGet(heicID, "", "image/heic", heicBytes)
	mustStatus(t, rec, 200)
	if !bytes.Equal(rec.Body.Bytes(), heicBytes) {
		t.Fatalf("transcode failure fallback body mismatch: %q", rec.Body.String())
	}
}
