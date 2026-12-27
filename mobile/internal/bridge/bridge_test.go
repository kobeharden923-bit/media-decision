package bridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"media-decision-mobile/ui"
	mp "media-decision/mobileapi/protocol"
	"media-decision/mobileapi/testhub"

	"github.com/egoist/mygo"
	"github.com/skip2/go-qrcode"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type recordedRequest struct {
	Method      string
	Path        string
	RawQuery    string
	Auth        string
	ContentType string
	Body        []byte
}

// handlerTransport is a custom RoundTripper that invokes the real Phase 1
// http.Handler in-process with no loopback port. Responses stream through an
// io.Pipe so SSE works while the handler is still running.
type handlerTransport struct {
	handler http.Handler

	mu       sync.Mutex
	requests []recordedRequest
}

func (t *handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var bodyBytes []byte
	if req.Body != nil {
		var err error
		bodyBytes, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	rec := recordedRequest{
		Method:      req.Method,
		Path:        req.URL.Path,
		RawQuery:    req.URL.RawQuery,
		Auth:        req.Header.Get("Authorization"),
		ContentType: req.Header.Get("Content-Type"),
		Body:        append([]byte(nil), bodyBytes...),
	}
	t.mu.Lock()
	t.requests = append(t.requests, rec)
	t.mu.Unlock()

	pr, pw := io.Pipe()
	sw := &streamResponseWriter{
		header:      make(http.Header),
		body:        pw,
		headerReady: make(chan struct{}),
	}
	reqClone := req.Clone(req.Context())
	if len(bodyBytes) == 0 {
		reqClone.Body = http.NoBody
		reqClone.ContentLength = 0
	} else {
		reqClone.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		reqClone.ContentLength = int64(len(bodyBytes))
	}
	reqClone.RequestURI = req.URL.RequestURI()
	reqClone.RemoteAddr = "127.0.0.1:12345"
	if reqClone.URL.Host == "" {
		reqClone.URL.Host = "hub.test"
	}
	reqClone.URL.Scheme = "http"
	reqClone.Host = reqClone.URL.Host

	go func() {
		defer func() {
			if r := recover(); r != nil {
				sw.ensureHeader(http.StatusInternalServerError)
				_ = pw.CloseWithError(fmt.Errorf("handler panic: %v", r))
				return
			}
			sw.finish()
		}()
		t.handler.ServeHTTP(sw, reqClone)
	}()

	select {
	case <-sw.headerReady:
	case <-req.Context().Done():
		_ = pw.CloseWithError(req.Context().Err())
		return nil, req.Context().Err()
	case <-time.After(30 * time.Second):
		_ = pw.CloseWithError(errors.New("handler timed out before headers"))
		return nil, errors.New("handler timed out before headers")
	}
	status := sw.snapshotStatus()
	hdr := sw.snapshotHeader()
	if hdr.Get("Content-Type") == "" && status != http.StatusNoContent {
		hdr.Set("Content-Type", "application/json")
	}
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:        hdr,
		Body:          pr,
		ContentLength: -1,
		Request:       req,
	}, nil
}

func (t *handlerTransport) recorded() []recordedRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]recordedRequest, len(t.requests))
	copy(out, t.requests)
	return out
}

func (t *handlerTransport) lastRequestFor(method, path string) (recordedRequest, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.requests) - 1; i >= 0; i-- {
		if t.requests[i].Method == method && t.requests[i].Path == path {
			return t.requests[i], true
		}
	}
	return recordedRequest{}, false
}

type streamResponseWriter struct {
	mu          sync.Mutex
	header      http.Header
	status      int
	wroteHeader bool
	body        *io.PipeWriter
	headerReady chan struct{}
	closed      bool
}

func (w *streamResponseWriter) Header() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.header
}

func (w *streamResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
		close(w.headerReady)
	}
	w.mu.Unlock()
}

func (w *streamResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
		close(w.headerReady)
	}
	w.mu.Unlock()
	return w.body.Write(p)
}

func (w *streamResponseWriter) Flush() {}

func (w *streamResponseWriter) ensureHeader(code int) {
	w.mu.Lock()
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
		close(w.headerReady)
	}
	w.mu.Unlock()
}

func (w *streamResponseWriter) finish() {
	w.ensureHeader(http.StatusOK)
	w.mu.Lock()
	closed := w.closed
	w.closed = true
	w.mu.Unlock()
	if !closed {
		_ = w.body.Close()
	}
}

func (w *streamResponseWriter) snapshotStatus() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func (w *streamResponseWriter) snapshotHeader() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make(http.Header, len(w.header))
	for k, vals := range w.header {
		out[k] = append([]string(nil), vals...)
	}
	return out
}

// decisionRT mocks the D1 decision endpoint used by the Phase 1 runner.
func decisionRT(t *testing.T) http.RoundTripper {
	t.Helper()
	return rtFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/decisions"):
			var req struct {
				Questions map[string]struct {
					Type string `json:"type"`
				} `json:"questions"`
			}
			_ = json.Unmarshal(body, &req)
			answers := map[string]any{}
			for name, q := range req.Questions {
				switch {
				case name == "matches_brief":
					answers[name] = map[string]any{"noul": 0.92}
				case name == "moire_or_reflection" || name == "watermark_or_crop":
					answers[name] = map[string]any{"noul": 0.05}
				case strings.HasPrefix(name, "is_"):
					answers[name] = map[string]any{"noul": 0.02}
				case q.Type == "score":
					answers[name] = map[string]any{"score": 3}
				default:
					answers[name] = map[string]any{"noul": 0.85}
				}
			}
			data, _ := json.Marshal(map[string]any{
				"answers": answers,
				"usage":   map[string]any{"output_tokens": 3},
			})
			return jsonHTTPResponse(200, data), nil
		case strings.HasPrefix(r.URL.Path, "/v1/chat/completions"):
			return jsonHTTPResponse(200, []byte(`{"choices":[{"message":{"content":"ok"}}]}`)), nil
		default:
			return jsonHTTPResponse(200, []byte(`{"ok":true}`)), nil
		}
	})
}

func jsonHTTPResponse(code int, body []byte) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode: code,
		Status:     fmt.Sprintf("%d %s", code, http.StatusText(code)),
		Header:     h,
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func callHub(t *testing.T, h http.Handler, method, path string, body any, token string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	switch v := body.(type) {
	case nil:
	case string:
		rdr = strings.NewReader(v)
	case []byte:
		rdr = bytes.NewReader(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, "http://hub.test"+path, rdr)
	req.RemoteAddr = "127.0.0.1:12345"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

type harness struct {
	b          *Bridge
	lib        *MockPhotoLibrary
	ht         *handlerTransport
	env        *testhub.Env
	store      *ConfigStore
	proxy      *HubProxy
	handler    http.Handler
	previewDir string
}

func newHarness(t *testing.T, cfg Config, assets []NativeAsset, wrap func(*handlerTransport) http.RoundTripper) *harness {
	t.Helper()
	previewDir := t.TempDir()
	env, err := testhub.New(testhub.Options{
		AuthToken:              "secret-token",
		PreviewDir:             previewDir,
		Transport:              decisionRT(t),
		RequireAuthOnLocalhost: true,
	})
	if err != nil {
		t.Fatalf("testhub.New: %v", err)
	}
	t.Cleanup(func() { _ = env.Close() })
	ht := &handlerTransport{handler: env.Handler}
	var rt http.RoundTripper = ht
	if wrap != nil {
		rt = wrap(ht)
	}
	store, err := NewConfigStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewConfigStore: %v", err)
	}
	cfg.HubURL = "http://hub.test"
	if cfg.AuthToken == "" {
		cfg.AuthToken = "secret-token"
	}
	if cfg.DeviceName == "" || cfg.DeviceName == defaultDevice {
		cfg.DeviceName = "测试手机"
	}
	if err := store.Set(cfg); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	lib := NewMockPhotoLibrary(assets...)
	b := NewBridge(store, lib)
	b.SetHTTPTransport(rt)
	proxy := NewHubProxy(b, ui.StaticFS())
	return &harness{b: b, lib: lib, ht: ht, env: env, store: store, proxy: proxy, handler: proxy, previewDir: previewDir}
}

func newSharedTestHub(t *testing.T) (*testhub.Env, *handlerTransport) {
	t.Helper()
	env, err := testhub.New(testhub.Options{
		AuthToken:              "secret-token",
		PreviewDir:             t.TempDir(),
		Transport:              decisionRT(t),
		RequireAuthOnLocalhost: true,
	})
	if err != nil {
		t.Fatalf("testhub.New: %v", err)
	}
	t.Cleanup(func() { _ = env.Close() })
	return env, &handlerTransport{handler: env.Handler}
}

func newHarnessWithLib(t *testing.T, env *testhub.Env, ht *handlerTransport, cfg Config, lib *MockPhotoLibrary, rt http.RoundTripper) *harness {
	t.Helper()
	if lib == nil {
		lib = NewMockPhotoLibrary()
	}
	store, err := NewConfigStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewConfigStore: %v", err)
	}
	cfg.HubURL = "http://hub.test"
	if cfg.AuthToken == "" {
		cfg.AuthToken = "secret-token"
	}
	if err := store.Set(cfg); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	b := NewBridge(store, lib)
	if rt == nil {
		rt = ht
	}
	b.SetHTTPTransport(rt)
	proxy := NewHubProxy(b, ui.StaticFS())
	return &harness{b: b, lib: lib, ht: ht, env: env, store: store, proxy: proxy, handler: proxy}
}

func newHarnessWithHub(t *testing.T, env *testhub.Env, ht *handlerTransport, cfg Config, assets []NativeAsset, rt http.RoundTripper) *harness {
	t.Helper()
	return newHarnessWithLib(t, env, ht, cfg, NewMockPhotoLibrary(assets...), rt)
}

func TestConfigPersistenceAndAtomicUpdate(t *testing.T) {
	dir := t.TempDir()
	st, err := NewConfigStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	def := st.Get()
	if def.DeviceName == "" || def.DefaultSinceDays != 7 || def.MaxWidth != 512 || def.FrameCount != 2 {
		t.Fatalf("unexpected defaults: %+v", def)
	}
	err = st.Update(func(c *Config) error {
		c.HubURL = "http://192.168.1.10:8787"
		c.AuthToken = "pair-token-123"
		c.DeviceName = "我的 iPhone"
		c.SourceID = "source-abc"
		c.LastSyncAt = "2026-01-02T03:04:05Z"
		c.MaxWidth = 640
		c.FrameCount = 3
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := NewConfigStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := reopened.Get()
	if got.HubURL != "http://192.168.1.10:8787" || got.AuthToken != "pair-token-123" ||
		got.DeviceName != "我的 iPhone" || got.SourceID != "source-abc" ||
		got.LastSyncAt != "2026-01-02T03:04:05Z" || got.MaxWidth != 640 || got.FrameCount != 3 {
		t.Fatalf("persisted config mismatch: %+v", got)
	}
	if err := reopened.Update(func(c *Config) error {
		c.HubURL = "http://should-not-stick"
		return errors.New("boom")
	}); err == nil {
		t.Fatal("expected update error")
	}
	if reopened.Get().HubURL != "http://192.168.1.10:8787" {
		t.Fatalf("failed update mutated config: %+v", reopened.Get())
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = reopened.Update(func(c *Config) error {
				c.DefaultSinceDays = 7
				return nil
			})
		}()
	}
	wg.Wait()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") || strings.Contains(e.Name(), ".mobile_config-") {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}
}

func TestTestHubAndSourceCreateReuse(t *testing.T) {
	h := newHarness(t, DefaultConfig(), nil, nil)
	ctx := context.Background()

	res, err := h.b.TestHub(ctx, nil)
	if err != nil {
		t.Fatalf("TestHub: %v", err)
	}
	if !res.OK || res.HubURL != "http://hub.test" || res.SourcesCount != 0 || res.Version != "1.0.0" {
		t.Fatalf("unexpected TestHub result: %+v", res)
	}

	wrong := "wrong-token"
	if _, err := h.b.TestHub(ctx, &ConfigPatch{AuthToken: &wrong}); err == nil {
		t.Fatal("TestHub with wrong token should fail")
	}
	if h.b.Config().AuthToken != "secret-token" {
		t.Fatal("TestHub patch must not persist")
	}

	// First sync creates the mobile source and persists SourceID.
	st, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)})
	if err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if st.Phase != "done" || st.Scanned != 0 {
		t.Fatalf("unexpected sync status: %+v", st)
	}
	srcID := h.b.Config().SourceID
	if srcID == "" {
		t.Fatal("SourceID was not persisted")
	}
	listSources := func() []mp.Source {
		rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/sources", nil, "secret-token")
		if rec.Code != 200 {
			t.Fatalf("list sources status=%d body=%s", rec.Code, rec.Body.String())
		}
		var sources []mp.Source
		if err := json.Unmarshal(rec.Body.Bytes(), &sources); err != nil {
			t.Fatal(err)
		}
		return sources
	}
	sources := listSources()
	if len(sources) != 1 || sources[0].ID != srcID || sources[0].Kind != mp.SourceKindMobile || sources[0].Name != "测试手机" {
		t.Fatalf("unexpected sources: %+v", sources)
	}

	// Second sync reuses the same source.
	if _, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	sources = listSources()
	if len(sources) != 1 || sources[0].ID != srcID {
		t.Fatalf("source was recreated instead of reused: %+v", sources)
	}
}

func intPtr(v int) *int { return &v }

func parseSyncRequests(ht *handlerTransport) []struct {
	Complete       bool             `json:"complete"`
	SeenGeneration int64            `json:"seen_generation"`
	Assets         []mp.MobileAsset `json:"assets"`
} {
	var out []struct {
		Complete       bool             `json:"complete"`
		SeenGeneration int64            `json:"seen_generation"`
		Assets         []mp.MobileAsset `json:"assets"`
	}
	for _, r := range ht.recorded() {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/sync") {
			var x struct {
				Complete       bool             `json:"complete"`
				SeenGeneration int64            `json:"seen_generation"`
				Assets         []mp.MobileAsset `json:"assets"`
			}
			if json.Unmarshal(r.Body, &x) == nil {
				out = append(out, x)
			}
		}
	}
	return out
}

