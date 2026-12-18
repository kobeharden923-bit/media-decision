package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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

func TestConfigPersistenceAndAtomicUpdate(t *testing.T) {
	dir := t.TempDir()
	st, err := NewConfigStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	def := st.Get()
	if def.DeviceName == "" || def.DefaultSinceDays != 7 || def.MaxWidth != 512 || def.FrameCount != 4 {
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
	ruleSetID := ""
	for _, rs := range rulesets {
		if rs.ID == "builtin-general-cleanup" {
			ruleSetID = rs.ID
		}
	}
	if ruleSetID == "" {
		t.Fatal("builtin-general-cleanup missing")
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
		status.DeviceName != "测试手机" || status.MaxWidth != 512 || status.FrameCount != 4 ||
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

func TestHubMediaRequestedExportUploadAndError(t *testing.T) {
	now := time.Now().Unix()
	v1 := NativeAsset{LocalID: "video:101", Filename: "VID_1.MP4", AlbumName: "DCIM", MediaType: mp.MediaTypeVideo, Size: 15, TakenAt: now - 10, Duration: 3}
	v2 := NativeAsset{LocalID: "video:102", Filename: "VID_2.MP4", AlbumName: "DCIM", MediaType: mp.MediaTypeVideo, Size: 10, TakenAt: now - 20, Duration: 2}
	h := newHarness(t, DefaultConfig(), []NativeAsset{v1, v2}, nil)
	mediaBytes := []byte("VIDEO-BYTES-123")
	h.lib.SetMediaData("video:101", mediaBytes, "video/mp4")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan HubEvent, 128)
	h.b.SetEventSink(func(ev HubEvent) {
		select {
		case events <- ev:
		default:
		}
	})
	if _, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	srcID := h.b.Config().SourceID
	rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&page_size=50", nil, "secret-token")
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
	id1, id2 := idByKey["video:101"], idByKey["video:102"]
	if id1 == 0 || id2 == 0 {
		t.Fatalf("missing asset ids: %+v", idByKey)
	}

	h.b.StartEventLoop(ctx)
	waitHubEvent(t, events, 3*time.Second, func(ev HubEvent) bool { return ev.Event == "connected" }, "connected")

	// 1) Request original video -> media.requested -> export/upload -> media.ready.
	rec = callHub(t, h.env.Handler, http.MethodPost, fmt.Sprintf("/api/v1/assets/%d/request-media", id1), map[string]any{}, "secret-token")
	if rec.Code != 202 {
		t.Fatalf("request-media code=%d body=%s", rec.Code, rec.Body.String())
	}
	var reqResp struct {
		Status    string `json:"status"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reqResp); err != nil || reqResp.Status != "requested" || reqResp.RequestID == "" {
		t.Fatalf("request-media response: %+v err=%v", reqResp, err)
	}
	readyEv := waitHubEvent(t, events, 4*time.Second, func(ev HubEvent) bool { return ev.Event == "media.ready" }, "media.ready")
	if !strings.Contains(readyEv.Data, reqResp.RequestID) || !strings.Contains(readyEv.Data, fmt.Sprintf(`"asset_id":%d`, id1)) {
		t.Fatalf("media.ready event payload: %+v", readyEv)
	}
	uploadPath := fmt.Sprintf("/api/v1/mobile/%s/assets/%d/media", srcID, id1)
	waitFor(t, 3*time.Second, func() bool {
		rec, ok := h.ht.lastRequestFor(http.MethodPost, uploadPath)
		return ok && bytes.Equal(rec.Body, mediaBytes) && rec.ContentType == "video/mp4" &&
			strings.Contains(rec.RawQuery, "request_id="+reqResp.RequestID) &&
			rec.Auth == "Bearer "+h.b.Config().AuthToken
	}, "streaming media upload")
	exportReqs := h.lib.ExportMediaRequests()
	if len(exportReqs) != 1 || exportReqs[0].LocalID != "video:101" || exportReqs[0].MaxBytes != 256<<20 {
		t.Fatalf("export request mismatch: %+v", exportReqs)
	}
	exportedPaths := h.lib.ExportedPaths()
	if len(exportedPaths) != 1 {
		t.Fatalf("exported paths=%v", exportedPaths)
	}
	waitFor(t, 2*time.Second, func() bool {
		_, err := os.Stat(exportedPaths[0])
		return os.IsNotExist(err)
	}, "phone temp export file removed")

	// Hub now serves the cached media with Range support and reports media_cached.
	rec = callHub(t, h.env.Handler, http.MethodGet, fmt.Sprintf("/api/v1/assets/%d", id1), nil, "secret-token")
	var detail struct {
		MediaCached bool `json:"media_cached"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil || !detail.MediaCached {
		t.Fatalf("detail media_cached: %+v err=%v body=%s", detail, err, rec.Body.String())
	}
	rangeReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("http://hub.test/api/v1/assets/%d/media", id1), nil)
	rangeReq.RemoteAddr = "127.0.0.1:12345"
	rangeReq.Header.Set("Authorization", "Bearer secret-token")
	rangeReq.Header.Set("Range", "bytes=0-3")
	rangeRec := httptest.NewRecorder()
	h.env.Handler.ServeHTTP(rangeRec, rangeReq)
	if rangeRec.Code != http.StatusPartialContent || !bytes.Equal(rangeRec.Body.Bytes(), mediaBytes[:4]) {
		t.Fatalf("range status=%d body=%q", rangeRec.Code, rangeRec.Body.String())
	}

	// 2) Export failure -> media-error -> media.failed.
	h.lib.SetExportError("video:102", errors.New("export boom"))
	rec = callHub(t, h.env.Handler, http.MethodPost, fmt.Sprintf("/api/v1/assets/%d/request-media", id2), map[string]any{}, "secret-token")
	if rec.Code != 202 {
		t.Fatalf("request-media video2 code=%d body=%s", rec.Code, rec.Body.String())
	}
	failedEv := waitHubEvent(t, events, 4*time.Second, func(ev HubEvent) bool { return ev.Event == "media.failed" }, "media.failed")
	if !strings.Contains(failedEv.Data, "export boom") || !strings.Contains(failedEv.Data, fmt.Sprintf(`"asset_id":%d`, id2)) {
		t.Fatalf("media.failed event payload: %+v", failedEv)
	}
	errPath := fmt.Sprintf("/api/v1/mobile/%s/assets/%d/media-error", srcID, id2)
	waitFor(t, 3*time.Second, func() bool {
		rec, ok := h.ht.lastRequestFor(http.MethodPost, errPath)
		return ok && strings.Contains(string(rec.Body), "export boom")
	}, "media-error report")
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
	if videoReq == nil || videoReq.Count != 4 || videoReq.MaxWidth != 320 {
		t.Fatalf("hub target not adopted: %+v", videoReq)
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

func TestMediaRequestedAfterSourceIDUpdateWithoutSSEReconnect(t *testing.T) {
	now := time.Now().Unix()
	video := NativeAsset{LocalID: "video:301", Filename: "LATE.MP4", AlbumName: "DCIM", MediaType: mp.MediaTypeVideo, Size: 14, TakenAt: now - 10, Duration: 2}
	h := newHarness(t, DefaultConfig(), []NativeAsset{video}, nil)
	mediaBytes := []byte("LATE-VIDEO-123")
	h.lib.SetMediaData("video:301", mediaBytes, "video/mp4")
	if h.b.Config().SourceID != "" {
		t.Fatalf("test requires empty initial SourceID, got %q", h.b.Config().SourceID)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan HubEvent, 128)
	h.b.SetEventSink(func(ev HubEvent) {
		select {
		case events <- ev:
		default:
		}
	})

	// Start SSE loop while SourceID is still empty.
	h.b.StartEventLoop(ctx)
	waitHubEvent(t, events, 3*time.Second, func(ev HubEvent) bool { return ev.Event == "connected" }, "connected")
	if n := countEventRequests(h.ht); n != 1 {
		t.Fatalf("event stream requests=%d want 1", n)
	}

	// First sync writes SourceID without changing HubURL/AuthToken (so SSE
	// stays on the same long-lived connection).
	if _, err := h.b.SyncNow(ctx, SyncOptions{SinceDays: intPtr(0)}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	srcID := h.b.Config().SourceID
	if srcID == "" {
		t.Fatal("expected SourceID after first sync")
	}
	// Give any accidental reconnect a chance to appear; none should happen.
	time.Sleep(50 * time.Millisecond)
	if n := countEventRequests(h.ht); n != 1 {
		t.Fatalf("SourceID update unexpectedly reconnected SSE: requests=%d", n)
	}

	rec := callHub(t, h.env.Handler, http.MethodGet, "/api/v1/assets?source_id="+srcID+"&page_size=20", nil, "secret-token")
	var page mp.AssetPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Items) == 0 {
		t.Fatalf("list assets: code=%d err=%v body=%s", rec.Code, err, rec.Body.String())
	}
	assetID := page.Items[0].ID
	rec = callHub(t, h.env.Handler, http.MethodPost, fmt.Sprintf("/api/v1/assets/%d/request-media", assetID), map[string]any{}, "secret-token")
	if rec.Code != 202 {
		t.Fatalf("request-media code=%d body=%s", rec.Code, rec.Body.String())
	}
	readyEv := waitHubEvent(t, events, 4*time.Second, func(ev HubEvent) bool { return ev.Event == "media.ready" }, "media.ready after SourceID update")
	if !strings.Contains(readyEv.Data, fmt.Sprintf(`"asset_id":%d`, assetID)) {
		t.Fatalf("media.ready payload: %+v", readyEv)
	}
	uploadPath := fmt.Sprintf("/api/v1/mobile/%s/assets/%d/media", srcID, assetID)
	waitFor(t, 3*time.Second, func() bool {
		rec, ok := h.ht.lastRequestFor(http.MethodPost, uploadPath)
		return ok && bytes.Equal(rec.Body, mediaBytes) && rec.ContentType == "video/mp4"
	}, "streaming upload after SourceID update")
	paths := h.lib.ExportedPaths()
	if len(paths) == 0 {
		t.Fatal("expected exported temp file")
	}
	waitFor(t, 2*time.Second, func() bool {
		_, err := os.Stat(paths[len(paths)-1])
		return os.IsNotExist(err)
	}, "exported temp file removed")
}