func TestIncrementalSyncNeverSendsCompleteAndFullSyncMarksMissing(t *testing.T) {
	now := time.Now().Unix()
	oldAsset := NativeAsset{LocalID: "old-1", Filename: "old.jpg", AlbumName: "Camera", MediaType: mp.MediaTypeImage, Size: 100, TakenAt: now - 30*86400}
	recentAsset := NativeAsset{LocalID: "recent-1", Filename: "recent.jpg", AlbumName: "Camera", MediaType: mp.MediaTypeImage, Size: 200, TakenAt: now - 3600}
	h := newHarness(t, DefaultConfig(), []NativeAsset{oldAsset, recentAsset}, nil)
	ctx := context.Background()

	// Full sync: two assets in one batch, complete=true.
	st, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)})
	if err != nil {
		t.Fatalf("full sync: %v", err)
	}
	if st.Phase != "done" || st.Scanned != 2 {
		t.Fatalf("full sync status: %+v", st)
	}
	reqs := parseSyncRequests(h.ht)
	if len(reqs) != 1 || !reqs[0].Complete || len(reqs[0].Assets) != 2 {
		t.Fatalf("full sync request mismatch: %+v", reqs)
	}

	// Incremental sync (7 days): old asset is not scanned and complete must be false.
	recentAsset2 := NativeAsset{LocalID: "recent-2", Filename: "recent2.jpg", AlbumName: "Camera", MediaType: mp.MediaTypeImage, Size: 300, TakenAt: now - 120}
	h.lib.AddAsset(recentAsset2)
	before := len(parseSyncRequests(h.ht))
	st, err = h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(7)})
	if err != nil {
		t.Fatalf("incremental sync: %v", err)
	}
	if st.Phase != "done" || st.Scanned != 2 {
		t.Fatalf("incremental status: %+v", st)
	}
	reqs = parseSyncRequests(h.ht)
	if len(reqs) != before+1 {
		t.Fatalf("expected one more sync request, got %d", len(reqs)-before)
	}
	inc := reqs[len(reqs)-1]
	if inc.Complete {
		t.Fatal("incremental sync must never send complete=true")
	}
	if len(inc.Assets) != 2 {
		t.Fatalf("incremental assets=%d want 2", len(inc.Assets))
	}
	for _, a := range inc.Assets {
		if a.AssetKey == oldAsset.LocalID {
			t.Fatal("old asset should be filtered out by since_days=7")
		}
	}
	srcID := h.b.Config().SourceID
	// Old asset must still be active, not marked missing.
	rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&state=missing&page_size=100", nil, "secret-token")
	if rec.Code != 200 {
		t.Fatalf("missing query: %s", rec.Body.String())
	}
	var missingPage mp.AssetPage
	_ = json.Unmarshal(rec.Body.Bytes(), &missingPage)
	if missingPage.Total != 0 {
		t.Fatalf("incremental sync marked %d assets missing", missingPage.Total)
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&state=active&page_size=100", nil, "secret-token")
	var activePage mp.AssetPage
	_ = json.Unmarshal(rec.Body.Bytes(), &activePage)
	if activePage.Total != 3 {
		t.Fatalf("active assets=%d want 3", activePage.Total)
	}

	// Full sync after deleting recent-2 from the phone marks it missing.
	h.lib.RemoveAsset("recent-2")
	st, err = h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)})
	if err != nil {
		t.Fatalf("full resync: %v", err)
	}
	if st.Phase != "done" {
		t.Fatalf("resync status: %+v", st)
	}
	reqs = parseSyncRequests(h.ht)
	last := reqs[len(reqs)-1]
	if !last.Complete {
		t.Fatal("full sync must send complete=true")
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&state=missing&page_size=100", nil, "secret-token")
	missingPage = mp.AssetPage{}
	_ = json.Unmarshal(rec.Body.Bytes(), &missingPage)
	if missingPage.Total != 1 || len(missingPage.Items) != 1 || missingPage.Items[0].Filename != "recent2.jpg" {
		t.Fatalf("expected recent2.jpg missing, got %+v", missingPage)
	}
}

func TestSecondSyncSkipsAlreadyUploadedFrames(t *testing.T) {
	now := time.Now().Unix()
	img := NativeAsset{LocalID: "img-1", Filename: "IMG_1.JPG", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 111, TakenAt: now - 50}
	vid := NativeAsset{LocalID: "vid-1", Filename: "VID_1.MOV", AlbumName: "DCIM", MediaType: mp.MediaTypeVideo, Size: 222, TakenAt: now - 100, Duration: 8.5}
	cfg := DefaultConfig()
	cfg.MaxWidth = 512
	cfg.FrameCount = 4
	h := newHarness(t, cfg, []NativeAsset{img, vid}, nil)
	putRec := callHub(t, h.env.Handler, http.MethodPut, "/api/v1/settings", map[string]any{"frame_count": 4, "max_width": 512}, "secret-token")
	if putRec.Code != 200 {
		t.Fatalf("put hub settings: code=%d body=%s", putRec.Code, putRec.Body.String())
	}
	ctx := context.Background()

	st, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)})
	if err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if st.Phase != "done" || st.Scanned != 2 || st.MissingFramesTotal != 2 || st.UploadedFrames != 5 || st.Failed != 0 {
		t.Fatalf("first sync status: %+v", st)
	}
	if h.lib.GetFramesCalls() != 2 || h.lib.GetFramesCallsFor("img-1") != 1 || h.lib.GetFramesCallsFor("vid-1") != 1 {
		t.Fatalf("GetFrames calls: total=%d img=%d vid=%d",
			h.lib.GetFramesCalls(), h.lib.GetFramesCallsFor("img-1"), h.lib.GetFramesCallsFor("vid-1"))
	}
	for _, req := range h.lib.FramesRequests() {
		if req.MaxWidth != 512 {
			t.Fatalf("GetFrames MaxWidth=%d want 512", req.MaxWidth)
		}
		if req.LocalID == "img-1" && req.Count != 1 {
			t.Fatalf("image Count=%d want 1", req.Count)
		}
		if req.LocalID == "vid-1" && req.Count != 4 {
			t.Fatalf("video Count=%d want 4", req.Count)
		}
	}
	srcID := h.b.Config().SourceID
	rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&state=active&page_size=100", nil, "secret-token")
	var page mp.AssetPage
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if len(page.Items) != 2 {
		t.Fatalf("active assets=%d want 2", len(page.Items))
	}
	for _, a := range page.Items {
		if a.AssetKey == "vid-1" {
			if a.PreviewKey == "" || a.PreviewFrameCount != 4 || a.Duration != 8.5 {
				t.Fatalf("video preview fields wrong: %+v", a)
			}
		}
	}

	// Second sync: server must see preview fields from local state and no
	// GetFrames calls should happen.
	st, err = h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)})
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if st.Phase != "done" || st.UploadedFrames != 0 || st.MissingFramesTotal != 0 || st.Failed != 0 {
		t.Fatalf("second sync status: %+v", st)
	}
	if h.lib.GetFramesCalls() != 2 {
		t.Fatalf("GetFrames calls increased on second sync: %d", h.lib.GetFramesCalls())
	}
	reqs := parseSyncRequests(h.ht)
	last := reqs[len(reqs)-1]
	if len(last.Assets) != 2 {
		t.Fatalf("second sync assets=%d", len(last.Assets))
	}
	for _, a := range last.Assets {
		if a.PreviewKey == "" || a.PreviewFrameCount == 0 {
			t.Fatalf("second sync should include cached preview fields: %+v", a)
		}
	}
}

func waitTask(t *testing.T, h http.Handler, id, token string) mp.ScreeningTask {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		rec := callHub(t, h, http.MethodGet, "/api/v1/tasks/"+id, nil, token)
		if rec.Code == 200 {
			var tk mp.ScreeningTask
			if json.Unmarshal(rec.Body.Bytes(), &tk) == nil && tk.Status == mp.TaskStatusDone {
				return tk
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	rec := callHub(t, h, http.MethodGet, "/api/v1/tasks/"+id, nil, token)
	t.Fatalf("task %s did not finish: %s", id, rec.Body.String())
	return mp.ScreeningTask{}
}

func TestEndToEndMobileToD1ToTrashAck(t *testing.T) {
	now := time.Now().Unix()
	const assetCount = 205
	assets := make([]NativeAsset, 0, assetCount)
	for i := 0; i < assetCount; i++ {
		id := fmt.Sprintf("asset-%03d", i)
		assets = append(assets, NativeAsset{
			LocalID:   id,
			Filename:  id + ".JPG",
			AlbumName: "DCIM",
			MediaType: mp.MediaTypeImage,
			Size:      int64(1000 + i),
			TakenAt:   now - int64(i)*60,
			Width:     4032,
			Height:    3024,
		})
	}
	h := newHarness(t, DefaultConfig(), assets, nil)
	ctx := context.Background()

	// 1) Sync metadata in two batches + upload 512px frames.
	st, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if st.Phase != "done" || st.Scanned != assetCount || st.UploadedFrames != assetCount || st.Failed != 0 {
		t.Fatalf("sync status: %+v", st)
	}
	syncReqs := parseSyncRequests(h.ht)
	if len(syncReqs) != 2 || len(syncReqs[0].Assets) != 200 || len(syncReqs[1].Assets) != 5 {
		t.Fatalf("sync batching wrong: %d batches", len(syncReqs))
	}
	if syncReqs[0].Complete || !syncReqs[1].Complete {
		t.Fatalf("complete flags wrong: first=%v last=%v", syncReqs[0].Complete, syncReqs[1].Complete)
	}
	if syncReqs[0].SeenGeneration == 0 || syncReqs[0].SeenGeneration != syncReqs[1].SeenGeneration {
		t.Fatalf("sync generations differ: %d vs %d", syncReqs[0].SeenGeneration, syncReqs[1].SeenGeneration)
	}
	if h.lib.GetFramesCalls() != assetCount {
		t.Fatalf("GetFrames calls=%d want %d", h.lib.GetFramesCalls(), assetCount)
	}
	srcID := h.b.Config().SourceID

	// 2) Run a real Hub screening task with the mock D1 endpoint.
	rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/rulesets", nil, "secret-token")
	if rec.Code != 200 {
		t.Fatalf("rulesets: %s", rec.Body.String())
	}
	var rulesets []mp.RuleSet
	_ = json.Unmarshal(rec.Body.Bytes(), &rulesets)
	if len(rulesets) != 1 || rulesets[0].ID != "builtin-phone-screenshot" || !rulesets[0].IsBuiltin {
		t.Fatalf("expected only builtin-phone-screenshot template, got %+v", rulesets)
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, "/api/v1/active-rule", nil, "secret-token")
	if rec.Code != 200 {
		t.Fatalf("active rule: %s", rec.Body.String())
	}
	var activeRS mp.RuleSet
	_ = json.Unmarshal(rec.Body.Bytes(), &activeRS)
	ruleSetID := activeRS.ID
	if ruleSetID == "" {
		t.Fatal("active rule missing")
	}
	rec = callHub(t, h.env.Handler, http.MethodPost, "/api/v1/tasks", map[string]any{
		"source_id":   srcID,
		"rule_set_id": ruleSetID,
		"scope":       map[string]any{"concurrency": 4},
	}, "secret-token")
	if rec.Code != 201 {
		t.Fatalf("create task status=%d body=%s", rec.Code, rec.Body.String())
	}
	var tk mp.ScreeningTask
	_ = json.Unmarshal(rec.Body.Bytes(), &tk)
	done := waitTask(t, h.env.Handler, tk.ID, "secret-token")
	if done.TotalCount != assetCount || done.DoneCount != assetCount || done.ErrorCount != 0 {
		t.Fatalf("task stats: %+v", done)
	}

	rec = callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&state=active&page_size=500", nil, "secret-token")
	if rec.Code != 200 {
		t.Fatalf("assets: %s", rec.Body.String())
	}
	var page mp.AssetPage
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if len(page.Items) != assetCount {
		t.Fatalf("active assets=%d want %d", len(page.Items), assetCount)
	}
	assetIDByKey := map[string]int64{}
	items := make([]map[string]any, 0, len(page.Items))
	for _, a := range page.Items {
		assetIDByKey[a.AssetKey] = a.ID
		items = append(items, map[string]any{"asset_id": a.ID, "reason": "e2e_cleanup"})
	}

	// 3) Queue all 205 assets as pending delete intents.
	rec = callHub(t, h.env.Handler, http.MethodPost, "/api/v1/sources/"+srcID+"/delete-intents", map[string]any{"items": items}, "secret-token")
	if rec.Code != 201 {
		t.Fatalf("create intents status=%d body=%s", rec.Code, rec.Body.String())
	}
	var intentRes struct {
		Created int `json:"created"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &intentRes)
	if intentRes.Created != assetCount {
		t.Fatalf("created intents=%d want %d", intentRes.Created, assetCount)
	}

	// 4) Simulate one failure and one user cancellation inside the native layer.
	h.lib.SetTrashOutcome("asset-000", TrashStatusFailed, "simulated failure")
	h.lib.SetTrashOutcome("asset-001", TrashStatusCancelled, "user cancelled")
	execRes, err := h.b.ExecutePendingDeletes(ctx)
	if err != nil {
		t.Fatalf("ExecutePendingDeletes: %v", err)
	}
	if execRes.Requested != assetCount || execRes.Confirmed != assetCount-2 || execRes.Cancelled != 1 || execRes.Failed != 1 {
		t.Fatalf("unexpected execution result: %+v", execRes)
	}
	if len(execRes.Errors) != 1 || !strings.Contains(execRes.Errors[0], "asset-000") {
		t.Fatalf("unexpected errors: %+v", execRes.Errors)
	}
	trashCalls := h.lib.TrashCalls()
	if len(trashCalls) != 2 || len(trashCalls[0]) != 200 || len(trashCalls[1]) != 5 {
		sizes := make([]int, 0, len(trashCalls))
		for _, c := range trashCalls {
			sizes = append(sizes, len(c))
		}
		t.Fatalf("trash batch sizes=%v want [200 5]", sizes)
	}
	for _, batch := range trashCalls {
		if len(batch) > 200 {
			t.Fatalf("trash batch exceeded 200: %d", len(batch))
		}
	}

	// 5) Verify Hub state after ack.
	rec = callHub(t, h.env.Handler, http.MethodGet, "/api/v1/mobile/"+srcID+"/delete-intents?state=pending", nil, "secret-token")
	var pending []mp.DeleteIntent
	_ = json.Unmarshal(rec.Body.Bytes(), &pending)
	if len(pending) != 1 || pending[0].AssetKey != "asset-001" {
		t.Fatalf("cancelled intent must stay pending, got %+v", pending)
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, "/api/v1/mobile/"+srcID+"/delete-intents?state=failed", nil, "secret-token")
	var failed []mp.DeleteIntent
	_ = json.Unmarshal(rec.Body.Bytes(), &failed)
	if len(failed) != 1 || failed[0].AssetKey != "asset-000" {
		t.Fatalf("failed intent mismatch: %+v", failed)
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, "/api/v1/mobile/"+srcID+"/delete-intents?state=confirmed_deleted", nil, "secret-token")
	var confirmed []mp.DeleteIntent
	_ = json.Unmarshal(rec.Body.Bytes(), &confirmed)
	if len(confirmed) != assetCount-2 {
		t.Fatalf("confirmed intents=%d want %d", len(confirmed), assetCount-2)
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, fmt.Sprintf("/api/v1/assets/%d", assetIDByKey["asset-010"]), nil, "secret-token")
	var deletedAsset mp.Asset
	_ = json.Unmarshal(rec.Body.Bytes(), &deletedAsset)
	if deletedAsset.State != mp.AssetStateDeleted {
		t.Fatalf("confirmed asset state=%q want deleted", deletedAsset.State)
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, fmt.Sprintf("/api/v1/assets/%d", assetIDByKey["asset-000"]), nil, "secret-token")
	var failedAsset mp.Asset
	_ = json.Unmarshal(rec.Body.Bytes(), &failedAsset)
	if failedAsset.State != mp.AssetStateActive {
		t.Fatalf("failed asset state=%q want active", failedAsset.State)
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&state=active&page_size=100", nil, "secret-token")
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if page.Total != 2 {
		t.Fatalf("remaining active assets=%d want 2", page.Total)
	}
}

type bufferResponseWriter struct {
	mu     sync.Mutex
	header http.Header
	status int
	buf    bytes.Buffer
}

func newBufferResponseWriter() *bufferResponseWriter {
	return &bufferResponseWriter{header: make(http.Header)}
}

func (w *bufferResponseWriter) Header() http.Header { return w.header }
func (w *bufferResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	if w.status == 0 {
		w.status = code
	}
	w.mu.Unlock()
}
func (w *bufferResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.buf.Write(p)
}
func (w *bufferResponseWriter) Flush() {}
func (w *bufferResponseWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}
func (w *bufferResponseWriter) Status() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.status
}

func TestHubProxyRoutesAuthSSEAndStatic(t *testing.T) {
	h := newHarness(t, DefaultConfig(), nil, nil)
	proxy := h.proxy

	// GET /_mobile/status is sanitized and includes sync/pending fields.
	req := httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/status", nil)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status code=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "secret-token") {
		t.Fatalf("status leaked auth token: %s", rec.Body.String())
	}
	var status StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if !status.Configured || status.HubURL != "http://hub.test" || !status.AuthTokenSet || status.AuthTokenMasked == "" ||
		status.DeviceName != "测试手机" || status.MaxWidth != 512 || status.FrameCount != 2 ||
		status.Sync.Phase != "idle" || status.PendingDeletesCount != 0 {
		t.Fatalf("unexpected status payload: %+v", status)
	}

	// PUT /_mobile/config updates fields, preserving the existing token.
	req = httptest.NewRequest(http.MethodPut, "http://mobile.local/_mobile/config", strings.NewReader(`{"device_name":"新手机","max_width":640}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("config code=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.DeviceName != "新手机" || status.MaxWidth != 640 || h.b.Config().AuthToken != "secret-token" {
		t.Fatalf("config update mismatch: %+v cfg=%+v", status, h.b.Config())
	}

	// POST /_mobile/test-hub.
	req = httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/test-hub", nil)
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("test-hub code=%d body=%s", rec.Code, rec.Body.String())
	}
	var testRes TestHubResult
	_ = json.Unmarshal(rec.Body.Bytes(), &testRes)
	if !testRes.OK || testRes.HubURL != "http://hub.test" {
		t.Fatalf("test-hub result: %+v", testRes)
	}

	// Proxy /api/v1/* injects Bearer token even when the caller sends none.
	req = httptest.NewRequest(http.MethodGet, "http://mobile.local/api/v1/sources", nil)
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("proxy sources code=%d body=%s", rec.Code, rec.Body.String())
	}
	if got, ok := h.ht.lastRequestFor(http.MethodGet, "/api/v1/sources"); !ok || got.Auth != "Bearer secret-token" {
		t.Fatalf("proxy did not inject bearer token: %+v ok=%v", got, ok)
	}

	// Wrong token surfaces 401 from the real Hub.
	h.store.Update(func(c *Config) error { c.AuthToken = "wrong"; return nil })
	req = httptest.NewRequest(http.MethodGet, "http://mobile.local/api/v1/sources", nil)
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("wrong token status=%d body=%s", rec.Code, rec.Body.String())
	}
	h.store.Update(func(c *Config) error { c.AuthToken = "secret-token"; return nil })

	// Static standalone mobile UI (decoupled from desktop console).
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/", "bottom-nav"},
		{"/styles.css", ".media-grid"},
		{"/app.js", "scanQrFrame"},
	} {
		req = httptest.NewRequest(http.MethodGet, "http://mobile.local"+tc.path, nil)
		rec = httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("static %s code=%d body=%q", tc.path, rec.Code, rec.Body.String())
		}
	}
	// Desktop web console routes should not exist inside mobile UI.
	req = httptest.NewRequest(http.MethodGet, "http://mobile.local/js/main.js", nil)
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("desktop main.js should not be embedded in mobile UI, got %d", rec.Code)
	}

	// Create a mobile source for SSE/delete tests via sync.
	if _, err := h.b.SyncNow(context.Background(), SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("sync for source: %v", err)
	}
	srcID := h.b.Config().SourceID

	// GET /_mobile/deletes/pending.
	req = httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/deletes/pending", nil)
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("pending code=%d body=%s", rec.Code, rec.Body.String())
	}
	var pending PendingDeletes
	_ = json.Unmarshal(rec.Body.Bytes(), &pending)
	if pending.Count != 0 || len(pending.Intents) != 0 {
		t.Fatalf("unexpected pending: %+v", pending)
	}

	// SSE /api/v1/events streams incrementally through the proxy.
	sseCtx, cancel := context.WithCancel(context.Background())
	sseReq := httptest.NewRequest(http.MethodGet, "http://mobile.local/api/v1/events", nil).WithContext(sseCtx)
	writer := newBufferResponseWriter()
	done := make(chan struct{})
	go func() {
		proxy.ServeHTTP(writer, sseReq)
		close(done)
	}()
	waitFor(t, 4*time.Second, func() bool {
		return strings.Contains(writer.String(), "event: connected")
	}, "SSE connected event")
	rec = callHub(t, h.env.Handler, http.MethodPost, "/api/v1/mobile/"+srcID+"/delete-intents/ack", map[string]any{"acks": []any{}}, "secret-token")
	if rec.Code != 200 {
		t.Fatalf("ack trigger failed: %d %s", rec.Code, rec.Body.String())
	}
	waitFor(t, 4*time.Second, func() bool {
		return strings.Contains(writer.String(), "event: mobile.ack")
	}, "SSE mobile.ack event")
	cancel()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("SSE proxy handler did not stop after context cancel")
	}
}

func TestEmbeddedAndroidBodyPolyfillAndIndexOrder(t *testing.T) {
	h := newHarness(t, DefaultConfig(), nil, nil)
	proxy := h.proxy

	// The old-WebView body polyfill is embedded and served as a static asset.
	req := httptest.NewRequest(http.MethodGet, "http://mobile.local/android_body_polyfill.js", nil)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("android_body_polyfill.js code=%d body=%q", rec.Code, rec.Body.String())
	}
	polyfill := rec.Body.String()
	for _, want := range []string{"window.mygoAndroid", "window.__mygoBodies", "X-MyGo-Body", "putBody"} {
		if !strings.Contains(polyfill, want) {
			t.Fatalf("android_body_polyfill.js missing %q", want)
		}
	}

	// index.html loads the polyfill synchronously in <head>, before app.js.
	req = httptest.NewRequest(http.MethodGet, "http://mobile.local/", nil)
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("index code=%d body=%q", rec.Code, rec.Body.String())
	}
	index := rec.Body.String()
	polyTag := `<script src="/android_body_polyfill.js"></script>`
	appTag := `<script type="module" src="/app.js"></script>`
	polyIdx := strings.Index(index, polyTag)
	appIdx := strings.Index(index, appTag)
	headStart := strings.Index(index, "<head>")
	headEnd := strings.Index(index, "</head>")
	if polyIdx < 0 {
		t.Fatalf("index.html missing %s", polyTag)
	}
	if appIdx < 0 {
		t.Fatalf("index.html missing %s", appTag)
	}
	if polyIdx >= appIdx {
		t.Fatalf("android_body_polyfill.js must be loaded before app.js: poly=%d app=%d", polyIdx, appIdx)
	}
	if headStart < 0 || headEnd < 0 || polyIdx < headStart || polyIdx > headEnd {
		t.Fatalf("android_body_polyfill.js must be inside <head>: head=(%d,%d) poly=%d", headStart, headEnd, polyIdx)
	}
}

func waitFor(t *testing.T, timeout time.Duration, pred func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

type blockingPhotoLibrary struct {
	*MockPhotoLibrary
	entered chan struct{}
	once    sync.Once
}

func (b *blockingPhotoLibrary) GetFrames(ctx context.Context, req FramesRequest) ([][]byte, float64, error) {
	b.once.Do(func() { close(b.entered) })
	<-ctx.Done()
	return nil, 0, ctx.Err()
}

func TestCancelSync(t *testing.T) {
	now := time.Now().Unix()
	mock := NewMockPhotoLibrary(NativeAsset{
		LocalID: "block-1", Filename: "block.jpg", MediaType: mp.MediaTypeImage,
		Size: 10, TakenAt: now - 10,
	})
	blocking := &blockingPhotoLibrary{MockPhotoLibrary: mock, entered: make(chan struct{})}
	env, err := testhub.New(testhub.Options{
		AuthToken: "secret-token", PreviewDir: t.TempDir(), Transport: decisionRT(t),
		RequireAuthOnLocalhost: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Close() })
	ht := &handlerTransport{handler: env.Handler}
	store, err := NewConfigStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.HubURL = "http://hub.test"
	cfg.AuthToken = "secret-token"
	if err := store.Set(cfg); err != nil {
		t.Fatal(err)
	}
	b := NewBridge(store, blocking)
	b.SetHTTPTransport(ht)
	if _, err := b.StartSync(SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("StartSync: %v", err)
	}
	select {
	case <-blocking.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("GetFrames was not called")
	}
	b.CancelSync()
	waitFor(t, 3*time.Second, func() bool {
		st := b.SyncStatus()
		return !st.Running && st.Phase == "cancelled"
	}, "cancelled sync status")
	st := b.SyncStatus()
	if st.Running || st.Phase != "cancelled" || st.FinishedAt == "" {
		t.Fatalf("unexpected cancelled status: %+v", st)
	}
}

func TestMobileServiceCanBindToMyGo(t *testing.T) {
	store, err := NewConfigStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := NewBridge(store, NewMockPhotoLibrary())
	// MyGo validates every bound method signature; a panic here would mean
	// the shell cannot start.
	mygo.Bind(&MobileService{Bridge: b})
}

func TestSyncReuploadsWhenHubLostPreviews(t *testing.T) {
	now := time.Now().Unix()
	img := NativeAsset{LocalID: "img-loss", Filename: "loss.jpg", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 321, TakenAt: now - 30}
	h := newHarness(t, DefaultConfig(), []NativeAsset{img}, nil)
	ctx := context.Background()

	st, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)})
	if err != nil || st.Phase != "done" {
		t.Fatalf("first sync: status=%+v err=%v", st, err)
	}
	if h.lib.GetFramesCalls() != 1 || st.UploadedFrames != 1 {
		t.Fatalf("first sync frames calls=%d uploaded=%d", h.lib.GetFramesCalls(), st.UploadedFrames)
	}
	srcID := h.b.Config().SourceID

	// Simulate the Hub losing/evicting its preview cache files.
	if err := os.RemoveAll(h.previewDir); err != nil {
		t.Fatalf("clear hub preview dir: %v", err)
	}
	if err := os.MkdirAll(h.previewDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Hub must now report the asset in missing_preview_asset_ids, and the
	// phone must re-fetch and re-upload frames even though local preview
	// state still knows about the earlier upload.
	st, err = h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)})
	if err != nil || st.Phase != "done" {
		t.Fatalf("second sync: status=%+v err=%v", st, err)
	}
	if h.lib.GetFramesCalls() != 2 {
		t.Fatalf("expected frames to be re-fetched after Hub lost previews, calls=%d", h.lib.GetFramesCalls())
	}
	if st.MissingFramesTotal != 1 || st.UploadedFrames != 1 || st.Failed != 0 {
		t.Fatalf("second sync status: %+v", st)
	}
	rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&state=active&page_size=10", nil, "secret-token")
	var page mp.AssetPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].PreviewKey == "" || page.Items[0].PreviewFrameCount != 1 {
		t.Fatalf("asset preview not restored: %+v", page.Items)
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, fmt.Sprintf("/api/v1/assets/%d/frames", page.Items[0].ID), nil, "secret-token")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "data:image/jpeg;base64") {
		t.Fatalf("restored frames unavailable: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestHubURLChangeClearsSourceAndPreviewState(t *testing.T) {
	now := time.Now().Unix()
	img := NativeAsset{LocalID: "img-url", Filename: "url.jpg", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 111, TakenAt: now - 20}
	h := newHarness(t, DefaultConfig(), []NativeAsset{img}, nil)
	ctx := context.Background()
	if _, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if h.b.Config().SourceID == "" {
		t.Fatal("expected source id after sync")
	}
	if _, ok := h.b.previewRecord(h.b.Config().SourceID, "img-url"); !ok {
		t.Fatal("expected local preview record after sync")
	}
	if _, err := os.Stat(h.b.previewPath); err != nil {
		t.Fatalf("expected preview state file: %v", err)
	}

	newURL := "http://192.168.50.2:8787"
	cfg, err := h.b.UpdateConfig(ConfigPatch{HubURL: &newURL})
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if cfg.HubURL != newURL || cfg.SourceID != "" || cfg.LastSyncAt != "" {
		t.Fatalf("hub url change did not clear source/sync metadata: %+v", cfg)
	}
	if len(h.b.previews) != 0 {
		t.Fatalf("local preview state not reset: %+v", h.b.previews)
	}
	if _, err := os.Stat(h.b.previewPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preview state file still present: %v", err)
	}
}

func TestAlbumSelectedSync(t *testing.T) {
	now := time.Now().Unix()
	assets := []NativeAsset{
		{LocalID: "cam-1", Filename: "cam1.jpg", AlbumName: "Camera", MediaType: mp.MediaTypeImage, Size: 100, TakenAt: now - 10},
		{LocalID: "shot-1", Filename: "shot1.png", AlbumName: "Screenshots", MediaType: mp.MediaTypeImage, Size: 200, TakenAt: now - 20},
		{LocalID: "wx-1", Filename: "wx1.jpg", AlbumName: "WeChat", MediaType: mp.MediaTypeImage, Size: 300, TakenAt: now - 30},
	}
	h := newHarness(t, DefaultConfig(), assets, nil)
	ctx := context.Background()

	selected := []string{"Camera", "Screenshots"}
	cfg, err := h.b.UpdateConfig(ConfigPatch{SelectedAlbums: &selected})
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if len(cfg.SelectedAlbums) != 2 || cfg.SelectedAlbums[0] != "Camera" || cfg.SelectedAlbums[1] != "Screenshots" {
		t.Fatalf("selected albums mismatch: %+v", cfg.SelectedAlbums)
	}

	st, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)})
	if err != nil {
		t.Fatalf("album-filtered sync: %v", err)
	}
	if st.Phase != "done" || st.Scanned != 2 {
		t.Fatalf("unexpected filtered sync status: %+v", st)
	}
	reqs := h.lib.ScanRequests()
	if len(reqs) == 0 || len(reqs[0].Albums) != 2 {
		t.Fatalf("ScanAssets did not receive Albums filter: %+v", reqs)
	}
	srcID := h.b.Config().SourceID
	rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&state=active&page_size=50", nil, "secret-token")
	if rec.Code != 200 {
		t.Fatalf("assets query: %d %s", rec.Code, rec.Body.String())
	}
	var page mp.AssetPage
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if page.Total != 2 {
		t.Fatalf("active synced assets=%d want 2 (WeChat excluded)", page.Total)
	}
	for _, it := range page.Items {
		if it.AssetKey == "wx-1" {
			t.Fatal("excluded album WeChat was synced unexpectedly")
		}
	}

	// Narrow to Camera only and run full sync: Screenshots becomes missing.
	onlyCam := []string{"Camera"}
	if _, err := h.b.UpdateConfig(ConfigPatch{SelectedAlbums: &onlyCam}); err != nil {
		t.Fatalf("UpdateConfig Camera only: %v", err)
	}
	if _, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("narrowed full sync: %v", err)
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&state=active&page_size=50", nil, "secret-token")
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if page.Total != 1 || page.Items[0].AssetKey != "cam-1" {
		t.Fatalf("expected only cam-1 active after full sync, got %+v", page.Items)
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&state=missing&page_size=50", nil, "secret-token")
	_ = json.Unmarshal(rec.Body.Bytes(), &page)
	if page.Total != 1 || page.Items[0].AssetKey != "shot-1" {
		t.Fatalf("expected shot-1 marked missing, got %+v", page.Items)
	}
}

func TestLocalGalleryAlbumsAssetsAndThumbCache(t *testing.T) {
	now := time.Now().Unix()
	assets := []NativeAsset{
		{LocalID: "cam-1", Filename: "c1.jpg", AlbumName: "Camera", MediaType: mp.MediaTypeImage, Size: 100, TakenAt: now - 10},
		{LocalID: "cam-2", Filename: "c2.jpg", AlbumName: "Camera", MediaType: mp.MediaTypeImage, Size: 200, TakenAt: now - 20},
		{LocalID: "shot-1", Filename: "s1.png", AlbumName: "Screenshots", MediaType: mp.MediaTypeImage, Size: 300, TakenAt: now - 30},
	}
	h := newHarness(t, DefaultConfig(), assets, nil)

	// Albums HTTP endpoint.
	req := httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/local/albums", nil)
	rec := httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("albums status=%d body=%s", rec.Code, rec.Body.String())
	}
	var albResp LocalAlbumsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &albResp); err != nil {
		t.Fatal(err)
	}
	if albResp.Permission != PermissionAuthorized || albResp.TotalCount != 3 ||
		len(albResp.Albums) != 2 || albResp.Albums[0].Name != "Camera" || albResp.Albums[0].Count != 2 {
		t.Fatalf("unexpected albums response: %+v", albResp)
	}

	// Sync only Camera so cam-1 and cam-2 report Synced=true locally.
	camOnly := []string{"Camera"}
	_, _ = h.b.UpdateConfig(ConfigPatch{SelectedAlbums: &camOnly})
	if _, err := h.b.SyncNow(context.Background(), SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	h.lib.ResetCounters()

	req = httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/local/assets?all=0&album=Camera&limit=10", nil)
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("assets status=%d body=%s", rec.Code, rec.Body.String())
	}
	var itemsResp LocalAssetsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &itemsResp); err != nil {
		t.Fatal(err)
	}
	if len(itemsResp.Items) != 2 || !itemsResp.Items[0].Synced || !itemsResp.Items[1].Synced {
		t.Fatalf("expected 2 synced Camera items, got %+v", itemsResp.Items)
	}

	// Local thumb fetches once and hits LRU cache on second request.
	for i := 0; i < 2; i++ {
		req = httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/local/thumb?id=cam-1&type=image&w=256", nil)
		rec = httptest.NewRecorder()
		h.proxy.ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "image/jpeg") || rec.Body.Len() == 0 {
			t.Fatalf("thumb #%d code=%d ct=%s len=%d", i, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
		}
	}
	if calls := h.lib.GetFramesCallsFor("cam-1"); calls != 1 {
		t.Fatalf("expected cached thumb (1 native call), got %d", calls)
	}

	// Executing a delete intent for cam-1 invalidates its cached thumb.
	var listPage mp.AssetPage
	assetRec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+h.b.Config().SourceID+"&state=active&page_size=10", nil, "secret-token")
	_ = json.Unmarshal(assetRec.Body.Bytes(), &listPage)
	var cam1HubID int64
	for _, it := range listPage.Items {
		if it.AssetKey == "cam-1" {
			cam1HubID = it.ID
		}
	}
	if cam1HubID == 0 {
		t.Fatal("cam-1 not found on hub")
	}
	intentRec := callHub(t, h.env.Handler, http.MethodPost, "/api/v1/sources/"+h.b.Config().SourceID+"/delete-intents",
		map[string]any{"asset_id": cam1HubID, "reason": "test"}, "secret-token")
	if intentRec.Code != 201 {
		t.Fatalf("create intent: %d %s", intentRec.Code, intentRec.Body.String())
	}
	if _, err := h.b.ExecutePendingDeletes(context.Background()); err != nil {
		t.Fatalf("ExecutePendingDeletes: %v", err)
	}
	if _, cached := h.b.thumbCache.get("cam-1|256"); cached {
		t.Fatal("expected cam-1 local thumb cache to be invalidated after deletion")
	}
}

func TestPairingPayloadAndQRRoundTrip(t *testing.T) {
	h := newHarness(t, DefaultConfig(), nil, nil)

	// Fetch real pairing QR PNG generated by Phase 1 server.
	qrRec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/settings/pairing-qr?url=http%3A%2F%2F192.168.1.55%3A8787", nil, "secret-token")
	if qrRec.Code != 200 {
		t.Fatalf("pairing-qr code=%d body=%s", qrRec.Code, qrRec.Body.String())
	}
	req := httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/qr/decode", bytes.NewReader(qrRec.Body.Bytes()))
	req.Header.Set("Content-Type", "image/png")
	rec := httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("qr decode code=%d body=%s", rec.Code, rec.Body.String())
	}
	var decoded struct {
		OK        bool   `json:"ok"`
		Found     bool   `json:"found"`
		HubURL    string `json:"hub_url"`
		AuthToken string `json:"auth_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.OK || !decoded.Found || decoded.HubURL != "http://192.168.1.55:8787" || decoded.AuthToken != "secret-token" {
		t.Fatalf("QR round-trip mismatch: %+v", decoded)
	}

	// Blank PNG frame with no QR returns ok=false, found=false, HTTP 200.
	blank := image.NewRGBA(image.Rect(0, 0, 120, 120))
	for y := 0; y < 120; y++ {
		for x := 0; x < 120; x++ {
			blank.Set(x, y, color.White)
		}
	}
	var blankBuf bytes.Buffer
	_ = png.Encode(&blankBuf, blank)
	req = httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/qr/decode", bytes.NewReader(blankBuf.Bytes()))
	req.Header.Set("Content-Type", "image/png")
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("blank QR frame status=%d body=%s", rec.Code, rec.Body.String())
	}
	decoded = struct {
		OK        bool   `json:"ok"`
		Found     bool   `json:"found"`
		HubURL    string `json:"hub_url"`
		AuthToken string `json:"auth_token"`
	}{}
	_ = json.Unmarshal(rec.Body.Bytes(), &decoded)
	if decoded.Found {
		t.Fatalf("expected found=false for blank image, got %+v", decoded)
	}

	// Direct /_mobile/pair/parse for decisionhub://pair URI and invalid payload rejection.
	uri := mp.BuildPairingURI("http://192.168.1.88:8787/", "tok-xyz")
	req = httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/pair/parse", strings.NewReader(fmt.Sprintf(`{"text":%q}`, uri)))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("pair/parse code=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &decoded)
	if !decoded.Found || decoded.HubURL != "http://192.168.1.88:8787" || decoded.AuthToken != "tok-xyz" {
		t.Fatalf("pair/parse mismatch: %+v", decoded)
	}

	req = httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/pair/parse", strings.NewReader(`{"text":"ftp://bad"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("expected 400 for invalid scheme, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestPairingQRDecodeRealPayload280And512(t *testing.T) {
	token := "0123456789abcdef0123456789abcdef" // 32 chars, like a real auth_token
	hubURL := "http://192.168.1.188:8787"
	uri := mp.BuildPairingURI(hubURL, token)
	if len(uri) < 84 || len(token) != 32 {
		t.Fatalf("test payload too short: len=%d uri=%q", len(uri), uri)
	}
	for _, size := range []int{280, 512} {
		pngBytes, err := qrcode.Encode(uri, qrcode.Medium, size)
		if err != nil {
			t.Fatalf("qrcode.Encode size=%d: %v", size, err)
		}
		info, found, err := DecodePairingQR(pngBytes)
		if err != nil || !found {
			t.Fatalf("PNG size=%d decode failed: found=%v err=%v", size, found, err)
		}
		if info.HubURL != hubURL || info.AuthToken != token {
			t.Fatalf("PNG size=%d parsed wrong: %+v", size, info)
		}

		img, _, err := image.Decode(bytes.NewReader(pngBytes))
		if err != nil {
			t.Fatalf("decode generated PNG: %v", err)
		}
		var jpg bytes.Buffer
		if err := jpeg.Encode(&jpg, img, &jpeg.Options{Quality: 80}); err != nil {
			t.Fatalf("jpeg encode: %v", err)
		}
		info, found, err = DecodePairingQR(jpg.Bytes())
		if err != nil || !found {
			t.Fatalf("JPEG size=%d decode failed: found=%v err=%v", size, found, err)
		}
		if info.HubURL != hubURL || info.AuthToken != token {
			t.Fatalf("JPEG size=%d parsed wrong: %+v", size, info)
		}
	}
}

func countEventRequests(ht *handlerTransport) int {
	n := 0
	for _, r := range ht.recorded() {
		if r.Method == http.MethodGet && r.Path == "/api/v1/events" {
			n++
		}
	}
	return n
}

func waitHubEvent(t *testing.T, ch <-chan HubEvent, timeout time.Duration, pred func(HubEvent) bool, what string) HubEvent {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev := <-ch:
			if pred(ev) {
				return ev
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestHubEventLoopSSEAndReconnect(t *testing.T) {
	now := time.Now().Unix()
	asset := NativeAsset{LocalID: "evt-1", Filename: "evt.jpg", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 100, TakenAt: now - 10}
	h := newHarness(t, DefaultConfig(), []NativeAsset{asset}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	events := make(chan HubEvent, 64)
	h.b.SetEventSink(func(ev HubEvent) {
		select {
		case events <- ev:
		default:
		}
	})
	h.b.StartEventLoop(ctx)
	waitHubEvent(t, events, 3*time.Second, func(ev HubEvent) bool { return ev.Event == "connected" }, "connected")

	if _, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	srcID := h.b.Config().SourceID
	rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&page_size=10", nil, "secret-token")
	var page mp.AssetPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Items) == 0 {
		t.Fatalf("list assets: code=%d err=%v body=%s", rec.Code, err, rec.Body.String())
	}
	rec = callHub(t, h.env.Handler, http.MethodPost, "/api/v1/sources/"+srcID+"/delete-intents",
		map[string]any{"asset_id": page.Items[0].ID, "reason": "sse-test"}, "secret-token")
	if rec.Code != 201 {
		t.Fatalf("create delete intent: code=%d body=%s", rec.Code, rec.Body.String())
	}
	ev := waitHubEvent(t, events, 2*time.Second, func(ev HubEvent) bool {
		return ev.Event == "delete_intents.changed"
	}, "delete_intents.changed")
	if !strings.Contains(ev.Data, srcID) {
		t.Fatalf("event data missing source id: %+v", ev)
	}

	before := countEventRequests(h.ht)
	newURL := "http://hub2.test"
	if _, err := h.b.UpdateConfig(ConfigPatch{HubURL: &newURL}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	waitFor(t, 3*time.Second, func() bool {
		return countEventRequests(h.ht) >= before+1
	}, "event loop reconnect after config change")
	waitHubEvent(t, events, 3*time.Second, func(ev HubEvent) bool { return ev.Event == "connected" }, "reconnected")

	cancel()
	h.b.eventMu.Lock()
	done := h.b.eventDone
	h.b.eventMu.Unlock()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("event loop did not stop after context cancel")
	}
}

func TestHubEventLoopWaitsForConfig(t *testing.T) {
	env, err := testhub.New(testhub.Options{
		AuthToken:              "secret-token",
		RequireAuthOnLocalhost: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	ht := &handlerTransport{handler: env.Handler}
	store, err := NewConfigStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := NewBridge(store, NewMockPhotoLibrary())
	b.SetHTTPTransport(ht)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan HubEvent, 16)
	b.SetEventSink(func(ev HubEvent) {
		select {
		case events <- ev:
		default:
		}
	})
	b.StartEventLoop(ctx)
	time.Sleep(120 * time.Millisecond)
	if n := countEventRequests(ht); n != 0 {
		t.Fatalf("unconfigured event loop should wait silently, got %d requests", n)
	}
	hub := "http://hub.test"
	token := "secret-token"
	if _, err := b.UpdateConfig(ConfigPatch{HubURL: &hub, AuthToken: &token}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	waitHubEvent(t, events, 3*time.Second, func(ev HubEvent) bool { return ev.Event == "connected" }, "connected after config")
	cancel()
	b.eventMu.Lock()
	done := b.eventDone
	b.eventMu.Unlock()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("event loop did not stop after context cancel")
	}
}

type gateStreamPushRT struct {
	base *handlerTransport
	gate chan struct{}
	seen chan struct{}
	once sync.Once
}

func (g *gateStreamPushRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/streams/") {
		g.once.Do(func() { close(g.seen) })
		select {
		case <-g.gate:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	return g.base.RoundTrip(req)
}

func callHubMedia(t *testing.T, h http.Handler, method, path, token string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://hub.test"+path, nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer "+token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestMobileStreamingEndToEnd(t *testing.T) {
	now := time.Now().Unix()
	image := NativeAsset{LocalID: "image:201", Filename: "PIC.JPG", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 300, TakenAt: now - 10}
	video := NativeAsset{LocalID: "video:202", Filename: "CLIP.MP4", AlbumName: "DCIM", MediaType: mp.MediaTypeVideo, Size: 1000, TakenAt: now - 20, Duration: 5}
	h := newHarness(t, DefaultConfig(), []NativeAsset{image, video}, nil)
	defer h.lib.Close()
	imageBytes := []byte("IMAGE-BYTES-" + strings.Repeat("i", 300))
	videoBytes := make([]byte, 1000)
	for i := range videoBytes {
		videoBytes[i] = byte(i % 251)
	}
	h.lib.SetMediaData("image:201", imageBytes, "image/jpeg")
	h.lib.SetMediaData("video:202", videoBytes, "video/mp4")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan HubEvent, 256)
	h.b.SetEventSink(func(ev HubEvent) {
		select {
		case events <- ev:
		default:
		}
	})

	// Start SSE while SourceID is still empty; first sync writes SourceID and
	// must auto-reconnect with ?client=mobile&source_id=... .
	h.b.StartEventLoop(ctx)
	waitHubEvent(t, events, 3*time.Second, func(ev HubEvent) bool { return ev.Event == "connected" }, "initial connected")
	if n := countEventRequests(h.ht); n != 1 {
		t.Fatalf("initial event requests=%d want 1", n)
	}
	if _, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	srcID := h.b.Config().SourceID
	if srcID == "" {
		t.Fatal("SourceID not persisted after sync")
	}
	waitFor(t, 3*time.Second, func() bool {
		reqs := h.ht.recorded()
		for _, r := range reqs {
			if r.Method == http.MethodGet && r.Path == "/api/v1/events" && strings.Contains(r.RawQuery, "client=mobile") && strings.Contains(r.RawQuery, "source_id="+srcID) {
				return true
			}
		}
		return false
	}, "SSE reconnect with client=mobile&source_id")
	// Hub must report source online and asset stream_available.
	waitFor(t, 3*time.Second, func() bool {
		rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/sources", nil, "secret-token")
		var sources []mp.Source
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &sources) != nil {
			return false
		}
		for _, s := range sources {
			if s.ID == srcID {
				return s.Online
			}
		}
		return false
	}, "Hub source online via mobile SSE")

	// Get asset IDs.
	rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&page_size=20", nil, "secret-token")
	if rec.Code != 200 {
		t.Fatalf("list assets: %s", rec.Body.String())
	}
	var page mp.AssetPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	idByKey := map[string]int64{}
	for _, a := range page.Items {
		idByKey[a.AssetKey] = a.ID
	}
	imageID, videoID := idByKey["image:201"], idByKey["video:202"]
	if imageID == 0 || videoID == 0 {
		t.Fatalf("missing asset IDs: %+v", idByKey)
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, fmt.Sprintf("/api/v1/assets/%d", imageID), nil, "secret-token")
	var detail mp.Asset
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil || !detail.StreamAvailable {
		t.Fatalf("asset stream_available: %+v err=%v body=%s", detail, err, rec.Body.String())
	}

	// Full image through the pure streaming pipeline (no disk cache temp files).
	beforeTemp := listTempMediaFiles()
	imageRec := callHubMedia(t, h.env.Handler, http.MethodGet, fmt.Sprintf("/api/v1/assets/%d/media", imageID), "secret-token", nil)
	if imageRec.Code != 200 {
		t.Fatalf("image stream code=%d body=%s", imageRec.Code, imageRec.Body.String())
	}
	if !bytes.Equal(imageRec.Body.Bytes(), imageBytes) {
		t.Fatalf("image body mismatch len=%d want=%d", imageRec.Body.Len(), len(imageBytes))
	}
	if !strings.Contains(imageRec.Header().Get("Content-Type"), "image/jpeg") || imageRec.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("image stream headers: %+v", imageRec.Header())
	}

	// Video Range 100-199 -> 206 end-to-end through Hub <-> Bridge <-> loopback server.
	rangeRec := callHubMedia(t, h.env.Handler, http.MethodGet, fmt.Sprintf("/api/v1/assets/%d/media", videoID), "secret-token", map[string]string{"Range": "bytes=100-199"})
	if rangeRec.Code != http.StatusPartialContent {
		t.Fatalf("range stream code=%d body=%s", rangeRec.Code, rangeRec.Body.String())
	}
	if !bytes.Equal(rangeRec.Body.Bytes(), videoBytes[100:200]) {
		t.Fatalf("range body mismatch len=%d", rangeRec.Body.Len())
	}
	if rangeRec.Header().Get("Content-Range") != "bytes 100-199/1000" || rangeRec.Header().Get("Content-Length") != "100" {
		t.Fatalf("range headers: %+v", rangeRec.Header())
	}
	afterTemp := listTempMediaFiles()
	if len(afterTemp) != 0 && len(afterTemp) != len(beforeTemp) {
		t.Fatalf("streaming should not create temp media files: before=%v after=%v", beforeTemp, afterTemp)
	}
}

func listTempMediaFiles() []string {
	matches, _ := filepath.Glob(filepath.Join(os.TempDir(), "md-*"))
	return matches
}

func TestMobileStreamingBrowserCancelNoLeak(t *testing.T) {
	now := time.Now().Unix()
	video := NativeAsset{LocalID: "video:301", Filename: "CANCEL.MP4", AlbumName: "DCIM", MediaType: mp.MediaTypeVideo, Size: 1000, TakenAt: now - 10, Duration: 5}
	gate := &gateStreamPushRT{gate: make(chan struct{}), seen: make(chan struct{})}
	h := newHarness(t, DefaultConfig(), []NativeAsset{video}, func(ht *handlerTransport) http.RoundTripper {
		gate.base = ht
		return gate
	})
	defer h.lib.Close()
	videoBytes := make([]byte, 1000)
	for i := range videoBytes {
		videoBytes[i] = byte(i % 251)
	}
	h.lib.SetMediaData("video:301", videoBytes, "video/mp4")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan HubEvent, 256)
	h.b.SetEventSink(func(ev HubEvent) {
		select {
		case events <- ev:
		default:
		}
	})
	h.b.StartEventLoop(ctx)
	waitHubEvent(t, events, 3*time.Second, func(ev HubEvent) bool { return ev.Event == "connected" }, "initial connected")
	if _, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	srcID := h.b.Config().SourceID
	waitFor(t, 3*time.Second, func() bool {
		reqs := h.ht.recorded()
		for _, r := range reqs {
			if r.Method == http.MethodGet && r.Path == "/api/v1/events" && strings.Contains(r.RawQuery, "source_id="+srcID) {
				return true
			}
		}
		return false
	}, "SSE reconnect")
	waitFor(t, 3*time.Second, func() bool {
		rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/sources", nil, "secret-token")
		var sources []mp.Source
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &sources) != nil {
			return false
		}
		for _, s := range sources {
			if s.ID == srcID {
				return s.Online
			}
		}
		return false
	}, "Hub source online")
	rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&page_size=20", nil, "secret-token")
	var page mp.AssetPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Items) == 0 {
		t.Fatalf("list assets: %s", rec.Body.String())
	}
	videoID := page.Items[0].ID

	// Start browser request and cancel while the phone push is gated.
	browserCtx, cancelBrowser := context.WithCancel(context.Background())
	browserReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://hub.test/api/v1/assets/%d/media", videoID), nil).WithContext(browserCtx)
	browserReq.RemoteAddr = "127.0.0.1:12345"
	browserReq.Header.Set("Authorization", "Bearer secret-token")
	browserRec := httptest.NewRecorder()
	browserDone := make(chan struct{})
	go func() {
		h.env.Handler.ServeHTTP(browserRec, browserReq)
		close(browserDone)
	}()
	select {
	case <-gate.seen:
	case <-time.After(3 * time.Second):
		t.Fatal("bridge did not start streaming push")
	}
	waitFor(t, 2*time.Second, func() bool {
		h.b.streamsMu.Lock()
		n := len(h.b.activeStreams)
		h.b.streamsMu.Unlock()
		return n > 0
	}, "active stream registered")
	cancelBrowser()
	select {
	case <-browserDone:
	case <-time.After(3 * time.Second):
		t.Fatal("browser request handler did not stop after cancel")
	}
	waitFor(t, 3*time.Second, func() bool {
		h.b.streamsMu.Lock()
		n := len(h.b.activeStreams)
		h.b.streamsMu.Unlock()
		return n == 0 && len(h.b.streamSem) == 0
	}, "bridge active stream and semaphore cleaned after cancel")
	waitHubEvent(t, events, 3*time.Second, func(ev HubEvent) bool { return ev.Event == "media.stream_cancel" }, "media.stream_cancel")
}

func TestSyncAdoptsTargetFrameCountWithoutLoop(t *testing.T) {
	now := time.Now().Unix()
	video := NativeAsset{LocalID: "video:777", Filename: "SHORT.MP4", AlbumName: "DCIM", MediaType: mp.MediaTypeVideo, Size: 200, TakenAt: now - 10, Duration: 1}
	cfg := DefaultConfig()
	cfg.FrameCount = 1
	cfg.MaxWidth = 512
	h := newHarness(t, cfg, []NativeAsset{video}, nil)
	h.lib.SetFrames("video:777", [][]byte{[]byte("f0"), []byte("f1")}, 1)

	rec := callHub(t, h.env.Handler, http.MethodPut, "/api/v1/settings", map[string]any{"frame_count": 4, "max_width": 320}, "secret-token")
	if rec.Code != 200 {
		t.Fatalf("put settings: code=%d body=%s", rec.Code, rec.Body.String())
	}
	ctx := context.Background()
	st, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)})
	if err != nil || st.Phase != "done" {
		t.Fatalf("first sync: %+v err=%v", st, err)
	}
	if calls := h.lib.GetFramesCallsFor("video:777"); calls != 1 {
		t.Fatalf("first sync GetFrames calls=%d want 1", calls)
	}
	reqs := h.lib.FramesRequests()
	var videoReq *FramesRequest
	for i := range reqs {
		if reqs[i].LocalID == "video:777" {
			videoReq = &reqs[i]
		}
	}
	if videoReq == nil || videoReq.Count != 4 || videoReq.MaxWidth != 512 {
		t.Fatalf("hub target not adopted (count=4, width floored to >=512px base): %+v", videoReq)
	}
	srcID := h.b.Config().SourceID
	getAsset := func() mp.Asset {
		rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&page_size=20", nil, "secret-token")
		var page mp.AssetPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Items) == 0 {
			t.Fatalf("list assets: code=%d body=%s", rec.Code, rec.Body.String())
		}
		return page.Items[0]
	}
	if a := getAsset(); a.PreviewFrameCount != 2 {
		t.Fatalf("short video preview frame count=%d want 2", a.PreviewFrameCount)
	}

	// Second sync with same target 4: RequestedFrameCount=4 prevents endless re-fetch.
	if _, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if calls := h.lib.GetFramesCallsFor("video:777"); calls != 1 {
		t.Fatalf("short video refetched endlessly with unchanged target: calls=%d", calls)
	}

	// Target increases 4 -> 5: refetch exactly once, then persist RequestedFrameCount=5.
	rec = callHub(t, h.env.Handler, http.MethodPut, "/api/v1/settings", map[string]any{"frame_count": 5, "max_width": 320}, "secret-token")
	if rec.Code != 200 {
		t.Fatalf("put settings 5: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("third sync: %v", err)
	}
	if calls := h.lib.GetFramesCallsFor("video:777"); calls != 2 {
		t.Fatalf("target change should refetch once: calls=%d", calls)
	}
	if _, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("fourth sync: %v", err)
	}
	if calls := h.lib.GetFramesCallsFor("video:777"); calls != 2 {
		t.Fatalf("short video looped after target change: calls=%d", calls)
	}
}

func checkHex32(t *testing.T, id string) {
	t.Helper()
	if len(id) != 32 {
		t.Fatalf("device id length=%d want 32: %q", len(id), id)
	}
	for _, r := range id {
		if !strings.ContainsRune("0123456789abcdef", r) {
			t.Fatalf("device id is not lowercase hex: %q", id)
		}
	}
}

func TestConfigDeviceIDPersistUpgradeAndImmutable(t *testing.T) {
	// Fresh install generates and persists a 32-char hex device id.
	freshDir := t.TempDir()
	fresh, err := NewConfigStore(freshDir)
	if err != nil {
		t.Fatal(err)
	}
	freshID := fresh.Get().DeviceID
	checkHex32(t, freshID)
	raw, err := os.ReadFile(fresh.Path())
	if err != nil {
		t.Fatal(err)
	}
	var onDisk Config
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatal(err)
	}
	if onDisk.DeviceID != freshID {
		t.Fatalf("device_id not persisted immediately: %q vs %q", onDisk.DeviceID, freshID)
	}

	// Existing old install without device_id is upgraded atomically.
	legacyDir := t.TempDir()
	legacyPath := filepath.Join(legacyDir, "mobile_config.json")
	if err := os.WriteFile(legacyPath, []byte(`{"device_name":"老手机","hub_url":"http://old.test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	upgraded, err := NewConfigStore(legacyDir)
	if err != nil {
		t.Fatal(err)
	}
	upgradedID := upgraded.Get().DeviceID
	checkHex32(t, upgradedID)
	raw, err = os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	onDisk = Config{}
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatal(err)
	}
	if onDisk.DeviceID != upgradedID || onDisk.DeviceName != "老手机" {
		t.Fatalf("legacy upgrade config mismatch: %+v", onDisk)
	}
	reopened, err := NewConfigStore(legacyDir)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Get().DeviceID != upgradedID {
		t.Fatalf("device_id changed after reopen: %q vs %q", reopened.Get().DeviceID, upgradedID)
	}
	if err := reopened.Update(func(c *Config) error {
		c.HubURL = "http://new.test"
		c.DeviceID = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := reopened.Get().DeviceID; got != upgradedID {
		t.Fatalf("config update cleared device_id: %q want %q", got, upgradedID)
	}
}

func TestTwoSameDefaultNamePhonesIndependentSourcesAndOnline(t *testing.T) {
	env, ht := newSharedTestHub(t)
	now := time.Now().Unix()
	a := newHarnessWithHub(t, env, ht, DefaultConfig(), []NativeAsset{{
		LocalID: "two-a-1", Filename: "a.jpg", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 100, TakenAt: now - 10,
	}}, nil)
	b := newHarnessWithHub(t, env, ht, DefaultConfig(), []NativeAsset{{
		LocalID: "two-b-1", Filename: "b.jpg", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 200, TakenAt: now - 20,
	}}, nil)
	if a.b.Config().DeviceName != defaultDevice || b.b.Config().DeviceName != defaultDevice {
		t.Fatalf("test setup must use default device name: a=%q b=%q", a.b.Config().DeviceName, b.b.Config().DeviceName)
	}
	if a.b.Config().DeviceID == b.b.Config().DeviceID {
		t.Fatalf("two fresh stores generated the same device_id: %q", a.b.Config().DeviceID)
	}
	ctx := context.Background()
	if _, err := a.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("phone A sync: %v", err)
	}
	if _, err := b.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("phone B sync: %v", err)
	}
	aID := a.b.Config().SourceID
	bID := b.b.Config().SourceID
	if aID == "" || bID == "" || aID == bID {
		t.Fatalf("same-name phones must get independent sources: a=%q b=%q", aID, bID)
	}
	listSources := func() []mp.Source {
		rec := callHub(t, env.Handler, http.MethodGet, "/api/v1/sources", nil, "secret-token")
		if rec.Code != 200 {
			t.Fatalf("list sources status=%d body=%s", rec.Code, rec.Body.String())
		}
		var list []mp.Source
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		return list
	}
	sources := listSources()
	if len(sources) != 2 {
		t.Fatalf("sources count=%d want 2: %+v", len(sources), sources)
	}
	for _, src := range sources {
		if src.Kind != mp.SourceKindMobile || src.Name != defaultDevice || src.DeviceInfo == nil {
			t.Fatalf("unexpected shared-name source: %+v", src)
		}
	}
	if sourceDeviceID(sources[0]) == sourceDeviceID(sources[1]) {
		t.Fatalf("sources share device_id: %+v", sources)
	}
	activeAssets := func(sourceID string) []mp.Asset {
		rec := callHub(t, env.Handler, http.MethodGet, "/api/v1/assets?source_id="+sourceID+"&state=active&page_size=50", nil, "secret-token")
		if rec.Code != 200 {
			t.Fatalf("assets query source=%s code=%d body=%s", sourceID, rec.Code, rec.Body.String())
		}
		var page mp.AssetPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page.Items
	}
	aAssets := activeAssets(aID)
	bAssets := activeAssets(bID)
	if len(aAssets) != 1 || aAssets[0].Filename != "a.jpg" {
		t.Fatalf("phone A assets wrong: %+v", aAssets)
	}
	if len(bAssets) != 1 || bAssets[0].Filename != "b.jpg" {
		t.Fatalf("phone B assets wrong: %+v", bAssets)
	}

	// Both native event loops can stay connected and both sources report online.
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.b.StartEventLoop(runCtx)
	b.b.StartEventLoop(runCtx)
	waitFor(t, 4*time.Second, func() bool {
		list := listSources()
		online := map[string]bool{}
		for _, src := range list {
			online[src.ID] = src.Online
		}
		return online[aID] && online[bID]
	}, "both same-name phone sources online")
	cancel()
	for _, br := range []*Bridge{a.b, b.b} {
		br.eventMu.Lock()
		done := br.eventDone
		br.eventMu.Unlock()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("event loop did not stop after cancel")
		}
	}
}

func TestOldSourceConflictSplitsPhoneSources(t *testing.T) {
	env, ht := newSharedTestHub(t)
	now := time.Now().Unix()
	rec := callHub(t, env.Handler, http.MethodPost, "/api/v1/sources", map[string]any{
		"name": defaultDevice, "kind": mp.SourceKindMobile,
	}, "secret-token")
	if rec.Code != 201 {
		t.Fatalf("create old source: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var oldSrc mp.Source
	if err := json.Unmarshal(rec.Body.Bytes(), &oldSrc); err != nil {
		t.Fatal(err)
	}
	aCfg := DefaultConfig()
	aCfg.SourceID = oldSrc.ID
	aCfg.DeviceID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	bCfg := DefaultConfig()
	bCfg.SourceID = oldSrc.ID
	bCfg.DeviceID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	a := newHarnessWithHub(t, env, ht, aCfg, []NativeAsset{{
		LocalID: "split-a-1", Filename: "a-old.jpg", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 100, TakenAt: now - 10,
	}}, nil)
	b := newHarnessWithHub(t, env, ht, bCfg, []NativeAsset{{
		LocalID: "split-b-1", Filename: "b-old.jpg", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 200, TakenAt: now - 20,
	}}, nil)
	ctx := context.Background()
	if _, err := a.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("phone A sync old source: %v", err)
	}
	if a.b.Config().SourceID != oldSrc.ID {
		t.Fatalf("phone A should claim old source: got %q want %q", a.b.Config().SourceID, oldSrc.ID)
	}
	rec = callHub(t, env.Handler, http.MethodGet, "/api/v1/sources/"+oldSrc.ID, nil, "secret-token")
	var claimed mp.Source
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &claimed) != nil || sourceDeviceID(claimed) != aCfg.DeviceID {
		t.Fatalf("old source was not bound to phone A: code=%d body=%s", rec.Code, rec.Body.String())
	}

	if _, err := b.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("phone B sync should split to an independent source: %v", err)
	}
	bID := b.b.Config().SourceID
	if bID == "" || bID == oldSrc.ID {
		t.Fatalf("phone B did not create an independent source: old=%q new=%q", oldSrc.ID, bID)
	}
	rec = callHub(t, env.Handler, http.MethodGet, "/api/v1/sources/"+bID, nil, "secret-token")
	var split mp.Source
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &split) != nil {
		t.Fatalf("get split source: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if split.Kind != mp.SourceKindMobile || sourceDeviceID(split) != bCfg.DeviceID {
		t.Fatalf("split source metadata wrong: %+v", split)
	}
	rec = callHub(t, env.Handler, http.MethodGet, "/api/v1/sources/"+oldSrc.ID, nil, "secret-token")
	claimed = mp.Source{}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &claimed) != nil || sourceDeviceID(claimed) != aCfg.DeviceID {
		t.Fatalf("old source ownership changed after split: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = callHub(t, env.Handler, http.MethodGet, "/api/v1/sources", nil, "secret-token")
	var allSources []mp.Source
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &allSources) != nil || len(allSources) != 2 {
		t.Fatalf("expected 2 independent sources: code=%d body=%s", rec.Code, rec.Body.String())
	}
	activeAssets := func(sourceID, wantFilename string) {
		rec := callHub(t, env.Handler, http.MethodGet, "/api/v1/assets?source_id="+sourceID+"&state=active&page_size=50", nil, "secret-token")
		if rec.Code != 200 {
			t.Fatalf("assets query source=%s code=%d body=%s", sourceID, rec.Code, rec.Body.String())
		}
		var page mp.AssetPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 1 || page.Items[0].Filename != wantFilename {
			t.Fatalf("source %s assets=%+v want only %s", sourceID, page.Items, wantFilename)
		}
	}
	activeAssets(oldSrc.ID, "a-old.jpg")
	activeAssets(bID, "b-old.jpg")
}

func TestSyncRetriesOnServerSourceDeviceMismatch409(t *testing.T) {
	env, ht := newSharedTestHub(t)
	now := time.Now().Unix()
	rec := callHub(t, env.Handler, http.MethodPost, "/api/v1/sources", map[string]any{
		"name": "旧源", "kind": mp.SourceKindMobile,
	}, "secret-token")
	if rec.Code != 201 {
		t.Fatalf("create old source: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var oldSrc mp.Source
	if err := json.Unmarshal(rec.Body.Bytes(), &oldSrc); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	intercepted := false
	rt := rtFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sync") {
			mu.Lock()
			if !intercepted {
				intercepted = true
				mu.Unlock()
				if r.Body != nil {
					_, _ = io.Copy(io.Discard, r.Body)
					_ = r.Body.Close()
				}
				return jsonHTTPResponse(http.StatusConflict, []byte(`{"error":{"type":"source_device_mismatch","message":"该手机源已绑定到其他设备，请重新同步以创建独立手机源"}}`)), nil
			}
			mu.Unlock()
		}
		return ht.RoundTrip(r)
	})
	cfg := DefaultConfig()
	cfg.SourceID = oldSrc.ID
	cfg.DeviceID = "cccccccccccccccccccccccccccccccc"
	h := newHarnessWithHub(t, env, ht, cfg, []NativeAsset{{
		LocalID: "retry-1", Filename: "retry.jpg", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 300, TakenAt: now - 5,
	}}, rt)
	st, err := h.b.SyncNow(context.Background(), SyncOptions{SinceDays: intPtr(0)})
	if err != nil {
		t.Fatalf("sync after 409 mismatch retry: %v", err)
	}
	if st.Phase != "done" || st.Scanned != 1 {
		t.Fatalf("unexpected retry sync status: %+v", st)
	}
	mu.Lock()
	gotIntercepted := intercepted
	mu.Unlock()
	if !gotIntercepted {
		t.Fatal("test transport did not intercept the first sync request")
	}
	newID := h.b.Config().SourceID
	if newID == "" || newID == oldSrc.ID {
		t.Fatalf("bridge did not create a new independent source after 409: old=%q new=%q", oldSrc.ID, newID)
	}
	rec = callHub(t, env.Handler, http.MethodGet, "/api/v1/sources/"+newID, nil, "secret-token")
	var newSrc mp.Source
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &newSrc) != nil || newSrc.Kind != mp.SourceKindMobile || sourceDeviceID(newSrc) != cfg.DeviceID {
		t.Fatalf("retry source metadata wrong: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = callHub(t, env.Handler, http.MethodGet, "/api/v1/assets?source_id="+oldSrc.ID+"&state=active&page_size=50", nil, "secret-token")
	var oldPage mp.AssetPage
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &oldPage) != nil || len(oldPage.Items) != 0 {
		t.Fatalf("old source should remain empty: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = callHub(t, env.Handler, http.MethodGet, "/api/v1/assets?source_id="+newID+"&state=active&page_size=50", nil, "secret-token")
	var newPage mp.AssetPage
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &newPage) != nil || len(newPage.Items) != 1 || newPage.Items[0].Filename != "retry.jpg" {
		t.Fatalf("new source assets wrong: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestNativeDeviceInfoDefaultNameAndCustomNamePreserved(t *testing.T) {
	env, ht := newSharedTestHub(t)
	now := time.Now().Unix()
	info := NativeDeviceInfo{Name: "OPPO PGBM10", Model: "PGBM10", Manufacturer: "OPPO", Platform: "android"}

	// Default placeholder name is filled from native info via Status().
	libDefault := NewMockPhotoLibrary(NativeAsset{
		LocalID: "native-1", Filename: "native.jpg", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 100, TakenAt: now - 10,
	})
	libDefault.SetDeviceInfo(info)
	h := newHarnessWithLib(t, env, ht, DefaultConfig(), libDefault, nil)
	st := h.b.Status(context.Background())
	if st.DeviceName != "OPPO PGBM10" {
		t.Fatalf("Status device_name=%q want OPPO PGBM10", st.DeviceName)
	}
	if st.DeviceID == "" {
		t.Fatal("Status device_id is empty")
	}
	checkHex32(t, st.DeviceID)
	cfg := h.b.Config()
	if cfg.DeviceName != "OPPO PGBM10" || cfg.DeviceID != st.DeviceID {
		t.Fatalf("persisted config mismatch: %+v status=%+v", cfg, st)
	}
	if libDefault.DeviceInfoCalls() != 1 {
		t.Fatalf("DeviceInfo calls=%d want 1", libDefault.DeviceInfoCalls())
	}
	st2 := h.b.Status(context.Background())
	if st2.DeviceName != "OPPO PGBM10" || libDefault.DeviceInfoCalls() != 1 {
		t.Fatalf("DeviceInfo should be cached: status=%+v calls=%d", st2, libDefault.DeviceInfoCalls())
	}
	if _, err := h.b.SyncNow(context.Background(), SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("default-name sync: %v", err)
	}
	if libDefault.DeviceInfoCalls() != 1 {
		t.Fatalf("DeviceInfo calls after sync=%d want 1", libDefault.DeviceInfoCalls())
	}
	defaultSrcID := h.b.Config().SourceID
	rec := callHub(t, env.Handler, http.MethodGet, "/api/v1/sources/"+defaultSrcID, nil, "secret-token")
	var defaultSrc mp.Source
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &defaultSrc) != nil {
		t.Fatalf("get default source: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if defaultSrc.Name != "OPPO PGBM10" || defaultSrc.DeviceInfo == nil ||
		defaultSrc.DeviceInfo["model"] != "PGBM10" || defaultSrc.DeviceInfo["device_id"] != cfg.DeviceID ||
		defaultSrc.DeviceInfo["platform"] != "android" {
		t.Fatalf("default source device info mismatch: %+v", defaultSrc)
	}
	reopened, err := NewConfigStore(h.store.DataDir())
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Get().DeviceName != "OPPO PGBM10" {
		t.Fatalf("default device name not persisted: %+v", reopened.Get())
	}

	// User-customized name is kept over the native model name.
	libCustom := NewMockPhotoLibrary(NativeAsset{
		LocalID: "native-2", Filename: "native2.jpg", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 200, TakenAt: now - 20,
	})
	libCustom.SetDeviceInfo(info)
	customCfg := DefaultConfig()
	customCfg.DeviceName = "oppn"
	h2 := newHarnessWithLib(t, env, ht, customCfg, libCustom, nil)
	if got := h2.b.Status(context.Background()); got.DeviceName != "oppn" {
		t.Fatalf("custom device_name overwritten in Status: %+v", got)
	}
	if _, err := h2.b.SyncNow(context.Background(), SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("custom-name sync: %v", err)
	}
	if got := h2.b.Config().DeviceName; got != "oppn" {
		t.Fatalf("custom device_name overwritten: %q", got)
	}
	customSrcID := h2.b.Config().SourceID
	rec = callHub(t, env.Handler, http.MethodGet, "/api/v1/sources/"+customSrcID, nil, "secret-token")
	var customSrc mp.Source
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &customSrc) != nil {
		t.Fatalf("get custom source: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if customSrc.Name != "oppn" || customSrc.DeviceInfo == nil || customSrc.DeviceInfo["model"] != "PGBM10" {
		t.Fatalf("custom source mismatch: %+v", customSrc)
	}
	if libCustom.DeviceInfoCalls() != 1 {
		t.Fatalf("custom DeviceInfo calls=%d want 1", libCustom.DeviceInfoCalls())
	}

	// Syncing directly without Status() also fills the default name.
	libDirect := NewMockPhotoLibrary(NativeAsset{
		LocalID: "native-3", Filename: "native3.jpg", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 300, TakenAt: now - 30,
	})
	libDirect.SetDeviceInfo(info)
	h3 := newHarnessWithLib(t, env, ht, DefaultConfig(), libDirect, nil)
	if _, err := h3.b.SyncNow(context.Background(), SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("direct default-name sync: %v", err)
	}
	if got := h3.b.Config().DeviceName; got != "OPPO PGBM10" {
		t.Fatalf("direct sync device_name=%q want OPPO PGBM10", got)
	}
	directSrcID := h3.b.Config().SourceID
	rec = callHub(t, env.Handler, http.MethodGet, "/api/v1/sources/"+directSrcID, nil, "secret-token")
	var directSrc mp.Source
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &directSrc) != nil || directSrc.Name != "OPPO PGBM10" {
		t.Fatalf("direct sync source name mismatch: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

type noStreamPhotoLibrary struct {
	PhotoLibrary
}

func TestLocalMediaEndpointAndRangeProxy(t *testing.T) {
	now := time.Now().Unix()
	image := NativeAsset{LocalID: "image:501", Filename: "PIC.JPG", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 300, TakenAt: now - 10}
	video := NativeAsset{LocalID: "video:502", Filename: "CLIP.MP4", AlbumName: "DCIM", MediaType: mp.MediaTypeVideo, Size: 1000, TakenAt: now - 20, Duration: 5}
	h := newHarness(t, DefaultConfig(), []NativeAsset{image, video}, nil)
	defer h.lib.Close()
	videoBytes := make([]byte, 1000)
	for i := range videoBytes {
		videoBytes[i] = byte(i % 251)
	}
	h.lib.SetMediaData("video:502", videoBytes, "video/mp4")

	// GET /_mobile/local/media-endpoint lazily starts and returns loopback endpoint.
	req := httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/local/media-endpoint", nil)
	rec := httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("media-endpoint code=%d body=%s", rec.Code, rec.Body.String())
	}
	var ep struct {
		OK      bool   `json:"ok"`
		BaseURL string `json:"base_url"`
		Token   string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ep); err != nil {
		t.Fatal(err)
	}
	if !ep.OK || !strings.HasPrefix(ep.BaseURL, "http://127.0.0.1:") || ep.Token == "" {
		t.Fatalf("unexpected media endpoint: %+v", ep)
	}
	// Lazy cache returns the same endpoint on repeated calls.
	rec2 := httptest.NewRecorder()
	h.proxy.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/local/media-endpoint", nil))
	var ep2 struct {
		OK      bool   `json:"ok"`
		BaseURL string `json:"base_url"`
		Token   string `json:"token"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &ep2)
	if ep2.BaseURL != ep.BaseURL || ep2.Token != ep.Token {
		t.Fatalf("media endpoint should be cached: %+v vs %+v", ep, ep2)
	}

	// Direct loopback URL also accepts ?token= query auth and emits CORS header.
	directReq, err := http.NewRequest(http.MethodGet, ep.BaseURL+"/media?localId=video%3A502&token="+ep.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	directResp, err := http.DefaultClient.Do(directReq)
	if err != nil {
		t.Fatalf("direct loopback media: %v", err)
	}
	directBody, _ := io.ReadAll(directResp.Body)
	directResp.Body.Close()
	if directResp.StatusCode != http.StatusOK || !bytes.Equal(directBody, videoBytes) ||
		directResp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("direct loopback response code=%d len=%d cors=%q", directResp.StatusCode, len(directBody), directResp.Header.Get("Access-Control-Allow-Origin"))
	}

	// GET /_mobile/local/media forwards Range and returns true 206 Partial Content.
	req = httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/local/media?id=video%3A502", nil)
	req.Header.Set("Range", "bytes=20-49")
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("media range code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), videoBytes[20:50]) {
		t.Fatalf("media range body mismatch len=%d", rec.Body.Len())
	}
	if rec.Header().Get("Content-Range") != "bytes 20-49/1000" ||
		rec.Header().Get("Content-Length") != "30" ||
		!strings.Contains(rec.Header().Get("Content-Type"), "video/mp4") ||
		rec.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("media range headers: %+v", rec.Header())
	}

	// HEAD is forwarded without a body.
	req = httptest.NewRequest(http.MethodHead, "http://mobile.local/_mobile/local/media?id=video%3A502", nil)
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "1000" {
		t.Fatalf("media HEAD code=%d len=%d headers=%+v", rec.Code, rec.Body.Len(), rec.Header())
	}
}

func TestLocalMediaEndpointUnsupportedFallsBackToThumb(t *testing.T) {
	asset := NativeAsset{LocalID: "image:601", Filename: "FALLBACK.JPG", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 100, TakenAt: time.Now().Unix()}
	inner := NewMockPhotoLibrary(asset)
	inner.SetFrames("image:601", [][]byte{[]byte("fallback-thumb-720")}, 0)
	store, err := NewConfigStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := NewBridge(store, &noStreamPhotoLibrary{PhotoLibrary: inner})
	proxy := NewHubProxy(b, ui.StaticFS())

	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/local/media-endpoint", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("unsupported endpoint code=%d body=%s", rec.Code, rec.Body.String())
	}
	var ep map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &ep); err != nil {
		t.Fatal(err)
	}
	if ok, _ := ep["ok"].(bool); ok {
		t.Fatalf("unsupported provider should return ok=false: %+v", ep)
	}

	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/local/media?id=image%3A601", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "fallback-thumb-720" || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("fallback media code=%d body=%q headers=%+v", rec.Code, rec.Body.String(), rec.Header())
	}
	reqs := inner.FramesRequests()
	if len(reqs) == 0 || reqs[len(reqs)-1].MaxWidth != 720 {
		t.Fatalf("fallback GetLocalThumb should request 720px: %+v", reqs)
	}

	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "http://mobile.local/_mobile/local/media?id=image%3A601", nil))
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "18" {
		t.Fatalf("fallback HEAD code=%d len=%d headers=%+v", rec.Code, rec.Body.Len(), rec.Header())
	}
}

func TestCancelDeleteIntentEndToEndViaProxy(t *testing.T) {
	now := time.Now().Unix()
	assets := []NativeAsset{
		{LocalID: "cancel-1", Filename: "C1.JPG", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 100, TakenAt: now - 10},
		{LocalID: "cancel-2", Filename: "C2.JPG", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 200, TakenAt: now - 20},
	}
	h := newHarness(t, DefaultConfig(), assets, nil)
	ctx := context.Background()
	if _, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	srcID := h.b.Config().SourceID
	rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&page_size=20", nil, "secret-token")
	if rec.Code != 200 {
		t.Fatalf("list assets: %s", rec.Body.String())
	}
	var page mp.AssetPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Items) != 2 {
		t.Fatalf("assets: %+v err=%v", page, err)
	}
	assetByKey := map[string]mp.Asset{}
	items := make([]map[string]any, 0, 2)
	for _, a := range page.Items {
		assetByKey[a.AssetKey] = a
		items = append(items, map[string]any{"asset_id": a.ID, "reason": "cancel-e2e"})
	}
	rec = callHub(t, h.env.Handler, http.MethodPost, "/api/v1/sources/"+srcID+"/delete-intents", map[string]any{"items": items}, "secret-token")
	if rec.Code != 201 {
		t.Fatalf("create intents: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Intents []mp.DeleteIntent `json:"intents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || len(created.Intents) != 2 {
		t.Fatalf("created intents: %+v err=%v", created, err)
	}
	first, second := created.Intents[0], created.Intents[1]

	// JSON body cancel.
	body, _ := json.Marshal(map[string]any{"intent_id": first.ID})
	req := httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/deletes/cancel", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel via JSON code=%d body=%s", rec.Code, rec.Body.String())
	}
	var cancelRes CancelDeleteResult
	if err := json.Unmarshal(rec.Body.Bytes(), &cancelRes); err != nil {
		t.Fatal(err)
	}
	if !cancelRes.OK || cancelRes.IntentID != first.ID || cancelRes.AssetID != first.AssetID ||
		cancelRes.AssetKey != first.AssetKey || cancelRes.Status != "pending" || cancelRes.PendingCount != 1 {
		t.Fatalf("cancel JSON result mismatch: %+v", cancelRes)
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, "/api/v1/mobile/"+srcID+"/delete-intents?state=pending", nil, "secret-token")
	var pending []mp.DeleteIntent
	_ = json.Unmarshal(rec.Body.Bytes(), &pending)
	if len(pending) != 1 || pending[0].ID != second.ID {
		t.Fatalf("pending after JSON cancel: %+v", pending)
	}

	// Query fallback (?intent_id=...) with empty body for old WebView.
	req = httptest.NewRequest(http.MethodPost, fmt.Sprintf("http://mobile.local/_mobile/deletes/cancel?intent_id=%d", second.ID), nil)
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel via query code=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cancelRes); err != nil {
		t.Fatal(err)
	}
	if !cancelRes.OK || cancelRes.IntentID != second.ID || cancelRes.PendingCount != 0 {
		t.Fatalf("cancel query result mismatch: %+v", cancelRes)
	}
	rec = callHub(t, h.env.Handler, http.MethodGet, "/api/v1/mobile/"+srcID+"/delete-intents?state=pending", nil, "secret-token")
	pending = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &pending)
	if len(pending) != 0 {
		t.Fatalf("pending after query cancel: %+v", pending)
	}

	// 400 invalid/missing intent id.
	req = httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/deletes/cancel", strings.NewReader("{}"))
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing intent id code=%d body=%s", rec.Code, rec.Body.String())
	}
	// 404 unknown intent.
	req = httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/deletes/cancel", strings.NewReader(`{"intent_id":999999}`))
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown intent code=%d body=%s", rec.Code, rec.Body.String())
	}
	// 409 non-pending intent.
	a1 := assetByKey["cancel-1"]
	rec = callHub(t, h.env.Handler, http.MethodPost, "/api/v1/sources/"+srcID+"/delete-intents", map[string]any{"asset_id": a1.ID, "reason": "cancel-conflict"}, "secret-token")
	if rec.Code != 201 {
		t.Fatalf("create conflict intent: %s", rec.Body.String())
	}
	created.Intents = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	intent3 := created.Intents[0]
	rec = callHub(t, h.env.Handler, http.MethodPost, "/api/v1/mobile/"+srcID+"/delete-intents/ack", map[string]any{
		"acks": []map[string]any{{"intent_id": intent3.ID, "asset_key": intent3.AssetKey, "status": "failed", "error": "x"}},
	}, "secret-token")
	if rec.Code != 200 {
		t.Fatalf("ack conflict intent: %s", rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/deletes/cancel", strings.NewReader(fmt.Sprintf(`{"intent_id":%d}`, intent3.ID)))
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("non-pending intent code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestCancelDeleteIntentProxyMapsHubUnavailableTo502(t *testing.T) {
	now := time.Now().Unix()
	asset := NativeAsset{LocalID: "cancel-502", Filename: "C502.JPG", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 100, TakenAt: now - 10}
	h := newHarness(t, DefaultConfig(), []NativeAsset{asset}, func(base *handlerTransport) http.RoundTripper {
		return rtFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/cancel") {
				return nil, errors.New("hub down")
			}
			return base.RoundTrip(req)
		})
	})
	if _, err := h.b.SyncNow(context.Background(), SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/deletes/cancel", strings.NewReader(`{"intent_id":123}`))
	rec := httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("hub unavailable code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestQRDecodeJSONBase64MultipartAndErrors(t *testing.T) {
	h := newHarness(t, DefaultConfig(), nil, nil)
	qrRec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/settings/pairing-qr?url=http%3A%2F%2F192.168.1.66%3A8787", nil, "secret-token")
	if qrRec.Code != 200 || qrRec.Body.Len() == 0 {
		t.Fatalf("pairing-qr code=%d body=%s", qrRec.Code, qrRec.Body.String())
	}
	pngBytes := qrRec.Body.Bytes()
	b64 := base64.StdEncoding.EncodeToString(pngBytes)

	postJSON := func(payload any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/qr/decode", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		rec := httptest.NewRecorder()
		h.proxy.ServeHTTP(rec, req)
		return rec
	}
	checkDecoded := func(name string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != 200 {
			t.Fatalf("%s code=%d body=%s", name, rec.Code, rec.Body.String())
		}
		var decoded struct {
			OK        bool   `json:"ok"`
			Found     bool   `json:"found"`
			HubURL    string `json:"hub_url"`
			AuthToken string `json:"auth_token"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("%s decode json: %v", name, err)
		}
		if !decoded.OK || !decoded.Found || decoded.HubURL != "http://192.168.1.66:8787" || decoded.AuthToken != "secret-token" {
			t.Fatalf("%s QR mismatch: %+v", name, decoded)
		}
	}

	// 1) Pure base64 JSON body.
	checkDecoded("pure base64", postJSON(map[string]any{
		"image_base64": b64,
		"mime_type":    "image/png",
	}))
	// 2) Data URL prefix JSON body.
	checkDecoded("data url prefix", postJSON(map[string]any{
		"image_base64": "data:image/png;base64," + b64,
		"mime_type":    "image/png",
	}))
	// 3) Whitespace/newlines inside base64 should be tolerated.
	wrapped := b64[:24] + "\n  " + b64[24:]
	checkDecoded("whitespace base64", postJSON(map[string]any{
		"image_base64": wrapped,
	}))

	// 4) Empty base64 returns 400 empty image body.
	rec := postJSON(map[string]any{"image_base64": ""})
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "empty image body") {
		t.Fatalf("empty image_base64 should be 400 empty image body: code=%d body=%s", rec.Code, rec.Body.String())
	}
	// Missing field also returns 400.
	rec = postJSON(map[string]any{"mime_type": "image/png"})
	if rec.Code != 400 {
		t.Fatalf("missing image_base64 should be 400: code=%d body=%s", rec.Code, rec.Body.String())
	}
	// 5) Invalid base64 returns 400.
	rec = postJSON(map[string]any{"image_base64": "!!!not-valid-base64!!!"})
	if rec.Code != 400 {
		t.Fatalf("invalid base64 should be 400: code=%d body=%s", rec.Code, rec.Body.String())
	}
	// 6) Oversized decoded image (>4 MB) returns explicit size error.
	oversized := base64.StdEncoding.EncodeToString(make([]byte, (4<<20)+1))
	rec = postJSON(map[string]any{"image_base64": oversized, "mime_type": "image/png"})
	if rec.Code != 400 || !strings.Contains(strings.ToLower(rec.Body.String()), "too large") {
		t.Fatalf("oversized image should be 400 too large: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 7) Legacy multipart/form-data remains supported.
	var mbuf bytes.Buffer
	mw := multipart.NewWriter(&mbuf)
	part, err := mw.CreateFormFile("file", "qr.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(pngBytes); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/qr/decode", bytes.NewReader(mbuf.Bytes()))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	checkDecoded("multipart", rec)
}

func TestMobileStreamingRecoversDeadLoopbackEndpoint(t *testing.T) {
	now := time.Now().Unix()
	image := NativeAsset{LocalID: "image:401", Filename: "RECOVER.JPG", AlbumName: "DCIM", MediaType: mp.MediaTypeImage, Size: 300, TakenAt: now - 10}
	h := newHarness(t, DefaultConfig(), []NativeAsset{image}, nil)
	defer h.lib.Close()
	recoverBytes := []byte("RECOVERABLE-IMAGE-" + strings.Repeat("r", 200))
	h.lib.SetMediaData("image:401", recoverBytes, "image/jpeg")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan HubEvent, 256)
	h.b.SetEventSink(func(ev HubEvent) {
		select {
		case events <- ev:
		default:
		}
	})
	h.b.StartEventLoop(ctx)
	waitHubEvent(t, events, 3*time.Second, func(ev HubEvent) bool { return ev.Event == "connected" }, "initial connected")
	if _, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	srcID := h.b.Config().SourceID
	if srcID == "" {
		t.Fatal("SourceID not persisted after sync")
	}
	waitFor(t, 3*time.Second, func() bool {
		rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/sources", nil, "secret-token")
		var sources []mp.Source
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &sources) != nil {
			return false
		}
		for _, s := range sources {
			if s.ID == srcID {
				return s.Online
			}
		}
		return false
	}, "Hub source online via mobile SSE")
	rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&page_size=20", nil, "secret-token")
	if rec.Code != 200 {
		t.Fatalf("list assets: %s", rec.Body.String())
	}
	var page mp.AssetPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	var imageID int64
	for _, a := range page.Items {
		if a.AssetKey == "image:401" {
			imageID = a.ID
		}
	}
	if imageID == 0 {
		t.Fatalf("missing image asset ID: %+v", page.Items)
	}

	// First request lazily starts the loopback media server and caches its endpoint.
	first := callHubMedia(t, h.env.Handler, http.MethodGet, fmt.Sprintf("/api/v1/assets/%d/media", imageID), "secret-token", nil)
	if first.Code != 200 || !bytes.Equal(first.Body.Bytes(), recoverBytes) {
		t.Fatalf("first media stream failed: code=%d body=%s", first.Code, first.Body.String())
	}
	h.b.mediaEndpointMu.Lock()
	oldEp := *h.b.mediaEndpoint
	h.b.mediaEndpointMu.Unlock()
	if oldEp.BaseURL == "" || oldEp.Token == "" {
		t.Fatalf("expected cached media endpoint after first stream: %+v", oldEp)
	}

	// Simulate iOS suspending the app and reclaiming the POSIX listening socket:
	// the mock server is closed (and its stale endpoint forgotten by the native
	// provider), while the Go Bridge still caches the old dead endpoint.
	h.lib.Close()

	// Next request must detect connection failure, invalidate the stale endpoint,
	// call StartMediaServer to rebind a fresh port, and retry successfully.
	second := callHubMedia(t, h.env.Handler, http.MethodGet, fmt.Sprintf("/api/v1/assets/%d/media", imageID), "secret-token", nil)
	if second.Code != 200 {
		t.Fatalf("stream after dead loopback endpoint failed: code=%d body=%s", second.Code, second.Body.String())
	}
	if !bytes.Equal(second.Body.Bytes(), recoverBytes) {
		t.Fatalf("recovered stream body mismatch len=%d want=%d", second.Body.Len(), len(recoverBytes))
	}
	h.b.mediaEndpointMu.Lock()
	newEp := *h.b.mediaEndpoint
	h.b.mediaEndpointMu.Unlock()
	if newEp.BaseURL == "" || newEp.Token == "" {
		t.Fatalf("expected refreshed cached endpoint: %+v", newEp)
	}
	if newEp == oldEp {
		t.Fatalf("expected new StartMediaServer endpoint after invalidate, still %+v", newEp)
	}
}

func TestKeepAliveConfigDefaultsLegacyCompatibilityAndNormalize(t *testing.T) {
	// Fresh config defaults.
	dir := t.TempDir()
	st, err := NewConfigStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	def := st.Get()
	if def.KeepAliveEnabled || !def.KeepAwakeEnabled || def.KeepAliveIdleMinutes != 30 {
		t.Fatalf("unexpected keepalive defaults: %+v", def)
	}

	// Legacy config JSON without new fields keeps KeepAwake=true / IdleMinutes=30.
	legacyDir := t.TempDir()
	legacyPath := filepath.Join(legacyDir, "mobile_config.json")
	legacyJSON := `{"hub_url":"http://hub.test","device_name":"legacy","device_id":"dev-legacy","default_since_days":7,"max_width":512,"frame_count":2}`
	if err := os.WriteFile(legacyPath, []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyStore, err := NewConfigStore(legacyDir)
	if err != nil {
		t.Fatal(err)
	}
	got := legacyStore.Get()
	if got.KeepAliveEnabled || !got.KeepAwakeEnabled || got.KeepAliveIdleMinutes != 30 {
		t.Fatalf("legacy config should default keep-awake true / idle 30: %+v", got)
	}

	// Explicit false / 0 in JSON are respected (not overwritten by defaults).
	explicitDir := t.TempDir()
	explicitPath := filepath.Join(explicitDir, "mobile_config.json")
	explicitJSON := `{"hub_url":"http://hub.test","device_name":"explicit","device_id":"dev-explicit","keep_alive_enabled":true,"keep_awake_enabled":false,"keep_alive_idle_minutes":0}`
	if err := os.WriteFile(explicitPath, []byte(explicitJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	explicitStore, err := NewConfigStore(explicitDir)
	if err != nil {
		t.Fatal(err)
	}
	got = explicitStore.Get()
	if !got.KeepAliveEnabled || got.KeepAwakeEnabled || got.KeepAliveIdleMinutes != 0 {
		t.Fatalf("explicit false/0 config not respected: %+v", got)
	}

	// Normalize out-of-range idle minutes: <0 -> 30, 1..4 -> 5, 0 stays 0, >240 -> 240.
	cases := []struct{ in, want int }{{-5, 30}, {1, 5}, {4, 5}, {5, 5}, {0, 0}, {241, 240}, {999, 240}}
	for _, tc := range cases {
		cfg := DefaultConfig()
		cfg.KeepAliveIdleMinutes = tc.in
		cfg.Normalize()
		if cfg.KeepAliveIdleMinutes != tc.want {
			t.Fatalf("idle %d normalized to %d want %d", tc.in, cfg.KeepAliveIdleMinutes, tc.want)
		}
	}

	// ConfigPatch updates keepalive fields.
	enabled := true
	awake := false
	idle := 60
	if err := st.Update(func(c *Config) error {
		ConfigPatch{KeepAliveEnabled: &enabled, KeepAwakeEnabled: &awake, KeepAliveIdleMinutes: &idle}.Apply(c)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got = st.Get()
	if !got.KeepAliveEnabled || got.KeepAwakeEnabled || got.KeepAliveIdleMinutes != 60 {
		t.Fatalf("ConfigPatch keepalive fields not applied: %+v", got)
	}
}

func TestKeepAliveSyncConfigStatusSyncRunningAndEndpoints(t *testing.T) {
	h := newHarness(t, DefaultConfig(), nil, nil)

	doJSON := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, "http://mobile.local"+path, rdr)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.proxy.ServeHTTP(rec, req)
		return rec
	}

	// Initial status includes keep_alive object with defaults.
	rec := doJSON(http.MethodGet, "/_mobile/status", "")
	if rec.Code != 200 {
		t.Fatalf("status code=%d body=%s", rec.Code, rec.Body.String())
	}
	var status StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.KeepAlive.Enabled || !status.KeepAlive.KeepAwake || status.KeepAlive.IdleMinutes != 30 ||
		status.KeepAlive.IdlePaused || status.KeepAlive.IdleRemainingSec != 0 {
		t.Fatalf("initial keepalive status wrong: %+v", status.KeepAlive)
	}

	// PUT config enabling keepalive immediately calls native SetKeepAlive with titles.
	rec = doJSON(http.MethodPut, "/_mobile/config", `{"keep_alive_enabled":true,"keep_awake_enabled":false,"keep_alive_idle_minutes":15}`)
	if rec.Code != 200 {
		t.Fatalf("config update code=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if !status.KeepAlive.Enabled || status.KeepAlive.KeepAwake || status.KeepAlive.IdleMinutes != 15 {
		t.Fatalf("config update keepalive status wrong: %+v", status.KeepAlive)
	}
	call, ok := h.lib.LastKeepAliveCall()
	if !ok || !call.Enabled || call.KeepAwake || call.Title == "" || call.Subtitle == "" {
		t.Fatalf("native SetKeepAlive call wrong after config update: %+v ok=%v", call, ok)
	}
	if !status.KeepAlive.KeepAliveActive {
		t.Fatalf("native keep_alive_active should be reflected in status: %+v", status.KeepAlive)
	}

	// Disabling keepalive calls native with enabled=false.
	rec = doJSON(http.MethodPut, "/_mobile/config", `{"keep_alive_enabled":false}`)
	if rec.Code != 200 {
		t.Fatalf("disable config code=%d body=%s", rec.Code, rec.Body.String())
	}
	call, _ = h.lib.LastKeepAliveCall()
	if call.Enabled {
		t.Fatalf("native keepalive should be disabled: %+v", call)
	}

	// While sync is running both keep_alive and keep_awake are forced on.
	h.b.updateStatus(func(s *SyncStatus) { s.Running = true })
	h.b.SyncKeepAlive(context.Background())
	call, _ = h.lib.LastKeepAliveCall()
	if !call.Enabled || !call.KeepAwake {
		t.Fatalf("sync running should force keep_alive & keep_awake: %+v", call)
	}
	h.b.updateStatus(func(s *SyncStatus) { s.Running = false })
	h.b.SyncKeepAlive(context.Background())
	call, _ = h.lib.LastKeepAliveCall()
	if call.Enabled || call.KeepAwake {
		t.Fatalf("sync stopped should return to configured values: %+v", call)
	}
}

func TestBatteryOptimizationEndpointPlatformBehavior(t *testing.T) {
	// Android platform: supported and calls native provider.
	android := newHarness(t, DefaultConfig(), nil, nil)
	android.lib.SetDeviceInfo(NativeDeviceInfo{Name: "Pixel", Model: "Pixel 9", Platform: "android"})
	doPost := func(h *harness, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://mobile.local"+path, nil)
		rec := httptest.NewRecorder()
		h.proxy.ServeHTTP(rec, req)
		return rec
	}
	rec := doPost(android, "/_mobile/keepalive/battery-opt")
	if rec.Code != 200 {
		t.Fatalf("android battery-opt code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK        bool `json:"ok"`
		Supported bool `json:"supported"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || !resp.Supported || android.lib.BatteryOptCalls() != 1 {
		t.Fatalf("android battery-opt response=%+v calls=%d", resp, android.lib.BatteryOptCalls())
	}
	// Status reflects ignored=true after mock provider call.
	req := httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/status", nil)
	srec := httptest.NewRecorder()
	android.proxy.ServeHTTP(srec, req)
	var st StatusResponse
	if err := json.Unmarshal(srec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Platform != "android" || !st.KeepAlive.BatteryOptimizationIgnored {
		t.Fatalf("android status after battery-opt wrong: %+v", st)
	}

	// Non-Android (iOS) platform: unsupported no-op, no native call.
	ios := newHarness(t, DefaultConfig(), nil, nil)
	ios.lib.SetDeviceInfo(NativeDeviceInfo{Name: "iPhone", Model: "iPhone 16", Platform: "ios"})
	rec = doPost(ios, "/_mobile/keepalive/battery-opt")
	if rec.Code != 200 {
		t.Fatalf("ios battery-opt code=%d body=%s", rec.Code, rec.Body.String())
	}
	resp = struct {
		OK        bool `json:"ok"`
		Supported bool `json:"supported"`
	}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.Supported || ios.lib.BatteryOptCalls() != 0 {
		t.Fatalf("ios battery-opt should be unsupported no-op: resp=%+v calls=%d", resp, ios.lib.BatteryOptCalls())
	}
}

func TestKeepAliveIdleTimeoutAutoPauseAndForegroundRestore(t *testing.T) {
	h := newHarness(t, DefaultConfig(), nil, nil)
	base := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	fakeNow := base
	h.b.keepAliveNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	h.b.keepAlivePollInterval = 10 * time.Millisecond
	advance := func(d time.Duration) {
		clockMu.Lock()
		fakeNow = fakeNow.Add(d)
		clockMu.Unlock()
	}
	h.b.keepAliveMu.Lock()
	h.b.lastActivityAt = base
	h.b.keepAliveMu.Unlock()

	enabled := true
	if _, err := h.b.UpdateConfig(ConfigPatch{
		KeepAliveEnabled:     &enabled,
		KeepAliveIdleMinutes: intPtr(5),
	}); err != nil {
		t.Fatal(err)
	}
	call, _ := h.lib.LastKeepAliveCall()
	if !call.Enabled {
		t.Fatalf("enabling keepalive should call native enabled=true: %+v", call)
	}

	events := make(chan HubEvent, 64)
	h.b.SetEventSink(func(ev HubEvent) {
		select {
		case events <- ev:
		default:
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.b.StartEventLoop(ctx)
	waitFor(t, 3*time.Second, func() bool { return countEventRequests(h.ht) >= 1 }, "event loop connected")
	h.lib.ResetKeepAliveCalls()

	// Not idle yet: no auto pause.
	time.Sleep(40 * time.Millisecond)
	if calls := h.lib.KeepAliveCalls(); len(calls) != 0 {
		t.Fatalf("should not pause before idle timeout: %+v", calls)
	}

	// Advance past idle minutes -> monitor pauses, native disabled, event emitted.
	advance(6 * time.Minute)
	waitHubEvent(t, events, 3*time.Second, func(ev HubEvent) bool { return ev.Event == "mobile.keepalive" }, "mobile.keepalive idle pause")
	call, ok := h.lib.LastKeepAliveCall()
	if !ok || call.Enabled {
		t.Fatalf("idle pause should disable native keepalive: %+v ok=%v", call, ok)
	}
	status := h.b.Status(context.Background())
	if !status.KeepAlive.IdlePaused || status.KeepAlive.IdleRemainingSec != 0 || status.KeepAlive.KeepAliveActive {
		t.Fatalf("status after idle pause wrong: %+v", status.KeepAlive)
	}

	// Foreground: clears idle pause, re-enables keepalive immediately, wakes SSE
	// loop and warms the local media server.
	beforeEvents := countEventRequests(h.ht)
	h.lib.ResetKeepAliveCalls()
	h.b.OnAppForeground()
	waitFor(t, 2*time.Second, func() bool {
		call, ok := h.lib.LastKeepAliveCall()
		return ok && call.Enabled && call.KeepAwake
	}, "foreground keepalive restored")
	status = h.b.Status(context.Background())
	if status.KeepAlive.IdlePaused || !status.KeepAlive.KeepAliveActive || !status.KeepAlive.KeepAwakeActive {
		t.Fatalf("status after foreground restore wrong: %+v", status.KeepAlive)
	}
	// OnAppForeground refreshes activity using fake clock; remaining seconds near 5 min.
	if rem := status.KeepAlive.IdleRemainingSec; rem < 295 || rem > 300 {
		t.Fatalf("idle_remaining_sec=%d want ~300", rem)
	}
	waitFor(t, 2*time.Second, func() bool { return countEventRequests(h.ht) > beforeEvents }, "foreground event loop reconnect")
	waitFor(t, 2*time.Second, func() bool {
		h.b.mediaEndpointMu.Lock()
		defer h.b.mediaEndpointMu.Unlock()
		return h.b.mediaEndpoint != nil
	}, "foreground media server ready")

	// POST /_mobile/foreground endpoint also triggers OnAppForeground.
	h.b.keepAliveMu.Lock()
	h.b.idlePaused = true
	h.b.keepAliveMu.Unlock()
	req := httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/foreground", nil)
	rec := httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("foreground endpoint code=%d body=%s", rec.Code, rec.Body.String())
	}
	var fg StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &fg); err != nil {
		t.Fatal(err)
	}
	if fg.KeepAlive.IdlePaused {
		t.Fatalf("foreground endpoint should clear idle_paused: %+v", fg.KeepAlive)
	}
}

func TestNetworkPermissionStatusCheckAndSettingsEndpoints(t *testing.T) {
	h := newHarness(t, DefaultConfig(), nil, nil)
	h.lib.SetDeviceInfo(NativeDeviceInfo{Name: "iPhone", Model: "iPhone 16", Platform: "ios"})
	restricted := NetworkPermissionState{
		Status:             "wireless_restricted",
		CellularRestricted: true,
		WifiConnected:      false,
		PathSatisfied:      false,
		Detail:             "请前往系统设置 → 无线数据",
	}
	h.lib.SetNetworkPermissionState(restricted)

	// GET /_mobile/status lazily pulls one non-probe snapshot when uncached.
	rec := httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/status", nil))
	if rec.Code != 200 {
		t.Fatalf("status code=%d body=%s", rec.Code, rec.Body.String())
	}
	var status StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.NetworkPermission.Status != "wireless_restricted" || !status.NetworkPermission.CellularRestricted ||
		status.NetworkPermission.WifiConnected || status.NetworkPermission.PathSatisfied ||
		status.NetworkPermission.Detail == "" {
		t.Fatalf("status network_permission mismatch: %+v", status.NetworkPermission)
	}
	total, probes := h.lib.NetworkPermissionCalls()
	if total != 1 || probes != 0 {
		t.Fatalf("lazy status pull should call probe=false once: total=%d probes=%d", total, probes)
	}

	// POST /_mobile/network/check with probe=true returns updated state.
	okState := NetworkPermissionState{
		Status:        "ok",
		WifiConnected: true,
		PathSatisfied: true,
	}
	h.lib.SetNetworkPermissionState(okState)
	req := httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/network/check", strings.NewReader(`{"probe":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("network check code=%d body=%s", rec.Code, rec.Body.String())
	}
	var checkResp struct {
		NetworkPermission NetworkPermissionState `json:"network_permission"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &checkResp); err != nil {
		t.Fatal(err)
	}
	if checkResp.NetworkPermission.Status != "ok" || !checkResp.NetworkPermission.WifiConnected {
		t.Fatalf("network check response mismatch: %+v", checkResp.NetworkPermission)
	}
	total, probes = h.lib.NetworkPermissionCalls()
	if total != 2 || probes != 1 {
		t.Fatalf("probe check not forwarded: total=%d probes=%d", total, probes)
	}

	// Cached status now reflects the updated snapshot without another native call.
	status = h.b.Status(context.Background())
	if status.NetworkPermission.Status != "ok" {
		t.Fatalf("cached status not updated: %+v", status.NetworkPermission)
	}
	if total2, probes2 := h.lib.NetworkPermissionCalls(); total2 != 2 || probes2 != 1 {
		t.Fatalf("cached status should not call native again: total=%d probes=%d", total2, probes2)
	}

	// POST /_mobile/network/open-settings calls the native provider.
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/network/open-settings", nil))
	if rec.Code != 200 || h.lib.OpenAppSettingsCalls() != 1 {
		t.Fatalf("open-settings code=%d body=%s calls=%d", rec.Code, rec.Body.String(), h.lib.OpenAppSettingsCalls())
	}
	var openResp struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &openResp); err != nil || !openResp.OK {
		t.Fatalf("open-settings response=%s err=%v", rec.Body.String(), err)
	}

	// Native errors surface as 500 with typed errors.
	h.lib.SetNetworkPermissionError(errors.New("probe exploded"))
	req = httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/network/check", strings.NewReader(`{"probe":false}`))
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, req)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "network_check_failed") {
		t.Fatalf("network check error code=%d body=%s", rec.Code, rec.Body.String())
	}
	h.lib.SetOpenAppSettingsError(errors.New("settings denied"))
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://mobile.local/_mobile/network/open-settings", nil))
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "open_settings_failed") {
		t.Fatalf("open-settings error code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Method guards.
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/network/check", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET network check code=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://mobile.local/_mobile/network/open-settings", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET open-settings code=%d", rec.Code)
	}
}

func TestNetworkPermissionForegroundRecheckEmitsEvent(t *testing.T) {
	h := newHarness(t, DefaultConfig(), nil, nil)
	h.lib.SetDeviceInfo(NativeDeviceInfo{Name: "iPhone", Model: "iPhone 16", Platform: "ios"})
	events := make(chan HubEvent, 32)
	h.b.SetEventSink(func(ev HubEvent) {
		select {
		case events <- ev:
		default:
		}
	})

	h.lib.SetNetworkPermissionState(NetworkPermissionState{Status: "wireless_restricted", CellularRestricted: true})
	_ = h.b.Status(context.Background())
	h.lib.SetNetworkPermissionState(NetworkPermissionState{Status: "ok", WifiConnected: true, PathSatisfied: true})

	h.b.OnAppForeground()
	ev := waitHubEvent(t, events, 3*time.Second, func(ev HubEvent) bool { return ev.Event == "mobile.network" }, "mobile.network foreground recheck")
	var st NetworkPermissionState
	if err := json.Unmarshal([]byte(ev.Data), &st); err != nil {
		t.Fatalf("mobile.network payload: %v", err)
	}
	if st.Status != "ok" || !st.WifiConnected || !st.PathSatisfied {
		t.Fatalf("mobile.network state mismatch: %+v", st)
	}
	waitFor(t, 2*time.Second, func() bool {
		status := h.b.Status(context.Background())
		return status.NetworkPermission.Status == "ok"
	}, "cached network permission restored")
	total, probes := h.lib.NetworkPermissionCalls()
	if total < 2 || probes != 0 {
		t.Fatalf("foreground recheck should call probe=false: total=%d probes=%d", total, probes)
	}
}

func TestNetworkPermissionProxyErrorHintOnIOSOnly(t *testing.T) {
	permErr := rtFunc(func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp 192.168.1.5:8787: no route to host")
	})
	ios := newHarness(t, DefaultConfig(), nil, nil)
	ios.lib.SetDeviceInfo(NativeDeviceInfo{Name: "iPhone", Model: "iPhone 16", Platform: "ios"})
	ios.b.SetHTTPTransport(permErr)
	rec := httptest.NewRecorder()
	ios.proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://mobile.local/health", nil))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "请检查 iPhone 网络权限") {
		t.Fatalf("ios permission error hint missing: code=%d body=%s", rec.Code, rec.Body.String())
	}

	android := newHarness(t, DefaultConfig(), nil, nil)
	android.lib.SetDeviceInfo(NativeDeviceInfo{Name: "Pixel", Model: "Pixel 9", Platform: "android"})
	android.b.SetHTTPTransport(permErr)
	rec = httptest.NewRecorder()
	android.proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://mobile.local/health", nil))
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "请检查 iPhone 网络权限") {
		t.Fatalf("android should not show ios permission hint: code=%d body=%s", rec.Code, rec.Body.String())
	}
}
