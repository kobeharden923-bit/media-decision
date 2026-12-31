package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"media-decision/internal/decision"
	"media-decision/internal/jobs"
	"media-decision/internal/media"
	"media-decision/internal/protocol"
	"media-decision/internal/quarantine"
	"media-decision/internal/store"
	"media-decision/web"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func httpResp(code int, body []byte, headers map[string]string) *http.Response {
	h := make(http.Header)
	for k, v := range headers {
		h.Set(k, v)
	}
	if h.Get("Content-Type") == "" {
		h.Set("Content-Type", "application/json")
	}
	return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(bytes.NewReader(body))}
}

func defaultRT(t *testing.T) rtFunc {
	return func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()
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
				case name == "connection_ok":
					answers[name] = map[string]any{"noul": 0.9}
				case name == "matches_brief" || name == "is_phone_screenshot":
					answers[name] = map[string]any{"noul": 0.85}
				case name == "moire_or_reflection" || name == "watermark_or_crop":
					answers[name] = map[string]any{"noul": 0.05}
				case strings.HasPrefix(name, "is_"):
					answers[name] = map[string]any{"noul": 0.05}
				case q.Type == "score":
					answers[name] = map[string]any{"score": 2}
				default:
					answers[name] = map[string]any{"noul": 0.85}
				}
			}
			resp, _ := json.Marshal(map[string]any{"answers": answers, "usage": map[string]any{"output_tokens": 7}})
			return httpResp(200, resp, nil), nil
		case strings.HasPrefix(r.URL.Path, "/v1/chat/completions"):
			if strings.Contains(r.URL.Host, "generator") {
				content := `{"routing_mode":"or","checks":[{"name":"matches_brief","label":"画面中是否出现至少一名人物（单人或多人均算满足）","type":"yesno"},{"name":"has_lamp","label":"有灯","type":"yesno"}]}`
				resp, _ := json.Marshal(map[string]any{
					"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
				})
				return httpResp(200, resp, nil), nil
			}
			return httpResp(200, []byte(`{"choices":[{"message":{"content":"proxied"}}]}`), nil), nil
		default:
			return httpResp(200, []byte(`{"ok":true}`), nil), nil
		}
	}
}

type testPV struct {
	real *media.Previewer
	mu   sync.Mutex
	n    int
}

func (p *testPV) Frames(ctx context.Context, path string, w, n int) (string, []string, float64, error) {
	p.mu.Lock()
	p.n++
	idx := p.n
	p.mu.Unlock()
	key := fmt.Sprintf("mock-%d-%s", idx, filepath.Base(path))
	return key, []string{"data:image/jpeg;base64,AA=="}, 3.2, nil
}
func (p *testPV) ReadFrames(key string) ([]string, error) { return p.real.ReadFrames(key) }

type testEnv struct {
	t       *testing.T
	srv     *Server
	st      *store.Store
	broker  *jobs.Broker
	handler http.Handler
	client  *http.Client
	rt      rtFunc
}

func newEnv(t *testing.T, rt rtFunc) *testEnv {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if _, err := st.EnsureAuthToken(ctx, "secret-token"); err != nil {
		t.Fatal(err)
	}
	broker := jobs.NewBroker()
	previewer := media.NewPreviewer(t.TempDir(), 8)
	client := &http.Client{Transport: rt}
	runner := jobs.NewRunner(st, broker, previewer)
	runner.Previewer = &testPV{real: previewer}
	runner.EngineFactory = func(cfg protocol.Settings) decision.Engine {
		return decision.D1{Endpoint: cfg.Endpoint, Model: cfg.Model, APIKey: cfg.APIKey, Client: client}
	}
	srv := &Server{
		Store: st, Previewer: previewer, Quarantine: quarantine.New(), Broker: broker, Runner: runner,
		MagpieBase: "http://magpie.test", MagpieToken: "magpie-token", StaticFS: web.StaticFS(), HTTPClient: client,
	}
	e := &testEnv{t: t, srv: srv, st: st, broker: broker, client: client, rt: rt}
	e.handler = srv.Handler()
	t.Cleanup(func() { srv.Close() })
	return e
}

func (e *testEnv) do(method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	return e.doRemote(method, path, body, headers, "127.0.0.1:12345")
}

func (e *testEnv) doRemote(method, path string, body any, headers map[string]string, remote string) *httptest.ResponseRecorder {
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
			e.t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, "http://example.test"+path, rdr)
	req.RemoteAddr = remote
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

type eventCollector struct {
	mu     sync.Mutex
	events []protocol.SSEEvent
}

func collectEvents(ch <-chan protocol.SSEEvent) *eventCollector {
	c := &eventCollector{}
	go func() {
		for e := range ch {
			c.mu.Lock()
			c.events = append(c.events, e)
			c.mu.Unlock()
		}
	}()
	return c
}
func (c *eventCollector) snapshot() []protocol.SSEEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]protocol.SSEEvent, len(c.events))
	copy(out, c.events)
	return out
}
func (c *eventCollector) wait(t *testing.T, timeout time.Duration, pred func([]protocol.SSEEvent) bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred(c.snapshot()) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for SSE events, got %d: %+v", len(c.snapshot()), c.snapshot())
}

func mustStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status=%d want=%d body=%s", rec.Code, want, rec.Body.String())
	}
}

func decodeJSONBody(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
}

func waitTask(t *testing.T, e *testEnv, id string, want string) protocol.ScreeningTask {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec := e.do("GET", "/api/v1/tasks/"+id, nil, nil)
		if rec.Code == 200 {
			var tk protocol.ScreeningTask
			if json.Unmarshal(rec.Body.Bytes(), &tk) == nil && tk.Status == want {
				return tk
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec := e.do("GET", "/api/v1/tasks/"+id, nil, nil)
	t.Fatalf("task %s did not reach %s: %s", id, want, rec.Body.String())
	return protocol.ScreeningTask{}
}

func findAssetByFilename(t *testing.T, e *testEnv, sourceID, ruleSetID, name string) protocol.Asset {
	t.Helper()
	rec := e.do("GET", fmt.Sprintf("/api/v1/assets?source_id=%s&rule_set_id=%s&page_size=100", sourceID, ruleSetID), nil, nil)
	mustStatus(t, rec, 200)
	var page protocol.AssetPage
	decodeJSONBody(t, rec, &page)
	for _, a := range page.Items {
		if a.Filename == name {
			return a
		}
	}
	t.Fatalf("asset %s not found in %+v", name, page.Items)
	return protocol.Asset{}
}

func TestLocalSourceFullFlow(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	root, _ := filepath.EvalSymlinks(t.TempDir())
	write := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.jpg", "hello-media-stream")
	write("sub/b.jpg", "b-image-content")
	write("d1.jpg", "DUPLICATE-SAME")
	write("d2.jpg", "DUPLICATE-SAME")
	write("extra.jpg", "extra-to-trash-purge")

	// Create local source.
	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": "local-test", "kind": "local", "root_path": root}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)
	if src.ID == "" || src.RootPath != root {
		t.Fatalf("bad source: %+v", src)
	}

	// Scan.
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/scan", nil, nil)
	mustStatus(t, rec, 200)
	var scanRes map[string]any
	decodeJSONBody(t, rec, &scanRes)
	if int(scanRes["scanned"].(float64)) != 5 {
		t.Fatalf("scan result: %+v", scanRes)
	}
	col.wait(t, 2*time.Second, func(ev []protocol.SSEEvent) bool {
		for _, x := range ev {
			if x.Type == "source.scanned" && x.SourceID == src.ID {
				return true
			}
		}
		return false
	})

	// Folders.
	rec = e.do("GET", "/api/v1/sources/"+src.ID+"/folders", nil, nil)
	mustStatus(t, rec, 200)
	var folders []string
	decodeJSONBody(t, rec, &folders)
	hasSub := false
	for _, f := range folders {
		if f == "sub" {
			hasSub = true
		}
	}
	if !hasSub {
		t.Fatalf("folders missing sub: %v", folders)
	}

	// Rule sets + settings: only one built-in template, active workspace rule separate.
	rec = e.do("GET", "/api/v1/rulesets", nil, nil)
	mustStatus(t, rec, 200)
	var rulesets []protocol.RuleSet
	decodeJSONBody(t, rec, &rulesets)
	if len(rulesets) != 1 || rulesets[0].ID != "builtin-phone-screenshot" || !rulesets[0].IsBuiltin {
		t.Fatalf("expected only builtin-phone-screenshot template: %+v", rulesets)
	}
	rec = e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var defaultRS protocol.RuleSet
	decodeJSONBody(t, rec, &defaultRS)
	if defaultRS.ID != store.ActiveRuleSetID || defaultRS.Name != "当前筛选规则" || defaultRS.IsBuiltin || defaultRS.Signature == "" {
		t.Fatalf("active rule missing/wrong: %+v", defaultRS)
	}
	rec = e.do("PUT", "/api/v1/settings", map[string]any{
		"endpoint": "http://d1.test/v1/decisions", "model": "d1-model",
		"generator_endpoint": "http://generator.test/v1/chat/completions", "generator_model": "gen-model",
		"concurrency": 3, "frame_count": 2, "max_width": 256, "preview_cache_max_mb": 16,
	}, nil)
	mustStatus(t, rec, 200)
	if e.srv.Previewer.MaxMB != 16 {
		t.Fatalf("previewer MaxMB not updated: %d", e.srv.Previewer.MaxMB)
	}
	var settingsMap map[string]any
	decodeJSONBody(t, rec, &settingsMap)
	if _, ok := settingsMap["lan_urls"]; !ok {
		t.Fatal("settings response missing lan_urls")
	}

	// Assets pagination/counts.
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets?source_id=%s&rule_set_id=%s&page=1&page_size=2", src.ID, defaultRS.ID), nil, nil)
	mustStatus(t, rec, 200)
	var page protocol.AssetPage
	decodeJSONBody(t, rec, &page)
	if page.Total != 5 || len(page.Items) != 2 || page.Counts.All != 5 || page.Counts.Pending != 5 {
		t.Fatalf("unexpected page: %+v", page)
	}

	// Generate checks from brief.
	rec = e.do("POST", "/api/v1/rulesets/generate", map[string]any{"brief": "保留清晰的旅行照片"}, nil)
	mustStatus(t, rec, 200)
	var gen struct {
		Checks      []protocol.Check `json:"checks"`
		RoutingMode string           `json:"routing_mode"`
	}
	decodeJSONBody(t, rec, &gen)
	if len(gen.Checks) < 2 || gen.Checks[0].Name != "matches_brief" || gen.RoutingMode != protocol.RoutingModeOr {
		t.Fatalf("generated plan: mode=%q checks=%+v", gen.RoutingMode, gen.Checks)
	}

	// Ruleset CRUD.
	rec = e.do("POST", "/api/v1/rulesets", map[string]any{
		"name": "tmp rule", "brief": "b",
		"checks": []map[string]any{{"name": "matches_brief", "label": "核心", "type": "yesno"}},
	}, nil)
	mustStatus(t, rec, 201)
	var tmpRS protocol.RuleSet
	decodeJSONBody(t, rec, &tmpRS)
	if tmpRS.Signature == "" {
		t.Fatal("created ruleset missing signature")
	}
	rec = e.do("PUT", "/api/v1/rulesets/"+tmpRS.ID, map[string]any{"keep_threshold": 80}, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &tmpRS)
	if tmpRS.KeepThreshold != 80 {
		t.Fatalf("ruleset update failed: %+v", tmpRS)
	}
	rec = e.do("DELETE", "/api/v1/rulesets/"+tmpRS.ID, nil, nil)
	mustStatus(t, rec, 200)

	// Create & run task.
	rec = e.do("POST", "/api/v1/tasks", map[string]any{
		"source_id": src.ID, "rule_set_id": defaultRS.ID,
		"scope": map[string]any{"concurrency": 2, "frame_count": 1, "max_width": 128},
	}, nil)
	mustStatus(t, rec, 201)
	var task protocol.ScreeningTask
	decodeJSONBody(t, rec, &task)
	if task.ID == "" {
		t.Fatalf("bad task: %+v", task)
	}
	done := waitTask(t, e, task.ID, protocol.TaskStatusDone)
	if done.DoneCount != 5 || done.TotalCount != 5 || done.ErrorCount != 0 || done.TotalOutputTokens != 0 {
		t.Fatalf("task stats: %+v", done)
	}
	if done.StartedAt == nil || done.FinishedAt == nil {
		t.Fatalf("task timestamps missing: %+v", done)
	}

	// Filters + invalid check name.
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets?source_id=%s&rule_set_id=%s&status=kept&page_size=10", src.ID, defaultRS.ID), nil, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &page)
	if page.Total != 5 {
		t.Fatalf("expected 5 kept, got %+v", page)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets?source_id=%s&rule_set_id=%s&check_name=matches_brief&check_min=80", src.ID, defaultRS.ID), nil, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &page)
	if page.Total != 5 {
		t.Fatalf("check filter expected 5, got %d", page.Total)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets?source_id=%s&rule_set_id=%s&check_name=ui_legibility&check_max=1", src.ID, defaultRS.ID), nil, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &page)
	if page.Total != 0 {
		t.Fatalf("check_max filter expected 0, got %d", page.Total)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets?source_id=%s&rule_set_id=%s&check_name=bad-name", src.ID, defaultRS.ID), nil, nil)
	mustStatus(t, rec, 400)

	// Manual override + protection.
	protected := findAssetByFilename(t, e, src.ID, defaultRS.ID, "b.jpg")
	rec = e.do("POST", fmt.Sprintf("/api/v1/assets/%d/override", protected.ID), map[string]any{"status": "kept", "reason": "PROTECT", "rule_set_id": defaultRS.ID}, nil)
	mustStatus(t, rec, 200)
	filteredAsset := findAssetByFilename(t, e, src.ID, defaultRS.ID, "d1.jpg")
	rec = e.do("POST", fmt.Sprintf("/api/v1/assets/%d/override", filteredAsset.ID), map[string]any{"status": "filtered", "reason": "MANUAL", "rule_set_id": defaultRS.ID}, nil)
	mustStatus(t, rec, 200)
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d?rule_set_id=%s", filteredAsset.ID, defaultRS.ID), nil, nil)
	mustStatus(t, rec, 200)
	var gotAsset protocol.Asset
	decodeJSONBody(t, rec, &gotAsset)
	if gotAsset.Status != protocol.StatusFiltered || !gotAsset.ManualOverride || gotAsset.Decision == nil || len(gotAsset.Decision.RawResponse) == 0 {
		t.Fatalf("override detail wrong: %+v", gotAsset)
	}

	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/trash", map[string]any{"asset_id": protected.ID}, nil)
	mustStatus(t, rec, 403)
	if _, err := os.Stat(filepath.Join(root, "sub", "b.jpg")); err != nil {
		t.Fatalf("protected file must not be moved: %v", err)
	}

	// Trash → list → restore → trash → purge.
	extra := findAssetByFilename(t, e, src.ID, defaultRS.ID, "extra.jpg")
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/trash", map[string]any{"asset_id": extra.ID}, nil)
	mustStatus(t, rec, 200)
	var tr protocol.TrashBatchResult
	decodeJSONBody(t, rec, &tr)
	if !tr.OK || len(tr.Results) != 1 || !tr.Results[0].OK || tr.Results[0].TrashPath == "" {
		t.Fatalf("trash result: %+v", tr)
	}
	batch1, trash1 := tr.BatchID, tr.Results[0].TrashPath
	if _, err := os.Stat(filepath.Join(root, "extra.jpg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("original should be moved: %v", err)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d?rule_set_id=%s", extra.ID, defaultRS.ID), nil, nil)
	decodeJSONBody(t, rec, &gotAsset)
	if gotAsset.State != protocol.AssetStateTrashed {
		t.Fatalf("asset state should be trashed: %q", gotAsset.State)
	}
	rec = e.do("GET", "/api/v1/sources/"+src.ID+"/trash", nil, nil)
	mustStatus(t, rec, 200)
	var trashList struct {
		Entries   []protocol.TrashListItem `json:"entries"`
		TotalSize int64                    `json:"total_size"`
	}
	decodeJSONBody(t, rec, &trashList)
	if len(trashList.Entries) != 1 || trashList.TotalSize != int64(len("extra-to-trash-purge")) {
		t.Fatalf("trash list: %+v", trashList)
	}
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/restore", map[string]any{"batch_id": batch1, "trash_path": trash1}, nil)
	mustStatus(t, rec, 200)
	var restoreRes struct {
		OK         bool   `json:"ok"`
		RestoredTo string `json:"restored_to"`
		Renamed    bool   `json:"renamed"`
	}
	decodeJSONBody(t, rec, &restoreRes)
	if !restoreRes.OK || restoreRes.Renamed || restoreRes.RestoredTo != filepath.Join(root, "extra.jpg") {
		t.Fatalf("restore result: %+v", restoreRes)
	}
	if _, err := os.Stat(filepath.Join(root, "extra.jpg")); err != nil {
		t.Fatalf("restored file missing: %v", err)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d?rule_set_id=%s", extra.ID, defaultRS.ID), nil, nil)
	decodeJSONBody(t, rec, &gotAsset)
	if gotAsset.State != protocol.AssetStateActive {
		t.Fatalf("asset state should be active after restore: %q", gotAsset.State)
	}
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/trash", map[string]any{"asset_id": extra.ID}, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &tr)
	batch2, trash2 := tr.BatchID, tr.Results[0].TrashPath
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/purge", map[string]any{"batch_id": batch2, "trash_path": trash2}, nil)
	mustStatus(t, rec, 200)
	var purgeRes struct {
		OK         bool  `json:"ok"`
		FreedBytes int64 `json:"freed_bytes"`
	}
	decodeJSONBody(t, rec, &purgeRes)
	if !purgeRes.OK || purgeRes.FreedBytes != int64(len("extra-to-trash-purge")) {
		t.Fatalf("purge result: %+v", purgeRes)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d?rule_set_id=%s", extra.ID, defaultRS.ID), nil, nil)
	decodeJSONBody(t, rec, &gotAsset)
	if gotAsset.State != protocol.AssetStatePurged {
		t.Fatalf("asset state should be purged: %q", gotAsset.State)
	}

	// Reroute active rule with threshold update preserves manual overrides.
	rec = e.do("POST", "/api/v1/active-rule/reroute", map[string]any{"keep_threshold": 95}, nil)
	mustStatus(t, rec, 200)
	var activeRerouteRes struct {
		OK        bool             `json:"ok"`
		RuleSet   protocol.RuleSet `json:"rule_set"`
		RuleSetID string           `json:"rule_set_id"`
		Signature string           `json:"signature"`
	}
	decodeJSONBody(t, rec, &activeRerouteRes)
	if !activeRerouteRes.OK || activeRerouteRes.RuleSetID != store.ActiveRuleSetID || activeRerouteRes.Signature == "" ||
		activeRerouteRes.RuleSet.Signature != activeRerouteRes.Signature || activeRerouteRes.RuleSet.KeepThreshold != 95 {
		t.Fatalf("active reroute response wrong: %+v", activeRerouteRes)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d?rule_set_id=%s", protected.ID, defaultRS.ID), nil, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &gotAsset)
	if gotAsset.Status != protocol.StatusKept || !gotAsset.ManualOverride {
		t.Fatalf("manual kept override should survive reroute: %+v", gotAsset)
	}
	d2 := findAssetByFilename(t, e, src.ID, defaultRS.ID, "d2.jpg")
	if d2.Status != protocol.StatusReview {
		t.Fatalf("d2 should become review after reroute, got %q", d2.Status)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets?source_id=%s&rule_set_id=%s&status=kept&page_size=10", src.ID, defaultRS.ID), nil, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &page)
	if page.Total != 1 {
		t.Fatalf("expected only protected kept after reroute, got %d", page.Total)
	}

	// Duplicates.
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/duplicates", nil, nil)
	mustStatus(t, rec, 200)
	var dupRes struct {
		SourceID         string                    `json:"source_id"`
		Groups           []protocol.DuplicateGroup `json:"groups"`
		TotalGroups      int                       `json:"total_groups"`
		DuplicateFiles   int                       `json:"duplicate_files"`
		ReclaimableBytes int64                     `json:"reclaimable_bytes"`
	}
	decodeJSONBody(t, rec, &dupRes)
	if dupRes.TotalGroups != 1 || len(dupRes.Groups) != 1 || dupRes.DuplicateFiles != 2 || dupRes.ReclaimableBytes != int64(len("DUPLICATE-SAME")) {
		t.Fatalf("duplicates: %+v", dupRes)
	}

	// Media stream with Range.
	aAsset := findAssetByFilename(t, e, src.ID, defaultRS.ID, "a.jpg")
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d/media", aAsset.ID), nil, map[string]string{"Range": "bytes=0-3"})
	mustStatus(t, rec, 206)
	if rec.Body.String() != "hell" {
		t.Fatalf("range body=%q", rec.Body.String())
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Range"), "bytes 0-3/") {
		t.Fatalf("content-range=%q", rec.Header().Get("Content-Range"))
	}

	// Settings test-decision.
	rec = e.do("POST", "/api/v1/settings/test-decision", map[string]any{
		"protocol": "native_decision", "endpoint": "http://d1.test/v1/decisions", "model": "m",
	}, nil)
	mustStatus(t, rec, 200)
	var testRes map[string]any
	decodeJSONBody(t, rec, &testRes)
	if testRes["ok"] != true {
		t.Fatalf("test-decision: %+v", testRes)
	}
	if _, ok := testRes["output_tokens"]; ok {
		t.Fatalf("test-decision should omit output_tokens: %+v", testRes)
	}

	col.wait(t, 2*time.Second, func(ev []protocol.SSEEvent) bool {
		seenDecision, seenReroute := false, false
		for _, x := range ev {
			if x.Type == "decision.updated" {
				seenDecision = true
			}
			if x.Type == "ruleset.rerouted" {
				seenReroute = true
			}
		}
		return seenDecision && seenReroute
	})
}

func TestMobileSourceFullFlow(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": "iphone-sim", "kind": "mobile"}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)

	// Sync two assets.
	syncReq := protocol.MobileSyncRequest{
		SeenGeneration: 100,
		Assets: []protocol.MobileAsset{
			{AssetKey: "IMG_0001.JPG", RelPath: "DCIM/IMG_0001.JPG", Filename: "IMG_0001.JPG", MediaType: "image", Size: 1234, Mtime: 1700000000},
			{AssetKey: "IMG_0002.JPG", RelPath: "DCIM/IMG_0002.JPG", Filename: "IMG_0002.JPG", MediaType: "image", Size: 2345, Mtime: 1700000001},
		},
	}
	rec = e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", syncReq, nil)
	mustStatus(t, rec, 200)
	var syncRes protocol.MobileSyncResponse
	decodeJSONBody(t, rec, &syncRes)
	if syncRes.Upserted != 2 || len(syncRes.MissingPreviewAssetIDs) != 2 || len(syncRes.AssetMap) != 2 {
		t.Fatalf("sync response: %+v", syncRes)
	}
	if syncRes.TargetFrameCount != 2 || syncRes.TargetMaxWidth != 512 {
		t.Fatalf("sync response target fields: frames=%d width=%d", syncRes.TargetFrameCount, syncRes.TargetMaxWidth)
	}
	id1 := syncRes.AssetMap["IMG_0001.JPG"].ID
	id2 := syncRes.AssetMap["IMG_0002.JPG"].ID
	if id1 == 0 || id2 == 0 || id1 == id2 {
		t.Fatalf("bad asset ids: %d %d", id1, id2)
	}
	// Raising Hub max_width above 512px must flow to mobile sync targets.
	rec = e.do("PUT", "/api/v1/settings", map[string]any{"max_width": 768}, nil)
	mustStatus(t, rec, 200)
	// Complete sync with same assets should mark zero missing.
	syncReq.Complete = true
	rec = e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", syncReq, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &syncRes)
	if syncRes.MissingMarked != 0 || syncRes.Upserted != 2 {
		t.Fatalf("complete sync: %+v", syncRes)
	}
	if syncRes.TargetFrameCount != 2 || syncRes.TargetMaxWidth != 768 {
		t.Fatalf("sync response target fields after max_width=768: frames=%d width=%d", syncRes.TargetFrameCount, syncRes.TargetMaxWidth)
	}

	// JSON base64 frame upload for asset 1.
	payload := "jpeg-one"
	dataURL := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString([]byte(payload))
	rec = e.do("POST", fmt.Sprintf("/api/v1/mobile/%s/assets/%d/frames", src.ID, id1), map[string]any{
		"frames": []string{dataURL}, "duration": 1.5,
	}, nil)
	mustStatus(t, rec, 200)
	var upRes map[string]any
	decodeJSONBody(t, rec, &upRes)
	if int(upRes["preview_frame_count"].(float64)) != 1 || upRes["preview_key"].(string) == "" {
		t.Fatalf("json upload response: %+v", upRes)
	}

	// Multipart frame upload for asset 2 (two files).
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for i, body := range []string{"jpeg-two-a", "jpeg-two-b"} {
		fw, err := mw.CreateFormFile("frames", fmt.Sprintf("%d.jpg", i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	rec = e.do("POST", fmt.Sprintf("/api/v1/mobile/%s/assets/%d/frames", src.ID, id2), buf.Bytes(), map[string]string{"Content-Type": mw.FormDataContentType()})
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &upRes)
	if int(upRes["preview_frame_count"].(float64)) != 2 {
		t.Fatalf("multipart upload response: %+v", upRes)
	}

	// Asset fields updated.
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d", id1), nil, nil)
	mustStatus(t, rec, 200)
	var a1 protocol.Asset
	decodeJSONBody(t, rec, &a1)
	if a1.PreviewKey == "" || a1.PreviewFrameCount != 1 || a1.Duration != 1.5 {
		t.Fatalf("asset1 preview fields: %+v", a1)
	}

	// Thumb & frames endpoints.
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d/thumb", id1), nil, nil)
	mustStatus(t, rec, 200)
	if rec.Body.String() != payload || rec.Header().Get("Content-Type") != "image/jpeg" || !strings.Contains(rec.Header().Get("Cache-Control"), "private") {
		t.Fatalf("thumb body=%q ct=%q cc=%q", rec.Body.String(), rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"))
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d/frames", id1), nil, nil)
	mustStatus(t, rec, 200)
	var framesRes struct {
		AssetID   int64    `json:"asset_id"`
		MediaType string   `json:"media_type"`
		Duration  float64  `json:"duration"`
		Frames    []string `json:"frames"`
	}
	decodeJSONBody(t, rec, &framesRes)
	if framesRes.AssetID != id1 || framesRes.Duration != 1.5 || len(framesRes.Frames) != 1 || framesRes.Frames[0] != dataURL {
		t.Fatalf("frames response: %+v", framesRes)
	}

	// Run a task for the mobile source using the active workspace rule.
	rec = e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var defaultRS protocol.RuleSet
	decodeJSONBody(t, rec, &defaultRS)
	rec = e.do("POST", "/api/v1/tasks", map[string]any{
		"source_id": src.ID, "rule_set_id": defaultRS.ID,
		"scope": map[string]any{"concurrency": 2},
	}, nil)
	mustStatus(t, rec, 201)
	var task protocol.ScreeningTask
	decodeJSONBody(t, rec, &task)
	done := waitTask(t, e, task.ID, protocol.TaskStatusDone)
	if done.DoneCount != 2 || done.ErrorCount != 0 || done.TotalCount != 2 {
		t.Fatalf("mobile task stats: %+v", done)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets?source_id=%s&rule_set_id=%s&status=kept&page_size=10", src.ID, defaultRS.ID), nil, nil)
	mustStatus(t, rec, 200)
	var page protocol.AssetPage
	decodeJSONBody(t, rec, &page)
	if page.Total != 2 {
		t.Fatalf("expected 2 kept mobile assets, got %d", page.Total)
	}

	// Delete intent create + list + ack.
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/delete-intents", map[string]any{"asset_id": id1, "reason": "duplicate"}, nil)
	mustStatus(t, rec, 201)
	rec = e.do("GET", "/api/v1/mobile/"+src.ID+"/delete-intents?state=pending", nil, nil)
	mustStatus(t, rec, 200)
	var intents []protocol.DeleteIntent
	decodeJSONBody(t, rec, &intents)
	if len(intents) != 1 || intents[0].AssetID != id1 {
		t.Fatalf("pending intents: %+v", intents)
	}
	intentID := intents[0].ID
	rec = e.do("POST", "/api/v1/mobile/"+src.ID+"/delete-intents/ack", map[string]any{
		"acks": []protocol.DeleteIntentAck{{IntentID: intentID, AssetKey: "IMG_0001.JPG", Status: protocol.IntentStateConfirmedDeleted}},
	}, nil)
	mustStatus(t, rec, 200)
	rec = e.do("GET", "/api/v1/mobile/"+src.ID+"/delete-intents?state=pending", nil, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &intents)
	if len(intents) != 0 {
		t.Fatalf("pending intents should be empty: %+v", intents)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d", id1), nil, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &a1)
	if a1.State != protocol.AssetStateDeleted {
		t.Fatalf("acked asset state=%q", a1.State)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets?source_id=%s&rule_set_id=%s&page_size=10", src.ID, defaultRS.ID), nil, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &page)
	if page.Total != 1 {
		t.Fatalf("deleted asset should not appear, total=%d", page.Total)
	}
	col.wait(t, 2*time.Second, func(ev []protocol.SSEEvent) bool {
		for _, x := range ev {
			if x.Type == "mobile.ack" && x.SourceID == src.ID {
				return true
			}
		}
		return false
	})
}

func TestLANAuthAndHealth(t *testing.T) {
	e := newEnv(t, defaultRT(t))

	rec := e.doRemote("GET", "/api/v1/sources", nil, nil, "127.0.0.1:5555")
	mustStatus(t, rec, 200)

	rec = e.doRemote("GET", "/api/v1/sources", nil, nil, "192.168.1.20:5555")
	mustStatus(t, rec, 401)
	var errEnv map[string]any
	decodeJSONBody(t, rec, &errEnv)
	if _, ok := errEnv["error"]; !ok {
		t.Fatalf("401 body: %s", rec.Body.String())
	}

	rec = e.doRemote("GET", "/api/v1/sources", nil, map[string]string{"Authorization": "Bearer secret-token"}, "192.168.1.20:5555")
	mustStatus(t, rec, 200)
	rec = e.doRemote("GET", "/api/v1/sources?token=secret-token", nil, nil, "192.168.1.20:5555")
	mustStatus(t, rec, 200)
	rec = e.doRemote("GET", "/api/v1/sources", nil, map[string]string{"Authorization": "Bearer wrong"}, "192.168.1.20:5555")
	mustStatus(t, rec, 401)

	// /health exempt and does not leak auth token.
	rec = e.doRemote("GET", "/health", nil, nil, "192.168.1.20:5555")
	mustStatus(t, rec, 200)
	var health map[string]any
	decodeJSONBody(t, rec, &health)
	if health["ok"] != true || health["version"] != "1.0.0" || health["magpie"] != "http://magpie.test" || health["auth_required_on_lan"] != true {
		t.Fatalf("health: %+v", health)
	}
	if strings.Contains(rec.Body.String(), "secret-token") || strings.Contains(rec.Body.String(), "auth_token") {
		t.Fatalf("health leaked auth token: %s", rec.Body.String())
	}

	// OPTIONS preflight.
	rec = e.doRemote("OPTIONS", "/api/v1/sources", nil, nil, "192.168.1.20:5555")
	mustStatus(t, rec, 204)
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("missing CORS allow origin")
	}
	if !strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Fatal("missing CORS allow headers")
	}

	// Static resource exempt.
	rec = e.doRemote("GET", "/", nil, nil, "192.168.1.20:5555")
	mustStatus(t, rec, 200)
	if !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("static content-type=%q", rec.Header().Get("Content-Type"))
	}

	// Require auth on localhost.
	e.srv.RequireAuthOnLocalhost = true
	rec = e.doRemote("GET", "/api/v1/sources", nil, nil, "127.0.0.1:5555")
	mustStatus(t, rec, 401)
	rec = e.doRemote("GET", "/api/v1/sources", nil, map[string]string{"Authorization": "Bearer secret-token"}, "127.0.0.1:5555")
	mustStatus(t, rec, 200)
}

func TestProxyForwarding(t *testing.T) {
	var mu sync.Mutex
	var gotPath, gotAuth, gotModel, gotProvider, gotBody string
	rt := rtFunc(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		mu.Lock()
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotModel = r.Header.Get("X-Magpie-Model")
		gotProvider = r.Header.Get("X-Magpie-Provider")
		gotBody = string(b)
		mu.Unlock()
		return httpResp(200, []byte(`{"proxied":true}`), map[string]string{
			"Content-Type": "application/json", "X-Magpie-Model": "out-model", "X-Magpie-Provider": "out-provider",
		}), nil
	})
	e := newEnv(t, rt)
	rec := e.do("POST", "/proxy/v1/chat/completions", map[string]any{"messages": []any{}}, map[string]string{
		"X-Magpie-Model": "in-model", "X-Magpie-Provider": "in-provider",
	})
	mustStatus(t, rec, 200)
	if !strings.Contains(rec.Body.String(), `"proxied":true`) {
		t.Fatalf("proxy body: %s", rec.Body.String())
	}
	if rec.Header().Get("X-Magpie-Model") != "out-model" || rec.Header().Get("X-Magpie-Provider") != "out-provider" {
		t.Fatalf("proxy response headers: %v", rec.Header())
	}
	mu.Lock()
	if gotPath != "/v1/chat/completions" || gotAuth != "Bearer magpie-token" || gotModel != "in-model" || gotProvider != "in-provider" || !strings.Contains(gotBody, "messages") {
		t.Fatalf("proxy upstream request: path=%q auth=%q model=%q provider=%q body=%q", gotPath, gotAuth, gotModel, gotProvider, gotBody)
	}
	mu.Unlock()

	// Caller-provided auth takes precedence over default token.
	rec = e.do("POST", "/proxy/v1/chat/completions", `{"x":1}`, map[string]string{"Authorization": "Bearer caller"})
	mustStatus(t, rec, 200)
	mu.Lock()
	if gotAuth != "Bearer caller" {
		t.Fatalf("caller auth not forwarded: %q", gotAuth)
	}
	mu.Unlock()

	rec = e.do("POST", "/proxy/not-v1", map[string]any{}, nil)
	mustStatus(t, rec, 403)
}

func TestEventsSSE(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "http://example.test/api/v1/events", nil).WithContext(ctx)
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		e.handler.ServeHTTP(rec, req)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	e.broker.Publish(protocol.SSEEvent{Type: "source.scanned", SourceID: "s1"})
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE handler did not stop on context cancel")
	}
	body := rec.Body.String()
	if !strings.Contains(body, "event: connected") || !strings.Contains(body, "event: source.scanned") || !strings.Contains(body, `"source_id":"s1"`) {
		t.Fatalf("SSE body: %s", body)
	}
}

func TestStaticAssetsServed(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	for _, tc := range []struct {
		path string
		ct   string
	}{
		{"/", "text/html"},
		{"/styles.css", "text/css"},
		{"/js/main.js", "javascript"},
	} {
		rec := e.do("GET", tc.path, nil, nil)
		mustStatus(t, rec, 200)
		got := rec.Header().Get("Content-Type")
		if !strings.Contains(got, tc.ct) {
			t.Fatalf("%s content-type=%q want contains %q", tc.path, got, tc.ct)
		}
		if rec.Body.Len() == 0 {
			t.Fatalf("%s returned empty body", tc.path)
		}
	}
	rec := e.do("GET", "/", nil, nil)
	body := rec.Body.String()
	if strings.Contains(body, "http://") || strings.Contains(body, "https://") {
		t.Fatal("index.html must not reference external http(s) resources")
	}
	if !strings.Contains(body, "type=\"module\"") || !strings.Contains(body, "/js/main.js") {
		t.Fatal("index.html missing module entrypoint")
	}
}

func TestPairingQRCode(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	rec := e.do("GET", "/api/v1/settings/pairing-qr?url=http%3A%2F%2F192.168.1.10%3A8787", nil, nil)
	mustStatus(t, rec, 200)
	if got := rec.Header().Get("Content-Type"); !strings.Contains(got, "image/png") {
		t.Fatalf("content-type=%q want image/png", got)
	}
	b := rec.Body.Bytes()
	if len(b) < 8 || string(b[:4]) != "\x89PNG" {
		t.Fatalf("invalid PNG header len=%d", len(b))
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("decode PNG config: %v", err)
	}
	if cfg.Width != 512 || cfg.Height != 512 {
		t.Fatalf("pairing QR size=%dx%d want 512x512", cfg.Width, cfg.Height)
	}
	bad := e.do("GET", "/api/v1/settings/pairing-qr?url=javascript:alert(1)", nil, nil)
	mustStatus(t, bad, 400)
}

func waitForEvents(t *testing.T, col *eventCollector, timeout time.Duration, pred func([]protocol.SSEEvent) bool) []protocol.SSEEvent {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		evs := col.snapshot()
		if pred(evs) {
			return evs
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for SSE events; got %+v", evs)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func eventDataObject(t *testing.T, ev protocol.SSEEvent) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		t.Fatalf("decode SSE data %q: %v", string(ev.Data), err)
	}
	return m
}

func eventsOfType(evs []protocol.SSEEvent, typ, sourceID string) []protocol.SSEEvent {
	out := []protocol.SSEEvent{}
	for _, ev := range evs {
		if ev.Type == typ && (sourceID == "" || ev.SourceID == sourceID) {
			out = append(out, ev)
		}
	}
	return out
}

func TestMobileSyncAggregatesProgressAndEmitsSingleSynced(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	e.srv.MobileSyncIdleDelay = 120 * time.Millisecond
	e.srv.MobileSyncQuickDelay = 40 * time.Millisecond
	e.srv.MobileSyncProgressThrottle = 30 * time.Millisecond
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": "agg-phone", "kind": "mobile"}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)

	syncOne := func(key string) int64 {
		rec := e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", protocol.MobileSyncRequest{
			SeenGeneration: 42,
			Assets: []protocol.MobileAsset{{
				AssetKey: key, RelPath: "DCIM/" + key, Filename: key,
				MediaType: "image", Size: 100, Mtime: 1700000000,
			}},
		}, nil)
		mustStatus(t, rec, 200)
		var resp protocol.MobileSyncResponse
		decodeJSONBody(t, rec, &resp)
		if resp.Upserted != 1 || len(resp.MissingPreviewAssetIDs) != 1 {
			t.Fatalf("sync response: %+v", resp)
		}
		return resp.MissingPreviewAssetIDs[0]
	}
	uploadFrame := func(assetID int64) {
		rec := e.do("POST", fmt.Sprintf("/api/v1/mobile/%s/assets/%d/frames", src.ID, assetID), map[string]any{
			"frames": []string{"data:image/jpeg;base64,AA=="}, "duration": 1,
		}, nil)
		mustStatus(t, rec, 200)
	}

	// Two sync batches + two frame uploads, all inside one aggregation round.
	id1 := syncOne("A.JPG")
	uploadFrame(id1)
	id2 := syncOne("B.JPG")
	uploadFrame(id2)

	// No mobile.synced may fire while activity is still happening.
	time.Sleep(30 * time.Millisecond)
	if n := len(eventsOfType(col.snapshot(), "mobile.synced", src.ID)); n != 0 {
		t.Fatalf("premature mobile.synced while active: %d", n)
	}
	evs := waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		return len(eventsOfType(evs, "mobile.synced", src.ID)) == 1
	})
	if n := len(eventsOfType(evs, "mobile.syncing", src.ID)); n < 1 {
		t.Fatalf("expected mobile.syncing progress events, got %d", n)
	}
	// Wait a bit longer to ensure no duplicate synced event is emitted.
	time.Sleep(140 * time.Millisecond)
	evs = col.snapshot()
	synced := eventsOfType(evs, "mobile.synced", src.ID)
	if len(synced) != 1 {
		t.Fatalf("expected exactly 1 mobile.synced, got %d: %+v", len(synced), synced)
	}
	data := eventDataObject(t, synced[0])
	if data["source_id"] != src.ID || int(data["upserted"].(float64)) != 2 ||
		int(data["uploaded_frames"].(float64)) != 2 || int64(data["missing_marked"].(float64)) != 0 ||
		int(data["total"].(float64)) != 2 {
		t.Fatalf("mobile.synced payload wrong: %+v", data)
	}
}

func TestMobileSyncQuickDelayWhenNoMissingFrames(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	e.srv.MobileSyncIdleDelay = 600 * time.Millisecond
	e.srv.MobileSyncQuickDelay = 40 * time.Millisecond
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": "fast-phone", "kind": "mobile"}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)
	if err := e.srv.Previewer.SaveUploadedFrames("existing-preview", [][]byte{[]byte("jpeg")}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	rec = e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", protocol.MobileSyncRequest{
		SeenGeneration: 43,
		Assets: []protocol.MobileAsset{{
			AssetKey: "fast.jpg", RelPath: "DCIM/fast.jpg", Filename: "fast.jpg",
			MediaType: "image", Size: 100, Mtime: 1700000001,
			PreviewKey: "existing-preview", PreviewFrameCount: 1,
		}},
	}, nil)
	mustStatus(t, rec, 200)
	var resp protocol.MobileSyncResponse
	decodeJSONBody(t, rec, &resp)
	if len(resp.MissingPreviewAssetIDs) != 0 {
		t.Fatalf("expected no missing previews, got %+v", resp)
	}
	evs := waitForEvents(t, col, 300*time.Millisecond, func(evs []protocol.SSEEvent) bool {
		return len(eventsOfType(evs, "mobile.synced", src.ID)) == 1
	})
	elapsed := time.Since(start)
	if elapsed >= 400*time.Millisecond {
		t.Fatalf("quick synced took too long (%v); should use QuickDelay not IdleDelay", elapsed)
	}
	synced := eventsOfType(evs, "mobile.synced", src.ID)
	data := eventDataObject(t, synced[0])
	if int(data["upserted"].(float64)) != 1 || int(data["uploaded_frames"].(float64)) != 0 || int(data["total"].(float64)) != 1 {
		t.Fatalf("quick synced payload wrong: %+v", data)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(eventsOfType(col.snapshot(), "mobile.synced", src.ID)); n != 1 {
		t.Fatalf("expected exactly 1 mobile.synced, got %d", n)
	}
}

func TestSourcesChangedEventsAndDeleteCancelsSyncTimer(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	e.srv.MobileSyncIdleDelay = 150 * time.Millisecond
	e.srv.MobileSyncQuickDelay = 40 * time.Millisecond
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": "evt-phone", "kind": "mobile"}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)
	evs := waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		return len(eventsOfType(evs, "sources.changed", src.ID)) >= 1
	})
	createdEv := eventsOfType(evs, "sources.changed", src.ID)[0]
	createdData := eventDataObject(t, createdEv)
	if createdData["action"] != "created" || createdData["kind"] != "mobile" || createdData["name"] != "evt-phone" {
		t.Fatalf("sources.changed created payload wrong: %+v", createdData)
	}

	rec = e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", protocol.MobileSyncRequest{
		SeenGeneration: 44,
		Assets: []protocol.MobileAsset{{
			AssetKey: "gone.jpg", RelPath: "DCIM/gone.jpg", Filename: "gone.jpg",
			MediaType: "image", Size: 100, Mtime: 1700000002,
		}},
	}, nil)
	mustStatus(t, rec, 200)

	rec = e.do("DELETE", "/api/v1/sources/"+src.ID, nil, nil)
	mustStatus(t, rec, 200)
	evs = waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		return len(eventsOfType(evs, "sources.changed", src.ID)) >= 2
	})
	changed := eventsOfType(evs, "sources.changed", src.ID)
	deletedEv := changed[len(changed)-1]
	deletedData := eventDataObject(t, deletedEv)
	if deletedData["action"] != "deleted" || deletedData["source_id"] != src.ID {
		t.Fatalf("sources.changed deleted payload wrong: %+v", deletedData)
	}
	// The in-flight aggregation timer must have been canceled by delete.
	time.Sleep(220 * time.Millisecond)
	if n := len(eventsOfType(col.snapshot(), "mobile.synced", src.ID)); n != 0 {
		t.Fatalf("deleted source emitted mobile.synced after timer cancel: %d", n)
	}
}

func TestServerCloseStopsMobileSyncTimers(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	e.srv.MobileSyncIdleDelay = 80 * time.Millisecond
	e.srv.MobileSyncQuickDelay = 40 * time.Millisecond
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": "close-phone", "kind": "mobile"}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)
	rec = e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", protocol.MobileSyncRequest{
		SeenGeneration: 45,
		Assets: []protocol.MobileAsset{{
			AssetKey: "close.jpg", RelPath: "DCIM/close.jpg", Filename: "close.jpg",
			MediaType: "image", Size: 100, Mtime: 1700000003,
		}},
	}, nil)
	mustStatus(t, rec, 200)

	e.srv.Close()
	if err := e.st.Close(); err != nil {
		t.Fatalf("close store after server Close: %v", err)
	}
	time.Sleep(160 * time.Millisecond)
	if n := len(eventsOfType(col.snapshot(), "mobile.synced", src.ID)); n != 0 {
		t.Fatalf("Close did not stop in-flight timer: got %d mobile.synced", n)
	}
	e.srv.Close() // idempotent
}

func TestMobileSyncDeviceMismatchRejectsSourceAndKeepsAssets(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": "old-phone", "kind": "mobile"}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)

	// First phone binds the previously unowned source to device-a.
	rec = e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", protocol.MobileSyncRequest{
		SeenGeneration: 101,
		Assets: []protocol.MobileAsset{{
			AssetKey: "a.jpg", RelPath: "DCIM/a.jpg", Filename: "a.jpg",
			MediaType: "image", Size: 100, Mtime: 1700000001,
		}},
		DeviceInfo: map[string]any{"name": "old-phone", "device_id": "device-aaaa"},
	}, nil)
	mustStatus(t, rec, 200)

	rec = e.do("GET", "/api/v1/sources/"+src.ID, nil, nil)
	mustStatus(t, rec, 200)
	var bound protocol.Source
	decodeJSONBody(t, rec, &bound)
	if deviceIDFromInfo(bound.DeviceInfo) != "device-aaaa" {
		t.Fatalf("source was not bound to first device: %+v", bound.DeviceInfo)
	}

	// A second phone trying the same source must get 409 before any asset
	// upsert or MarkMissing runs.
	rec = e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", protocol.MobileSyncRequest{
		SeenGeneration: 102,
		Complete:       true,
		Assets: []protocol.MobileAsset{{
			AssetKey: "b.jpg", RelPath: "DCIM/b.jpg", Filename: "b.jpg",
			MediaType: "image", Size: 200, Mtime: 1700000002,
		}},
		DeviceInfo: map[string]any{"name": "other-phone", "device_id": "device-bbbb"},
	}, nil)
	mustStatus(t, rec, 409)
	var env protocol.ErrorEnvelope
	decodeJSONBody(t, rec, &env)
	if env.Error.Type != "source_device_mismatch" || env.Error.Message != "该手机源已绑定到其他设备，请重新同步以创建独立手机源" {
		t.Fatalf("unexpected mismatch error: %+v", env.Error)
	}

	rec = e.do("GET", "/api/v1/assets?source_id="+src.ID+"&state=active&page_size=100", nil, nil)
	mustStatus(t, rec, 200)
	var active protocol.AssetPage
	decodeJSONBody(t, rec, &active)
	if active.Total != 1 || len(active.Items) != 1 || active.Items[0].Filename != "a.jpg" {
		t.Fatalf("first phone asset should remain active and second phone asset must not be written: %+v", active)
	}
	rec = e.do("GET", "/api/v1/assets?source_id="+src.ID+"&state=missing&page_size=100", nil, nil)
	mustStatus(t, rec, 200)
	var missing protocol.AssetPage
	decodeJSONBody(t, rec, &missing)
	if missing.Total != 0 {
		t.Fatalf("conflicting complete sync must not mark assets missing: %+v", missing)
	}

	rec = e.do("GET", "/api/v1/sources/"+src.ID, nil, nil)
	mustStatus(t, rec, 200)
	var after protocol.Source
	decodeJSONBody(t, rec, &after)
	if after.Name != "old-phone" || deviceIDFromInfo(after.DeviceInfo) != "device-aaaa" {
		t.Fatalf("conflicting sync mutated source metadata: %+v", after)
	}
}

func TestMobileSyncRenamesSourcePublishesSSEAndPreservesDeviceID(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": "initial-name", "kind": "mobile"}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)

	// First sync binds device_id without renaming the source.
	rec = e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", protocol.MobileSyncRequest{
		SeenGeneration: 201,
		Assets: []protocol.MobileAsset{{
			AssetKey: "rename.jpg", RelPath: "DCIM/rename.jpg", Filename: "rename.jpg",
			MediaType: "image", Size: 100, Mtime: 1700000010,
		}},
		DeviceInfo: map[string]any{"name": "initial-name", "device_id": "device-aaaa"},
	}, nil)
	mustStatus(t, rec, 200)

	// Old-style request without device_id sends a new name: rename must sync
	// and broadcast sources.changed, while the existing device_id stays intact.
	rec = e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", protocol.MobileSyncRequest{
		SeenGeneration: 202,
		DeviceInfo:     map[string]any{"name": "  新手机名  "},
	}, nil)
	mustStatus(t, rec, 200)

	rec = e.do("GET", "/api/v1/sources/"+src.ID, nil, nil)
	mustStatus(t, rec, 200)
	var renamed protocol.Source
	decodeJSONBody(t, rec, &renamed)
	if renamed.Name != "新手机名" {
		t.Fatalf("source name=%q want 新手机名", renamed.Name)
	}
	if deviceIDFromInfo(renamed.DeviceInfo) != "device-aaaa" {
		t.Fatalf("old client without device_id erased existing device_id: %+v", renamed.DeviceInfo)
	}

	evs := waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		for _, ev := range eventsOfType(evs, "sources.changed", src.ID) {
			var data map[string]any
			if json.Unmarshal(ev.Data, &data) == nil && data["action"] == "updated" && data["name"] == "新手机名" {
				return true
			}
		}
		return false
	})
	var updated map[string]any
	for _, ev := range eventsOfType(evs, "sources.changed", src.ID) {
		var data map[string]any
		if json.Unmarshal(ev.Data, &data) == nil && data["action"] == "updated" {
			updated = data
			break
		}
	}
	if updated["source_id"] != src.ID || updated["action"] != "updated" || updated["kind"] != "mobile" || updated["name"] != "新手机名" {
		t.Fatalf("sources.changed updated payload wrong: %+v", updated)
	}
}

func setupMobileAsset(t *testing.T, e *testEnv, name, key string, mediaType string, fingerprint string) (protocol.Source, int64) {
	t.Helper()
	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": name, "kind": "mobile"}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)
	rec = e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", protocol.MobileSyncRequest{
		SeenGeneration: 91,
		Assets: []protocol.MobileAsset{{
			AssetKey: key, RelPath: "DCIM/" + key, Filename: key,
			MediaType: mediaType, Size: 1000, Mtime: 1700000000, Fingerprint: fingerprint,
		}},
	}, nil)
	mustStatus(t, rec, 200)
	var syncRes protocol.MobileSyncResponse
	decodeJSONBody(t, rec, &syncRes)
	assetID := syncRes.AssetMap[key].ID
	if assetID == 0 {
		t.Fatalf("missing synced asset id: %+v", syncRes)
	}
	return src, assetID
}

func TestMobilePresenceAndStreamAvailability(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)
	src, assetID := setupMobileAsset(t, e, "presence-phone", "p.mp4", "video", "fp-presence")

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "http://example.test/api/v1/events?client=mobile&source_id="+src.ID, nil).WithContext(ctx)
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		e.handler.ServeHTTP(rec, req)
		close(done)
	}()
	evs := waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		list := eventsOfType(evs, "mobile.presence", src.ID)
		if len(list) == 0 {
			return false
		}
		data := eventDataObject(t, list[len(list)-1])
		return data["online"] == true
	})
	_ = evs
	rec = e.do("GET", "/api/v1/sources", nil, nil)
	mustStatus(t, rec, 200)
	var sources []protocol.Source
	decodeJSONBody(t, rec, &sources)
	foundOnline := false
	for _, s := range sources {
		if s.ID == src.ID && s.Online {
			foundOnline = true
		}
	}
	if !foundOnline {
		t.Fatalf("source should report online: %+v", sources)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d", assetID), nil, nil)
	mustStatus(t, rec, 200)
	var detail protocol.Asset
	decodeJSONBody(t, rec, &detail)
	if !detail.StreamAvailable {
		t.Fatal("mobile asset should report stream_available while online")
	}

	// Offline after SSE disconnect.
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("mobile SSE handler did not stop")
	}
	waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		list := eventsOfType(evs, "mobile.presence", src.ID)
		if len(list) == 0 {
			return false
		}
		data := eventDataObject(t, list[len(list)-1])
		return data["online"] == false
	})
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d", assetID), nil, nil)
	mustStatus(t, rec, 200)
	detail = protocol.Asset{}
	decodeJSONBody(t, rec, &detail)
	if detail.StreamAvailable {
		t.Fatal("mobile asset should not be stream_available while offline")
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d/media", assetID), nil, nil)
	mustStatus(t, rec, 503)
	if !strings.Contains(rec.Body.String(), "mobile_offline") {
		t.Fatalf("offline media body: %s", rec.Body.String())
	}
}

func TestMobileStreamingProxyGETHEADRangeETagAndCancel(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)
	src, assetID := setupMobileAsset(t, e, "stream-phone", "clip.mp4", "video", "fp-stream")
	payload := make([]byte, 1000)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	// Directly register a phone connection for streaming tests.
	e.srv.registerMobileConn(src.ID)
	registered := true
	defer func() {
		if registered {
			e.srv.unregisterMobileConn(src.ID)
		}
	}()
	streamReqCount := func() int {
		return len(eventsOfType(col.snapshot(), "media.stream_request", src.ID))
	}
	lastStreamReq := func() (protocol.SSEEvent, map[string]any) {
		evs := eventsOfType(col.snapshot(), "media.stream_request", src.ID)
		if len(evs) == 0 {
			t.Fatal("no media.stream_request event")
		}
		ev := evs[len(evs)-1]
		return ev, eventDataObject(t, ev)
	}

	// 1) Full GET 200.
	mediaCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		mediaCh <- e.do("GET", fmt.Sprintf("/api/v1/assets/%d/media", assetID), nil, nil)
	}()
	waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		return len(eventsOfType(evs, "media.stream_request", src.ID)) >= 1
	})
	_, reqData := lastStreamReq()
	streamID, _ := reqData["stream_id"].(string)
	if streamID == "" || reqData["asset_key"] != "clip.mp4" || reqData["method"] != "GET" || reqData["range"] != "" {
		t.Fatalf("stream request payload wrong: %+v", reqData)
	}
	pushRec := e.do("POST", fmt.Sprintf("/api/v1/mobile/%s/streams/%s", src.ID, streamID), payload, map[string]string{
		"Content-Type":            "application/octet-stream",
		"X-Stream-Status":         "200",
		"X-Stream-Content-Type":   "video/mp4",
		"X-Stream-Content-Length": "1000",
		"X-Stream-Accept-Ranges":  "bytes",
	})
	mustStatus(t, pushRec, 200)
	mediaRec := <-mediaCh
	mustStatus(t, mediaRec, 200)
	if !bytes.Equal(mediaRec.Body.Bytes(), payload) {
		t.Fatalf("full GET body mismatch len=%d", mediaRec.Body.Len())
	}
	if mediaRec.Header().Get("Content-Length") != "1000" || mediaRec.Header().Get("Accept-Ranges") != "bytes" ||
		!strings.Contains(mediaRec.Header().Get("Content-Type"), "video/mp4") ||
		mediaRec.Header().Get("ETag") == "" || !strings.Contains(mediaRec.Header().Get("Cache-Control"), "max-age=60") {
		t.Fatalf("full GET headers wrong: %+v", mediaRec.Header())
	}

	// 2) Range GET 206.
	go func() {
		mediaCh <- e.do("GET", fmt.Sprintf("/api/v1/assets/%d/media", assetID), nil, map[string]string{"Range": "bytes=100-199"})
	}()
	waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		return len(eventsOfType(evs, "media.stream_request", src.ID)) >= 2
	})
	_, reqData = lastStreamReq()
	if reqData["range"] != "bytes=100-199" || reqData["method"] != "GET" {
		t.Fatalf("range stream request wrong: %+v", reqData)
	}
	streamID, _ = reqData["stream_id"].(string)
	pushRec = e.do("POST", fmt.Sprintf("/api/v1/mobile/%s/streams/%s", src.ID, streamID), payload[100:200], map[string]string{
		"Content-Type":            "application/octet-stream",
		"X-Stream-Status":         "206",
		"X-Stream-Content-Type":   "video/mp4",
		"X-Stream-Content-Length": "100",
		"X-Stream-Content-Range":  "bytes 100-199/1000",
		"X-Stream-Accept-Ranges":  "bytes",
	})
	mustStatus(t, pushRec, 200)
	mediaRec = <-mediaCh
	mustStatus(t, mediaRec, 206)
	if !bytes.Equal(mediaRec.Body.Bytes(), payload[100:200]) {
		t.Fatalf("range body mismatch len=%d", mediaRec.Body.Len())
	}
	if mediaRec.Header().Get("Content-Range") != "bytes 100-199/1000" || mediaRec.Header().Get("Content-Length") != "100" ||
		!strings.Contains(mediaRec.Header().Get("Cache-Control"), "max-age=60") {
		t.Fatalf("range headers wrong: %+v", mediaRec.Header())
	}

	// 3) HEAD with Range headers only (no body).
	go func() {
		mediaCh <- e.do("HEAD", fmt.Sprintf("/api/v1/assets/%d/media", assetID), nil, map[string]string{"Range": "bytes=10-19"})
	}()
	waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		return len(eventsOfType(evs, "media.stream_request", src.ID)) >= 3
	})
	_, reqData = lastStreamReq()
	if reqData["method"] != "HEAD" || reqData["range"] != "bytes=10-19" {
		t.Fatalf("HEAD stream request wrong: %+v", reqData)
	}
	streamID, _ = reqData["stream_id"].(string)
	pushRec = e.do("POST", fmt.Sprintf("/api/v1/mobile/%s/streams/%s", src.ID, streamID), nil, map[string]string{
		"X-Stream-Status":         "206",
		"X-Stream-Content-Type":   "video/mp4",
		"X-Stream-Content-Length": "10",
		"X-Stream-Content-Range":  "bytes 10-19/1000",
		"X-Stream-Accept-Ranges":  "bytes",
		"X-Stream-No-Body":        "1",
	})
	mustStatus(t, pushRec, 200)
	mediaRec = <-mediaCh
	mustStatus(t, mediaRec, 206)
	if mediaRec.Body.Len() != 0 || mediaRec.Header().Get("Content-Range") != "bytes 10-19/1000" || mediaRec.Header().Get("Content-Length") != "10" {
		t.Fatalf("HEAD response wrong body=%d headers=%+v", mediaRec.Body.Len(), mediaRec.Header())
	}

	// 4) Non-Range ETag 304 shortcut must not emit media.stream_request.
	before := streamReqCount()
	rec := e.do("GET", fmt.Sprintf("/api/v1/assets/%d/media", assetID), nil, map[string]string{"If-None-Match": `"fp-stream"`})
	mustStatus(t, rec, 304)
	if rec.Header().Get("ETag") != `"fp-stream"` || !strings.Contains(rec.Header().Get("Cache-Control"), "max-age=300") {
		t.Fatalf("304 headers wrong: %+v", rec.Header())
	}
	if after := streamReqCount(); after != before {
		t.Fatalf("ETag 304 woke phone: stream requests %d -> %d", before, after)
	}

	// 5) Browser abort while waiting -> media.stream_cancel published, stream removed.
	before = streamReqCount()
	reqCtx, cancelReq := context.WithCancel(context.Background())
	abortReq := httptest.NewRequest("GET", fmt.Sprintf("http://example.test/api/v1/assets/%d/media", assetID), nil).WithContext(reqCtx)
	abortReq.RemoteAddr = "127.0.0.1:12345"
	abortRec := httptest.NewRecorder()
	abortDone := make(chan struct{})
	go func() {
		e.handler.ServeHTTP(abortRec, abortReq)
		close(abortDone)
	}()
	waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		return len(eventsOfType(evs, "media.stream_request", src.ID)) >= before+1
	})
	_, reqData = lastStreamReq()
	abortStreamID := reqData["stream_id"].(string)
	cancelReq()
	select {
	case <-abortDone:
	case <-time.After(2 * time.Second):
		t.Fatal("aborted media handler did not return")
	}
	evs := waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		for _, ev := range eventsOfType(evs, "media.stream_cancel", src.ID) {
			data := eventDataObject(t, ev)
			if data["stream_id"] == abortStreamID {
				return true
			}
		}
		return false
	})
	_ = evs
	// Push after cancel is 410 Gone.
	late := e.do("POST", fmt.Sprintf("/api/v1/mobile/%s/streams/%s", src.ID, abortStreamID), []byte("x"), map[string]string{
		"Content-Type": "application/octet-stream", "X-Stream-Status": "200", "X-Stream-No-Body": "1",
	})
	mustStatus(t, late, 410)

	// 6) Disconnect during pending request fails fast with offline 503.
	before = streamReqCount()
	pendingCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		pendingCh <- e.do("GET", fmt.Sprintf("/api/v1/assets/%d/media", assetID), nil, nil)
	}()
	waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		return len(eventsOfType(evs, "media.stream_request", src.ID)) >= before+1
	})
	e.srv.unregisterMobileConn(src.ID)
	registered = false
	select {
	case pendingRec := <-pendingCh:
		mustStatus(t, pendingRec, 503)
		if !strings.Contains(pendingRec.Body.String(), "mobile_offline") {
			t.Fatalf("pending offline body: %s", pendingRec.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending stream was not failed on offline")
	}
}

func TestOnlySingleBuiltinTemplateAndBuiltinsAreReadOnly(t *testing.T) {
	e := newEnv(t, defaultRT(t))

	rec := e.do("GET", "/api/v1/rulesets", nil, nil)
	mustStatus(t, rec, 200)
	var templates []protocol.RuleSet
	decodeJSONBody(t, rec, &templates)
	if len(templates) != 1 {
		t.Fatalf("expected exactly 1 built-in template, got %+v", templates)
	}
	builtin := templates[0]
	if builtin.ID != "builtin-phone-screenshot" || builtin.Name != "手机截屏" || builtin.Brief != "手机截屏" ||
		!builtin.IsBuiltin || builtin.KeepThreshold != 75 || builtin.RejectThreshold != 35 || builtin.ExcludeThreshold != 65 {
		t.Fatalf("builtin template metadata mismatch: %+v", builtin)
	}
	wantChecks := []struct{ id, name, label, typ, tag string }{
		{"matches_brief", "matches_brief", "核心匹配", "yesno", ""},
		{"is_phone_screenshot", "is_phone_screenshot", "是否为手机系统截屏（含状态栏/界面元素）而非拍摄屏幕或普通照片", "yesno", ""},
		{"vertical_phone_ratio", "vertical_phone_ratio", "是否符合手机竖屏比例（约 9:16 及以上的窄长画幅）", "yesno", ""},
		{"has_status_bar", "has_status_bar", "顶部是否可见状态栏（时间、信号、电量等）", "yesno", ""},
		{"has_app_ui", "has_app_ui", "画面是否包含手机 App/系统界面元素（导航栏、按钮、图标、文字）", "yesno", ""},
		{"ui_legibility", "ui_legibility", "界面文字与图标的清晰可读程度", "score", ""},
		{"moire_or_reflection", "moire_or_reflection", "是否为翻拍屏幕（存在摩尔纹、反光、倾斜）需排除", "exclude", "MOIRE"},
		{"watermark_or_crop", "watermark_or_crop", "存在水印、遮挡、被裁切截断或大面积空白需排除", "exclude", "WATERMARK"},
	}
	if len(builtin.Checks) != len(wantChecks) {
		t.Fatalf("builtin checks=%d want %d: %+v", len(builtin.Checks), len(wantChecks), builtin.Checks)
	}
	for i, w := range wantChecks {
		c := builtin.Checks[i]
		if c.ID != w.id || c.Name != w.name || c.Label != w.label || c.Type != w.typ || c.Tag != w.tag || !c.Enabled {
			t.Fatalf("builtin check %d mismatch: got=%+v want=%+v", i, c, w)
		}
	}

	// Active workspace rule is seeded from the builtin but hidden from templates.
	rec = e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var active protocol.RuleSet
	decodeJSONBody(t, rec, &active)
	if active.ID != store.ActiveRuleSetID || active.Name != "当前筛选规则" || active.IsBuiltin || active.Brief != "手机截屏" || len(active.Checks) != 8 || active.Signature == "" {
		t.Fatalf("seeded active rule mismatch: %+v", active)
	}

	// Builtin template cannot be updated.
	rec = e.do("PUT", "/api/v1/rulesets/"+builtin.ID, map[string]any{
		"name": "hacked", "brief": "hacked",
		"checks":         []map[string]any{{"name": "matches_brief", "label": "x", "type": "yesno", "enabled": true}},
		"keep_threshold": 90,
	}, nil)
	mustStatus(t, rec, 409)
	var conflictErr struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	decodeJSONBody(t, rec, &conflictErr)
	if conflictErr.Error.Type != "conflict" || conflictErr.Error.Message != "内置模板不可修改，请修改当前筛选规则或另存为新模板" {
		t.Fatalf("unexpected builtin update conflict body: %+v", conflictErr)
	}
	rec = e.do("GET", "/api/v1/rulesets/"+builtin.ID, nil, nil)
	mustStatus(t, rec, 200)
	var afterUpdate protocol.RuleSet
	decodeJSONBody(t, rec, &afterUpdate)
	if afterUpdate.Name != builtin.Name || afterUpdate.Brief != builtin.Brief || afterUpdate.KeepThreshold != 75 ||
		afterUpdate.Signature != builtin.Signature || len(afterUpdate.Checks) != 8 {
		t.Fatalf("builtin template mutated after rejected update: %+v", afterUpdate)
	}

	// Builtin template cannot be rerouted.
	rec = e.do("POST", "/api/v1/rulesets/"+builtin.ID+"/reroute", map[string]any{"keep_threshold": 90}, nil)
	mustStatus(t, rec, 409)
	conflictErr = struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}{}
	decodeJSONBody(t, rec, &conflictErr)
	if conflictErr.Error.Type != "conflict" || conflictErr.Error.Message != "内置模板不可修改，请修改当前筛选规则或另存为新模板" {
		t.Fatalf("unexpected builtin reroute conflict body: %+v", conflictErr)
	}
	rec = e.do("GET", "/api/v1/rulesets/"+builtin.ID, nil, nil)
	afterUpdate = protocol.RuleSet{}
	decodeJSONBody(t, rec, &afterUpdate)
	if afterUpdate.KeepThreshold != 75 || afterUpdate.Signature != builtin.Signature {
		t.Fatalf("builtin template mutated after rejected reroute: %+v", afterUpdate)
	}

	// Missing rulesets return 404 on update and reroute.
	rec = e.do("PUT", "/api/v1/rulesets/nonexistent-ruleset", map[string]any{"keep_threshold": 80}, nil)
	mustStatus(t, rec, 404)
	rec = e.do("POST", "/api/v1/rulesets/nonexistent-ruleset/reroute", map[string]any{"keep_threshold": 80}, nil)
	mustStatus(t, rec, 404)

	// Builtin template and active workspace rule cannot be deleted.
	rec = e.do("DELETE", "/api/v1/rulesets/"+builtin.ID, nil, nil)
	mustStatus(t, rec, 409)
	rec = e.do("GET", "/api/v1/rulesets/"+builtin.ID, nil, nil)
	mustStatus(t, rec, 200)
	rec = e.do("DELETE", "/api/v1/rulesets/"+store.ActiveRuleSetID, nil, nil)
	mustStatus(t, rec, 409)
	rec = e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
}

func TestActiveRuleAndTemplateIsolation(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	rec := e.do("POST", "/api/v1/rulesets", map[string]any{
		"name": "我的模板", "brief": "旅行",
		"checks":         []map[string]any{{"name": "matches_brief", "label": "核心匹配", "type": "yesno", "enabled": true}},
		"keep_threshold": 70, "reject_threshold": 30, "exclude_threshold": 60,
	}, nil)
	mustStatus(t, rec, 201)
	var custom protocol.RuleSet
	decodeJSONBody(t, rec, &custom)

	rec = e.do("GET", "/api/v1/rulesets/builtin-phone-screenshot", nil, nil)
	mustStatus(t, rec, 200)
	var builtinBefore protocol.RuleSet
	decodeJSONBody(t, rec, &builtinBefore)
	rec = e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var activeBefore protocol.RuleSet
	decodeJSONBody(t, rec, &activeBefore)

	updated := protocol.RuleSet{
		ID: "should-be-ignored", Name: "", Brief: "自定义当前规则",
		Checks: []protocol.Check{
			{Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true},
			{Name: "custom_new", Label: "新检测项", Type: protocol.CheckTypeYesNo, Enabled: true},
		},
		KeepThreshold: 80, RejectThreshold: 30, ExcludeThreshold: 60,
	}
	rec = e.do("PUT", "/api/v1/active-rule", updated, nil)
	mustStatus(t, rec, 200)
	var activeAfter protocol.RuleSet
	decodeJSONBody(t, rec, &activeAfter)
	if activeAfter.ID != store.ActiveRuleSetID || activeAfter.Name != "当前筛选规则" || activeAfter.IsBuiltin ||
		activeAfter.Brief != "自定义当前规则" || len(activeAfter.Checks) != 2 || activeAfter.KeepThreshold != 80 ||
		activeAfter.Signature == activeBefore.Signature {
		t.Fatalf("active rule update mismatch: %+v", activeAfter)
	}

	// SSE active_rule.updated emitted with new signature.
	evs := waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		for _, ev := range eventsOfType(evs, "active_rule.updated", "") {
			data := eventDataObject(t, ev)
			if data["signature"] == activeAfter.Signature {
				return true
			}
		}
		return false
	})
	for _, ev := range eventsOfType(evs, "active_rule.updated", "") {
		data := eventDataObject(t, ev)
		if data["signature"] == activeAfter.Signature {
			if data["rule_set_id"] != store.ActiveRuleSetID || data["rule_signature"] != activeAfter.Signature {
				t.Fatalf("active_rule.updated payload wrong: %+v", data)
			}
			break
		}
	}

	// Builtin and custom template remain untouched; active row stays hidden from list.
	rec = e.do("GET", "/api/v1/rulesets/builtin-phone-screenshot", nil, nil)
	mustStatus(t, rec, 200)
	var builtinAfter protocol.RuleSet
	decodeJSONBody(t, rec, &builtinAfter)
	if builtinAfter.Brief != builtinBefore.Brief || builtinAfter.Signature != builtinBefore.Signature ||
		builtinAfter.KeepThreshold != builtinBefore.KeepThreshold || len(builtinAfter.Checks) != len(builtinBefore.Checks) {
		t.Fatalf("builtin template changed after active-rule edit: before=%+v after=%+v", builtinBefore, builtinAfter)
	}
	rec = e.do("GET", "/api/v1/rulesets/"+custom.ID, nil, nil)
	mustStatus(t, rec, 200)
	var customAfter protocol.RuleSet
	decodeJSONBody(t, rec, &customAfter)
	if customAfter.Brief != custom.Brief || customAfter.Signature != custom.Signature ||
		customAfter.KeepThreshold != 70 || len(customAfter.Checks) != 1 {
		t.Fatalf("custom template changed after active-rule edit: before=%+v after=%+v", custom, customAfter)
	}
	rec = e.do("GET", "/api/v1/rulesets", nil, nil)
	mustStatus(t, rec, 200)
	var list []protocol.RuleSet
	decodeJSONBody(t, rec, &list)
	if len(list) != 2 {
		t.Fatalf("template list must not include active rule: %+v", list)
	}
	for _, item := range list {
		if item.ID == store.ActiveRuleSetID {
			t.Fatalf("active workspace rule leaked into template list: %+v", list)
		}
	}

	// All checks disabled must return 400 without persisting.
	bad := map[string]any{
		"brief":          "全停用",
		"checks":         []map[string]any{{"name": "matches_brief", "label": "核心匹配", "type": "yesno", "enabled": false}},
		"keep_threshold": 80, "reject_threshold": 30, "exclude_threshold": 60,
	}
	rec = e.do("PUT", "/api/v1/active-rule", bad, nil)
	mustStatus(t, rec, 400)
	var env protocol.ErrorEnvelope
	decodeJSONBody(t, rec, &env)
	if !strings.Contains(env.Error.Message, "至少需要启用 1 个检测项") {
		t.Fatalf("all-disabled error message=%q", env.Error.Message)
	}
	rec = e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var stillActive protocol.RuleSet
	decodeJSONBody(t, rec, &stillActive)
	if stillActive.Signature != activeAfter.Signature || stillActive.Brief != activeAfter.Brief {
		t.Fatalf("rejected all-disabled update mutated active rule: %+v", stillActive)
	}
}

func TestForceFalseReevaluatesAllAfterApplyingNewChecks(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	root := t.TempDir()
	for _, name := range []string{"one.jpg", "two.jpg"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("img-"+name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": "local-reeval", "kind": "local", "root_path": root}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/scan", nil, nil)
	mustStatus(t, rec, 200)

	rec = e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var active1 protocol.RuleSet
	decodeJSONBody(t, rec, &active1)

	// First screening task populates decisions for the current signature.
	rec = e.do("POST", "/api/v1/tasks", map[string]any{
		"source_id": src.ID, "rule_set_id": store.ActiveRuleSetID, "rule_signature": active1.Signature,
		"scope": map[string]any{"concurrency": 2, "force": false},
	}, nil)
	mustStatus(t, rec, 201)
	var task1 protocol.ScreeningTask
	decodeJSONBody(t, rec, &task1)
	done1 := waitTask(t, e, task1.ID, protocol.TaskStatusDone)
	if done1.DoneCount != 2 || done1.TotalCount != 2 || done1.ErrorCount != 0 {
		t.Fatalf("first task stats: %+v", done1)
	}

	// Apply new checks; its signature changes, so a force=false task must
	// automatically evaluate all assets again with no stale pending decision.
	next := active1
	next.Brief = "手机截屏新版"
	next.Checks = append([]protocol.Check(nil), active1.Checks...)
	next.Checks = append(next.Checks, protocol.Check{Name: "new_extra", Label: "新增检测项", Type: protocol.CheckTypeYesNo, Enabled: true})
	rec = e.do("PUT", "/api/v1/active-rule", next, nil)
	mustStatus(t, rec, 200)
	var active2 protocol.RuleSet
	decodeJSONBody(t, rec, &active2)
	if active2.Signature == active1.Signature || len(active2.Checks) != len(active1.Checks)+1 {
		t.Fatalf("new active rule not applied: %+v", active2)
	}

	rec = e.do("POST", "/api/v1/tasks", map[string]any{
		"source_id": src.ID, "rule_set_id": store.ActiveRuleSetID, "rule_signature": active2.Signature,
		"scope": map[string]any{"concurrency": 2, "force": false},
	}, nil)
	mustStatus(t, rec, 201)
	var task2 protocol.ScreeningTask
	decodeJSONBody(t, rec, &task2)
	done2 := waitTask(t, e, task2.ID, protocol.TaskStatusDone)
	if done2.RuleSignature != active2.Signature || done2.DoneCount != 2 || done2.TotalCount != 2 || done2.ErrorCount != 0 {
		t.Fatalf("force=false task after new checks did not reevaluate all assets: %+v", done2)
	}

	rec = e.do("GET", "/api/v1/assets?source_id="+src.ID+"&page_size=10", nil, nil)
	mustStatus(t, rec, 200)
	var page protocol.AssetPage
	decodeJSONBody(t, rec, &page)
	if len(page.Items) != 2 {
		t.Fatalf("assets=%d want 2", len(page.Items))
	}
	for _, item := range page.Items {
		rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d", item.ID), nil, nil)
		mustStatus(t, rec, 200)
		var detail protocol.Asset
		decodeJSONBody(t, rec, &detail)
		if detail.Decision == nil || detail.Decision.RuleSignature != active2.Signature || detail.Status == protocol.StatusPending {
			t.Fatalf("asset detail not evaluated under new active rule: %+v", detail)
		}
		if _, ok := detail.Decision.Scores["new_extra"]; !ok {
			t.Fatalf("new check score missing in decision: %+v", detail.Decision.Scores)
		}
	}
}

func TestCreateTaskRejectsStaleRuleSignature(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	root := t.TempDir()
	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": "local-stale", "kind": "local", "root_path": root}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)

	rec = e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var oldActive protocol.RuleSet
	decodeJSONBody(t, rec, &oldActive)
	next := oldActive
	next.Brief = "更新后的规则"
	rec = e.do("PUT", "/api/v1/active-rule", next, nil)
	mustStatus(t, rec, 200)
	var newActive protocol.RuleSet
	decodeJSONBody(t, rec, &newActive)

	rec = e.do("POST", "/api/v1/tasks", map[string]any{
		"source_id": src.ID, "rule_set_id": store.ActiveRuleSetID, "rule_signature": oldActive.Signature,
		"scope": map[string]any{"concurrency": 1},
	}, nil)
	mustStatus(t, rec, 409)
	var env protocol.ErrorEnvelope
	decodeJSONBody(t, rec, &env)
	if env.Error.Type != "rule_signature_mismatch" {
		t.Fatalf("stale signature error type=%q message=%q", env.Error.Type, env.Error.Message)
	}
	rec = e.do("GET", "/api/v1/tasks?source_id="+src.ID, nil, nil)
	mustStatus(t, rec, 200)
	var tasks []protocol.ScreeningTask
	decodeJSONBody(t, rec, &tasks)
	if len(tasks) != 0 {
		t.Fatalf("stale task must not be created: %+v", tasks)
	}

	rec = e.do("POST", "/api/v1/tasks", map[string]any{
		"source_id": src.ID, "rule_set_id": store.ActiveRuleSetID, "rule_signature": newActive.Signature,
		"scope": map[string]any{"concurrency": 1},
	}, nil)
	mustStatus(t, rec, 201)
	var task protocol.ScreeningTask
	decodeJSONBody(t, rec, &task)
	if task.RuleSignature != newActive.Signature || task.Scope.RuleSnapshot == nil ||
		task.Scope.RuleSnapshot.Signature != newActive.Signature || task.Scope.RuleSnapshot.Brief != newActive.Brief ||
		len(task.Scope.RuleSnapshot.Checks) != len(newActive.Checks) {
		t.Fatalf("created task missing rule snapshot: %+v", task)
	}
	rec = e.do("GET", "/api/v1/tasks/"+task.ID, nil, nil)
	mustStatus(t, rec, 200)
	var persisted protocol.ScreeningTask
	decodeJSONBody(t, rec, &persisted)
	if persisted.Scope.RuleSnapshot == nil || persisted.Scope.RuleSnapshot.Signature != newActive.Signature ||
		persisted.Scope.RuleSnapshot.Brief != newActive.Brief {
		t.Fatalf("persisted task snapshot mismatch: %+v", persisted)
	}
	_ = waitTask(t, e, task.ID, protocol.TaskStatusDone)
}

func createLocalSourceWithFiles(t *testing.T, e *testEnv, names ...string) protocol.Source {
	t.Helper()
	root := t.TempDir()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(root, name), []byte("content-"+name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": "batch-local", "kind": "local", "root_path": root}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)
	rec = e.do("POST", "/api/v1/sources/"+src.ID+"/scan", nil, nil)
	mustStatus(t, rec, 200)
	return src
}

func TestBatchOverrideAssetsEndpointAndCountsSSE(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	src := createLocalSourceWithFiles(t, e, "a.jpg", "b.jpg", "c.jpg")

	rec := e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var active protocol.RuleSet
	decodeJSONBody(t, rec, &active)

	// Evaluate all assets first so AI scores/match_score/raw_response exist.
	rec = e.do("POST", "/api/v1/tasks", map[string]any{
		"source_id": src.ID, "rule_set_id": store.ActiveRuleSetID, "rule_signature": active.Signature,
		"scope": map[string]any{"concurrency": 2},
	}, nil)
	mustStatus(t, rec, 201)
	var tk protocol.ScreeningTask
	decodeJSONBody(t, rec, &tk)
	done := waitTask(t, e, tk.ID, protocol.TaskStatusDone)
	if done.DoneCount != 3 || done.ErrorCount != 0 {
		t.Fatalf("initial task stats: %+v", done)
	}
	rec = e.do("GET", "/api/v1/assets?source_id="+src.ID+"&page_size=10", nil, nil)
	mustStatus(t, rec, 200)
	var page protocol.AssetPage
	decodeJSONBody(t, rec, &page)
	if len(page.Items) != 3 {
		t.Fatalf("initial assets=%d want 3", len(page.Items))
	}
	id1, id2, id3 := page.Items[0].ID, page.Items[1].ID, page.Items[2].ID

	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	rec = e.do("POST", "/api/v1/assets/batch-override", map[string]any{
		"asset_ids":   []int64{id1, id2, id1, 0, -5, 999999},
		"status":      protocol.StatusFiltered,
		"reason":      "",
		"rule_set_id": active.ID,
	}, nil)
	mustStatus(t, rec, 200)
	var res struct {
		OK       bool                 `json:"ok"`
		Updated  int                  `json:"updated"`
		AssetIDs []int64              `json:"asset_ids"`
		Status   string               `json:"status"`
		Counts   protocol.AssetCounts `json:"counts"`
	}
	decodeJSONBody(t, rec, &res)
	if !res.OK || res.Updated != 2 || len(res.AssetIDs) != 2 || res.AssetIDs[0] != id1 || res.AssetIDs[1] != id2 ||
		res.Status != protocol.StatusFiltered {
		t.Fatalf("batch override response mismatch: %+v", res)
	}
	if res.Counts.All != 3 || res.Counts.Kept != 1 || res.Counts.Filtered != 2 || res.Counts.Review != 0 || res.Counts.Pending != 0 {
		t.Fatalf("batch override counts mismatch: %+v", res.Counts)
	}

	evs := waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		return len(eventsOfType(evs, "decisions.batch_updated", src.ID)) >= 1
	})
	ev := eventsOfType(evs, "decisions.batch_updated", src.ID)[0]
	data := eventDataObject(t, ev)
	if data["source_id"] != src.ID || data["status"] != protocol.StatusFiltered || data["rule_signature"] != active.Signature {
		t.Fatalf("batch SSE payload mismatch: %+v", data)
	}
	rawIDs, ok := data["asset_ids"].([]any)
	if !ok || len(rawIDs) != 2 || int64(rawIDs[0].(float64)) != id1 || int64(rawIDs[1].(float64)) != id2 {
		t.Fatalf("batch SSE asset_ids mismatch: %+v", data["asset_ids"])
	}

	// AI scores, match_score and raw response must be preserved by the UPSERT.
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d", id1), nil, nil)
	mustStatus(t, rec, 200)
	var detail protocol.Asset
	decodeJSONBody(t, rec, &detail)
	if detail.Status != protocol.StatusFiltered || !detail.ManualOverride || detail.ReasonTag != "manual_batch" ||
		detail.MatchScore == nil || *detail.MatchScore != 80 || detail.Scores["matches_brief"] != 85 ||
		detail.Decision == nil || len(detail.Decision.RawResponse) == 0 || !detail.Decision.ManualOverride {
		score := -1
		if detail.MatchScore != nil {
			score = *detail.MatchScore
		}
		rawlen := -1
		if detail.Decision != nil {
			rawlen = len(detail.Decision.RawResponse)
		}
		t.Fatalf("batch override lost AI fields or manual flag: score=%d matches=%v rawlen=%d %+v", score, detail.Scores["matches_brief"], rawlen, detail)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d", id3), nil, nil)
	mustStatus(t, rec, 200)
	var untouched protocol.Asset
	decodeJSONBody(t, rec, &untouched)
	if untouched.Status != protocol.StatusKept || untouched.ManualOverride {
		t.Fatalf("unselected asset must remain untouched: %+v", untouched)
	}

	// Validation failures.
	rec = e.do("POST", "/api/v1/assets/batch-override", map[string]any{"asset_ids": []int64{0, -1}, "status": protocol.StatusKept}, nil)
	mustStatus(t, rec, 400)
	rec = e.do("POST", "/api/v1/assets/batch-override", map[string]any{"asset_ids": []int64{id1}, "status": "bogus"}, nil)
	mustStatus(t, rec, 400)

	// Omitting rule_set_id falls back to the active rule.
	rec = e.do("POST", "/api/v1/assets/batch-override", map[string]any{
		"asset_ids": []int64{id3}, "status": protocol.StatusReview, "reason": "manual_batch",
	}, nil)
	mustStatus(t, rec, 200)
	var res2 struct {
		Updated int                  `json:"updated"`
		Counts  protocol.AssetCounts `json:"counts"`
	}
	decodeJSONBody(t, rec, &res2)
	if res2.Updated != 1 || res2.Counts.All != 3 || res2.Counts.Review != 1 || res2.Counts.Filtered != 2 || res2.Counts.Kept != 0 {
		t.Fatalf("active-rule fallback batch response mismatch: %+v", res2)
	}
}

func TestCreateTaskScopeAssetIDsForceOnlyRescreensSelectedAssets(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	src := createLocalSourceWithFiles(t, e, "one.jpg", "two.jpg", "three.jpg")

	rec := e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var active1 protocol.RuleSet
	decodeJSONBody(t, rec, &active1)
	rec = e.do("POST", "/api/v1/tasks", map[string]any{
		"source_id": src.ID, "rule_set_id": store.ActiveRuleSetID, "rule_signature": active1.Signature,
		"scope": map[string]any{"concurrency": 2},
	}, nil)
	mustStatus(t, rec, 201)
	var tk1 protocol.ScreeningTask
	decodeJSONBody(t, rec, &tk1)
	done1 := waitTask(t, e, tk1.ID, protocol.TaskStatusDone)
	if done1.DoneCount != 3 || done1.ErrorCount != 0 {
		t.Fatalf("initial task stats: %+v", done1)
	}
	rec = e.do("GET", "/api/v1/assets?source_id="+src.ID+"&page_size=10", nil, nil)
	mustStatus(t, rec, 200)
	var page protocol.AssetPage
	decodeJSONBody(t, rec, &page)
	if len(page.Items) != 3 {
		t.Fatalf("assets=%d want 3", len(page.Items))
	}
	selected := []int64{page.Items[0].ID, page.Items[1].ID}
	unselected := page.Items[2].ID

	// Apply a new active rule so unselected assets would be pending under the
	// new signature; the scoped force task must only evaluate selected assets.
	next := active1
	next.Brief = "只重筛选中素材"
	rec = e.do("PUT", "/api/v1/active-rule", next, nil)
	mustStatus(t, rec, 200)
	var active2 protocol.RuleSet
	decodeJSONBody(t, rec, &active2)
	if active2.Signature == active1.Signature {
		t.Fatal("active rule signature did not change")
	}
	rec = e.do("POST", "/api/v1/tasks", map[string]any{
		"source_id": src.ID, "rule_set_id": store.ActiveRuleSetID, "rule_signature": active2.Signature,
		"scope": map[string]any{"asset_ids": selected, "force": true, "concurrency": 2},
	}, nil)
	mustStatus(t, rec, 201)
	var tk2 protocol.ScreeningTask
	decodeJSONBody(t, rec, &tk2)
	done2 := waitTask(t, e, tk2.ID, protocol.TaskStatusDone)
	if done2.DoneCount != 2 || done2.TotalCount != 2 || done2.ErrorCount != 0 || done2.RuleSignature != active2.Signature {
		t.Fatalf("scoped rescreen task stats wrong: %+v", done2)
	}
	for _, id := range selected {
		rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d", id), nil, nil)
		mustStatus(t, rec, 200)
		var detail protocol.Asset
		decodeJSONBody(t, rec, &detail)
		if detail.Decision == nil || detail.Decision.RuleSignature != active2.Signature || detail.Status == protocol.StatusPending {
			t.Fatalf("selected asset %d not re-evaluated: %+v", id, detail)
		}
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d", unselected), nil, nil)
	mustStatus(t, rec, 200)
	var untouched protocol.Asset
	decodeJSONBody(t, rec, &untouched)
	if untouched.Decision != nil || untouched.Status != protocol.StatusPending {
		t.Fatalf("unselected asset must not be evaluated under new rule: %+v", untouched)
	}
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d?rule_signature=%s", unselected, active1.Signature), nil, nil)
	mustStatus(t, rec, 200)
	var oldDetail protocol.Asset
	decodeJSONBody(t, rec, &oldDetail)
	if oldDetail.Decision == nil || oldDetail.Decision.RuleSignature != active1.Signature {
		t.Fatalf("unselected asset old decision should remain intact: %+v", oldDetail)
	}
}

func TestMobileCancelDeleteIntentResetsCurrentDecisionAndPublishesSSE(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	ctx := context.Background()
	if err := e.st.CreateSource(ctx, &protocol.Source{ID: "mob-cancel", Name: "mob-cancel", Kind: protocol.SourceKindMobile}); err != nil {
		t.Fatal(err)
	}
	seedAsset := func(key string) int64 {
		t.Helper()
		id, err := e.st.UpsertAsset(ctx, "mob-cancel", protocol.AssetInput{
			AssetKey: key, RelPath: "DCIM/" + key, Filename: key,
			MediaType: protocol.MediaTypeImage, Size: 10, Fingerprint: "fp-" + key,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	assetID := seedAsset("IMG_1001.JPG")
	asset2ID := seedAsset("IMG_1002.JPG")
	rs, err := e.st.GetActiveRule(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const oldSig = "old-cancel-sig"
	if err := e.st.UpsertDecision(ctx, &protocol.Decision{
		AssetID: assetID, SourceID: "mob-cancel", RuleSetID: rs.ID, RuleSignature: rs.Signature,
		AssetFingerprint: "fp-IMG_1001.JPG", Status: protocol.StatusKept, MatchScore: intPtr(91),
		Scores: map[string]float64{"matches_brief": 91}, ReasonTag: "HIGH MATCH",
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.UpsertDecision(ctx, &protocol.Decision{
		AssetID: assetID, SourceID: "mob-cancel", RuleSetID: "old-template", RuleSignature: oldSig,
		AssetFingerprint: "fp-IMG_1001.JPG", Status: protocol.StatusReview, MatchScore: intPtr(55),
		Scores: map[string]float64{"matches_brief": 55},
	}); err != nil {
		t.Fatal(err)
	}
	createIntent := func(assetID int64, key string) int64 {
		t.Helper()
		if err := e.st.CreateDeleteIntent(ctx, &protocol.DeleteIntent{
			SourceID: "mob-cancel", AssetID: assetID, AssetKey: key, Reason: "mobile-cleanup",
		}); err != nil {
			t.Fatal(err)
		}
		list, err := e.st.ListDeleteIntents(ctx, "mob-cancel", protocol.IntentStatePending)
		if err != nil || len(list) == 0 {
			t.Fatalf("pending list: %+v err=%v", list, err)
		}
		for _, it := range list {
			if it.AssetID == assetID {
				return it.ID
			}
		}
		t.Fatalf("pending intent for asset %d not found", assetID)
		return 0
	}
	intentID := createIntent(assetID, "IMG_1001.JPG")
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	rec := e.do("POST", fmt.Sprintf("/api/v1/mobile/%s/delete-intents/%d/cancel", "mob-cancel", intentID), nil, nil)
	mustStatus(t, rec, 200)
	var res struct {
		OK           bool   `json:"ok"`
		IntentID     int64  `json:"intent_id"`
		AssetID      int64  `json:"asset_id"`
		AssetKey     string `json:"asset_key"`
		Status       string `json:"status"`
		PendingCount int    `json:"pending_count"`
	}
	decodeJSONBody(t, rec, &res)
	if !res.OK || res.IntentID != intentID || res.AssetID != assetID || res.AssetKey != "IMG_1001.JPG" ||
		res.Status != protocol.StatusPending || res.PendingCount != 0 {
		t.Fatalf("cancel response mismatch: %+v", res)
	}
	if _, err := e.st.GetDecision(ctx, assetID, rs.Signature); err != store.ErrNotFound {
		t.Fatalf("active decision should be reset/deleted, got %v", err)
	}
	if old, err := e.st.GetDecision(ctx, assetID, oldSig); err != nil || old.Status != protocol.StatusReview || old.MatchScore == nil || *old.MatchScore != 55 {
		t.Fatalf("historical decision must remain: %+v err=%v", old, err)
	}
	if list, err := e.st.ListDeleteIntents(ctx, "mob-cancel", protocol.IntentStatePending); err != nil || len(list) != 0 {
		t.Fatalf("pending intents after cancel: %+v err=%v", list, err)
	}

	evs := waitForEvents(t, col, 2*time.Second, func(ev []protocol.SSEEvent) bool {
		return len(eventsOfType(ev, "delete_intents.changed", "mob-cancel")) >= 1 &&
			len(eventsOfType(ev, "decision.updated", "mob-cancel")) >= 1
	})
	changed := eventsOfType(evs, "delete_intents.changed", "mob-cancel")[0]
	changedData := eventDataObject(t, changed)
	if changedData["source_id"] != "mob-cancel" || int(changedData["pending_count"].(float64)) != 0 {
		t.Fatalf("delete_intents.changed payload: %+v", changedData)
	}
	updated := eventsOfType(evs, "decision.updated", "mob-cancel")[0]
	if updated.AssetID != assetID || updated.Decision == nil {
		t.Fatalf("decision.updated event missing decision/asset: %+v", updated)
	}
	d := updated.Decision
	if d.AssetID != assetID || d.SourceID != "mob-cancel" || d.RuleSetID != rs.ID || d.RuleSignature != rs.Signature ||
		d.Status != protocol.StatusPending || d.MatchScore != nil || d.ReasonTag != "" || d.ManualOverride ||
		d.Scores == nil || len(d.Scores) != 0 {
		t.Fatalf("decision.updated pending payload mismatch: %+v", d)
	}
	// Asset detail now exposes pending with no active decision.
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d?rule_signature=%s", assetID, rs.Signature), nil, nil)
	mustStatus(t, rec, 200)
	var detail protocol.Asset
	decodeJSONBody(t, rec, &detail)
	if detail.Status != protocol.StatusPending || detail.Decision != nil {
		t.Fatalf("asset should be pending after cancel: %+v", detail)
	}

	// 404: unknown intent.
	rec = e.do("POST", "/api/v1/mobile/mob-cancel/delete-intents/999999/cancel", nil, nil)
	mustStatus(t, rec, 404)
	// 409: non-pending intent.
	intent2 := createIntent(asset2ID, "IMG_1002.JPG")
	if err := e.st.ResolveDeleteIntent(ctx, intent2, protocol.IntentStateFailed, "failed"); err != nil {
		t.Fatal(err)
	}
	rec = e.do("POST", fmt.Sprintf("/api/v1/mobile/%s/delete-intents/%d/cancel", "mob-cancel", intent2), nil, nil)
	mustStatus(t, rec, 409)
	// 400: invalid intent id and non-mobile source.
	rec = e.do("POST", "/api/v1/mobile/mob-cancel/delete-intents/not-a-number/cancel", nil, nil)
	mustStatus(t, rec, 400)
	if err := e.st.CreateSource(ctx, &protocol.Source{ID: "local-cancel", Name: "local-cancel", Kind: protocol.SourceKindLocal, RootPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	rec = e.do("POST", "/api/v1/mobile/local-cancel/delete-intents/1/cancel", nil, nil)
	mustStatus(t, rec, 400)
}

func intPtr(v int) *int { return &v }

func seedCalibrationSyntheticSource(t *testing.T, e *testEnv, sourceID string, rs *protocol.RuleSet) []int64 {
	t.Helper()
	ctx := context.Background()
	ids := make([]int64, 0, 50)
	seed := func(i int) {
		t.Helper()
		key := fmt.Sprintf("cal-%02d.jpg", i)
		assetID, err := e.st.UpsertAsset(ctx, sourceID, protocol.AssetInput{
			AssetKey: key, RelPath: "DCIM/" + key, Filename: key,
			MediaType: protocol.MediaTypeImage, Size: int64(100 + i), Fingerprint: "fp-" + key,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, assetID)
		var scores map[string]float64
		manual := false
		manualStatus := ""
		switch {
		case i >= 1 && i <= 4:
			scores = map[string]float64{"matches_brief": 45, "has_people": 95, "blurry_or_dark": 72}
			manual = true
			manualStatus = protocol.StatusKept
		case i >= 5 && i <= 12:
			scores = map[string]float64{"matches_brief": 45, "has_people": 94 - float64((i-5)%4), "blurry_or_dark": 72 - float64((i-5)%5)}
		case i >= 13 && i <= 20:
			scores = map[string]float64{"matches_brief": 82, "has_people": 90, "blurry_or_dark": 20}
		case i >= 21 && i <= 49:
			scores = map[string]float64{"matches_brief": 40 + float64(i%10), "has_people": 10 + float64(i%15), "blurry_or_dark": 20}
		default:
			scores = map[string]float64{"matches_brief": 60, "has_people": 75, "blurry_or_dark": 20}
		}
		st, sc, reason := decision.ApplyRoutingRule(*rs, scores)
		d := &protocol.Decision{
			AssetID: assetID, SourceID: sourceID, RuleSetID: rs.ID, RuleSignature: rs.Signature,
			AssetFingerprint: "fp-" + key, Status: st, MatchScore: &sc, ReasonTag: reason, Scores: scores,
		}
		if manual {
			d.ManualOverride = true
			d.Status = manualStatus
			d.ReasonTag = "manual"
		}
		if err := e.st.UpsertDecision(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 50; i++ {
		seed(i)
	}
	return ids
}

func TestActiveRuleCalibrationLifecycle(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	ctx := context.Background()
	if err := e.st.CreateSource(ctx, &protocol.Source{ID: "cal-src", Name: "cal-src", Kind: protocol.SourceKindMobile}); err != nil {
		t.Fatal(err)
	}
	rec := e.do("PUT", "/api/v1/active-rule", map[string]any{
		"name": "当前筛选规则", "brief": "有人物的包括多个人物",
		"checks": []map[string]any{
			{"name": "matches_brief", "label": "核心匹配", "type": "yesno", "enabled": true},
			{"name": "has_people", "label": "画面中有人物", "type": "yesno", "enabled": true},
			{"name": "blurry_or_dark", "label": "画面模糊或过暗", "type": "exclude", "tag": "BLUR", "enabled": true},
		},
		"keep_threshold": 75, "reject_threshold": 35, "exclude_threshold": 65,
		"routing": map[string]any{"mode": "weighted"},
	}, nil)
	mustStatus(t, rec, 200)
	var rs protocol.RuleSet
	decodeJSONBody(t, rec, &rs)
	assetIDs := seedCalibrationSyntheticSource(t, e, "cal-src", &rs)

	rec = e.do("POST", "/api/v1/active-rule/calibration/preview", map[string]any{"source_id": "cal-src"}, nil)
	mustStatus(t, rec, 200)
	var preview decision.CalibrationPreview
	decodeJSONBody(t, rec, &preview)
	if !preview.Ready || preview.ManualKeptCount != 4 || preview.ManualFilteredCount != 0 ||
		preview.ChangedTotal <= 0 || preview.ProposedCalibration == nil || len(preview.SampleChanges) == 0 ||
		len(preview.Transitions) == 0 || preview.Summary == "" {
		t.Fatalf("calibration preview not ready: %+v", preview)
	}
	if len(preview.ProposedCalibration.RelaxedExcludes) != 1 || preview.ProposedCalibration.RelaxedExcludes[0] != "blurry_or_dark" {
		t.Fatalf("expected relaxed exclude blurry_or_dark: %+v", preview.ProposedCalibration.RelaxedExcludes)
	}
	for _, sc := range preview.SampleChanges {
		if sc.AssetID <= 0 || sc.Filename == "" || sc.MediaType != protocol.MediaTypeImage {
			t.Fatalf("sample change missing enriched filename/media_type: %+v", sc)
		}
	}

	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)
	rec = e.do("POST", "/api/v1/active-rule/calibration/apply", map[string]any{"source_id": "cal-src"}, nil)
	mustStatus(t, rec, 200)
	var applyRes struct {
		OK           bool             `json:"ok"`
		RuleSet      protocol.RuleSet `json:"rule_set"`
		ChangedTotal int              `json:"changed_total"`
		Transitions  map[string]int   `json:"transitions"`
		Summary      string           `json:"summary"`
	}
	decodeJSONBody(t, rec, &applyRes)
	if !applyRes.OK || applyRes.RuleSet.Routing == nil || applyRes.RuleSet.Routing.Calibration == nil ||
		applyRes.RuleSet.Routing.Calibration.ManualKeptCount != 4 || applyRes.RuleSet.Routing.Calibration.UpdatedAt == "" ||
		applyRes.RuleSet.Signature == rs.Signature || applyRes.ChangedTotal <= 0 || applyRes.Summary == "" || len(applyRes.Transitions) == 0 {
		t.Fatalf("calibration apply response wrong: %+v", applyRes)
	}
	appliedSig := applyRes.RuleSet.Signature
	rec = e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var activeAfterApply protocol.RuleSet
	decodeJSONBody(t, rec, &activeAfterApply)
	if activeAfterApply.Signature != appliedSig || activeAfterApply.Routing == nil || activeAfterApply.Routing.Calibration == nil {
		t.Fatalf("active rule after calibration apply mismatch: %+v", activeAfterApply)
	}
	// Manual override rows survive reroute and are never overwritten.
	manualID := assetIDs[0]
	manualDecision, err := e.st.GetDecision(ctx, manualID, appliedSig)
	if err != nil || !manualDecision.ManualOverride || manualDecision.Status != protocol.StatusKept {
		t.Fatalf("manual kept decision not preserved after apply: %+v err=%v", manualDecision, err)
	}

	rec = e.do("POST", "/api/v1/active-rule/calibration/reset", map[string]any{"source_id": "cal-src"}, nil)
	mustStatus(t, rec, 200)
	var resetRes struct {
		OK      bool             `json:"ok"`
		RuleSet protocol.RuleSet `json:"rule_set"`
	}
	decodeJSONBody(t, rec, &resetRes)
	if !resetRes.OK || resetRes.RuleSet.Signature == appliedSig || resetRes.RuleSet.Routing == nil || resetRes.RuleSet.Routing.Calibration != nil {
		t.Fatalf("calibration reset response wrong: %+v", resetRes)
	}
	manualAfterReset, err := e.st.GetDecision(ctx, manualID, resetRes.RuleSet.Signature)
	if err != nil || !manualAfterReset.ManualOverride || manualAfterReset.Status != protocol.StatusKept {
		t.Fatalf("manual kept decision not preserved after reset: %+v err=%v", manualAfterReset, err)
	}
	evs := waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		rerouted := eventsOfType(evs, "ruleset.rerouted", "")
		sigs := map[string]bool{}
		for _, ev := range rerouted {
			data := eventDataObject(t, ev)
			s, _ := data["signature"].(string)
			rsSig, _ := data["rule_signature"].(string)
			rsID, _ := data["rule_set_id"].(string)
			if s != "" && rsSig == s && rsID == store.ActiveRuleSetID {
				sigs[s] = true
			}
		}
		return sigs[appliedSig] && sigs[resetRes.RuleSet.Signature]
	})
	_ = evs
}

func TestActiveRuleScorePreservingAutoRerouteAndNonPreservingUpdate(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	ctx := context.Background()
	if err := e.st.CreateSource(ctx, &protocol.Source{ID: "rr-src", Name: "rr-src", Kind: protocol.SourceKindMobile}); err != nil {
		t.Fatal(err)
	}
	a1, err := e.st.UpsertAsset(ctx, "rr-src", protocol.AssetInput{AssetKey: "a1.jpg", RelPath: "a1.jpg", Filename: "a1.jpg", MediaType: "image", Size: 1, Fingerprint: "fp-a1"})
	if err != nil {
		t.Fatal(err)
	}
	a2, err := e.st.UpsertAsset(ctx, "rr-src", protocol.AssetInput{AssetKey: "a2.jpg", RelPath: "a2.jpg", Filename: "a2.jpg", MediaType: "image", Size: 2, Fingerprint: "fp-a2"})
	if err != nil {
		t.Fatal(err)
	}
	rec := e.do("PUT", "/api/v1/active-rule", map[string]any{
		"name": "当前筛选规则", "brief": "有猫",
		"checks": []map[string]any{
			{"name": "matches_brief", "label": "核心匹配", "type": "yesno", "enabled": true},
			{"name": "has_cat", "label": "画面中有猫", "type": "yesno", "enabled": true},
		},
		"keep_threshold": 75, "reject_threshold": 35, "exclude_threshold": 65,
		"routing": map[string]any{"mode": "weighted"},
	}, nil)
	mustStatus(t, rec, 200)
	var base protocol.RuleSet
	decodeJSONBody(t, rec, &base)
	oldScore, manualScore := 10, 77
	if err := e.st.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a1, SourceID: "rr-src", RuleSetID: base.ID, RuleSignature: base.Signature, AssetFingerprint: "fp-a1",
		Status: protocol.StatusFiltered, MatchScore: &oldScore, ReasonTag: "OFF-BRIEF",
		Scores: map[string]float64{"matches_brief": 60, "has_cat": 90},
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a2, SourceID: "rr-src", RuleSetID: base.ID, RuleSignature: base.Signature, AssetFingerprint: "fp-a2",
		Status: protocol.StatusKept, MatchScore: &manualScore, ReasonTag: "manual", ManualOverride: true,
		Scores: map[string]float64{"matches_brief": 20, "has_cat": 20},
	}); err != nil {
		t.Fatal(err)
	}
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	// Score-preserving change: routing.mode weighted -> or. Old decisions reroute instantly.
	next := base
	next.Routing = &protocol.RoutingConfig{Mode: protocol.RoutingModeOr}
	rec = e.do("PUT", "/api/v1/active-rule", next, nil)
	mustStatus(t, rec, 200)
	var active2 protocol.RuleSet
	decodeJSONBody(t, rec, &active2)
	if active2.Signature == base.Signature || active2.Routing == nil || active2.Routing.Mode != protocol.RoutingModeOr {
		t.Fatalf("routing mode update failed: %+v", active2)
	}
	d1, err := e.st.GetDecision(ctx, a1, active2.Signature)
	if err != nil || d1.Status != protocol.StatusKept || d1.MatchScore == nil || *d1.MatchScore != 90 || d1.ReasonTag != "HIGH MATCH" {
		t.Fatalf("auto reroute on mode change wrong: %+v err=%v", d1, err)
	}
	if _, err := e.st.GetDecision(ctx, a1, base.Signature); err != store.ErrNotFound {
		t.Fatalf("old signature row should have been migrated: %v", err)
	}
	d2, err := e.st.GetDecision(ctx, a2, active2.Signature)
	if err != nil || d2.Status != protocol.StatusKept || !d2.ManualOverride || d2.MatchScore == nil || *d2.MatchScore != 77 {
		t.Fatalf("manual override must survive auto reroute: %+v err=%v", d2, err)
	}
	waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		hasActive, hasReroute := false, false
		for _, ev := range eventsOfType(evs, "active_rule.updated", "") {
			if eventDataObject(t, ev)["signature"] == active2.Signature {
				hasActive = true
			}
		}
		for _, ev := range eventsOfType(evs, "ruleset.rerouted", "") {
			if eventDataObject(t, ev)["signature"] == active2.Signature {
				hasReroute = true
			}
		}
		return hasActive && hasReroute
	})

	// Score-preserving threshold change also auto-reroutes without a new task.
	next2 := active2
	next2.KeepThreshold = 95
	rec = e.do("PUT", "/api/v1/active-rule", next2, nil)
	mustStatus(t, rec, 200)
	var active3 protocol.RuleSet
	decodeJSONBody(t, rec, &active3)
	if active3.Signature == active2.Signature || active3.KeepThreshold != 95 {
		t.Fatalf("threshold update failed: %+v", active3)
	}
	d1, err = e.st.GetDecision(ctx, a1, active3.Signature)
	if err != nil || d1.Status != protocol.StatusReview || d1.MatchScore == nil || *d1.MatchScore != 90 {
		t.Fatalf("auto reroute on threshold change wrong: %+v err=%v", d1, err)
	}
	d2, err = e.st.GetDecision(ctx, a2, active3.Signature)
	if err != nil || d2.Status != protocol.StatusKept || !d2.ManualOverride {
		t.Fatalf("manual override must survive threshold auto reroute: %+v err=%v", d2, err)
	}

	// Prepare stale calibration on the active rule directly; a non-preserving
	// PUT (new enabled check) must clear it and must not migrate old scores.
	calActive, err := e.st.GetActiveRule(ctx)
	if err != nil {
		t.Fatal(err)
	}
	calActive.Routing = &protocol.RoutingConfig{
		Mode: protocol.RoutingModeOr,
		Calibration: &protocol.CalibrationModel{
			Weights: map[string]float64{"has_cat": 1.5}, Bias: 0.1,
			RelaxedExcludes: []string{"blurry"}, ManualKeptCount: 2,
		},
	}
	if err := e.st.SaveActiveRule(ctx, calActive); err != nil {
		t.Fatal(err)
	}
	calSig := calActive.Signature
	// Seed an old decision at calibrated signature to verify non-migration.
	seedScore := 55
	if err := e.st.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a1, SourceID: "rr-src", RuleSetID: calActive.ID, RuleSignature: calSig, AssetFingerprint: "fp-a1",
		Status: protocol.StatusReview, MatchScore: &seedScore, Scores: map[string]float64{"matches_brief": 60, "has_cat": 90},
	}); err != nil {
		t.Fatal(err)
	}
	nonPreserving := *calActive
	nonPreserving.Checks = append(append([]protocol.Check(nil), calActive.Checks...), protocol.Check{Name: "new_extra", Label: "新增项", Type: protocol.CheckTypeYesNo, Enabled: true})
	rec = e.do("PUT", "/api/v1/active-rule", nonPreserving, nil)
	mustStatus(t, rec, 200)
	var active4 protocol.RuleSet
	decodeJSONBody(t, rec, &active4)
	if active4.Signature == calSig || active4.Routing == nil || active4.Routing.Calibration != nil {
		t.Fatalf("non-preserving update should clear calibration: %+v", active4)
	}
	oldDecision, err := e.st.GetDecision(ctx, a1, calSig)
	if err != nil || oldDecision.Status != protocol.StatusReview || oldDecision.MatchScore == nil || *oldDecision.MatchScore != 55 {
		t.Fatalf("non-preserving update must not migrate old scores: %+v err=%v", oldDecision, err)
	}
	waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		for _, ev := range eventsOfType(evs, "active_rule.updated", "") {
			if eventDataObject(t, ev)["signature"] == active4.Signature {
				return true
			}
		}
		return false
	})
	time.Sleep(20 * time.Millisecond)
	for _, ev := range eventsOfType(col.snapshot(), "ruleset.rerouted", "") {
		if eventDataObject(t, ev)["signature"] == active4.Signature {
			t.Fatalf("non-preserving update must not emit ruleset.rerouted: %+v", ev)
		}
	}
}

func TestActiveRuleRerouteEndpointRoutingModeClearCalibrationAndInvalidMode(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	ctx := context.Background()
	active, err := e.st.GetActiveRule(ctx)
	if err != nil {
		t.Fatal(err)
	}
	active.Routing = &protocol.RoutingConfig{
		Mode: protocol.RoutingModeWeighted,
		Calibration: &protocol.CalibrationModel{
			Weights: map[string]float64{"matches_brief": 1.2}, Bias: 0.3, ManualKeptCount: 3,
		},
	}
	if err := e.st.SaveActiveRule(ctx, active); err != nil {
		t.Fatal(err)
	}
	oldSig := active.Signature
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)
	rec := e.do("POST", "/api/v1/active-rule/reroute", map[string]any{
		"routing_mode": "and", "keep_threshold": 82, "clear_calibration": true,
	}, nil)
	mustStatus(t, rec, 200)
	var res struct {
		OK      bool             `json:"ok"`
		RuleSet protocol.RuleSet `json:"rule_set"`
	}
	decodeJSONBody(t, rec, &res)
	if !res.OK || res.RuleSet.Signature == oldSig || res.RuleSet.KeepThreshold != 82 ||
		res.RuleSet.Routing == nil || res.RuleSet.Routing.Mode != protocol.RoutingModeAnd || res.RuleSet.Routing.Calibration != nil {
		t.Fatalf("reroute routing_mode response wrong: %+v", res)
	}
	waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		for _, ev := range eventsOfType(evs, "ruleset.rerouted", "") {
			data := eventDataObject(t, ev)
			if data["rule_set_id"] == store.ActiveRuleSetID &&
				data["rule_signature"] == res.RuleSet.Signature &&
				data["signature"] == res.RuleSet.Signature {
				return true
			}
		}
		return false
	})
	rerouteCountBeforeInvalid := len(eventsOfType(col.snapshot(), "ruleset.rerouted", ""))
	// Invalid routing mode rejected without mutating active rule or publishing SSE.
	rec = e.do("POST", "/api/v1/active-rule/reroute", map[string]any{"routing_mode": "bogus"}, nil)
	mustStatus(t, rec, 400)
	time.Sleep(20 * time.Millisecond)
	if got := len(eventsOfType(col.snapshot(), "ruleset.rerouted", "")); got != rerouteCountBeforeInvalid {
		t.Fatalf("invalid reroute emitted unexpected ruleset.rerouted event: got=%d want=%d", got, rerouteCountBeforeInvalid)
	}
	rec = e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var still protocol.RuleSet
	decodeJSONBody(t, rec, &still)
	if still.Signature != res.RuleSet.Signature || still.Routing.Mode != protocol.RoutingModeAnd {
		t.Fatalf("invalid reroute mutated active rule: %+v", still)
	}
}

func TestActiveRuleCalibrationApplyWithLegacyNilRouting(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	ctx := context.Background()
	if err := e.st.CreateSource(ctx, &protocol.Source{ID: "legacy-cal", Name: "legacy-cal", Kind: protocol.SourceKindMobile}); err != nil {
		t.Fatal(err)
	}
	active, err := e.st.GetActiveRule(ctx)
	if err != nil {
		t.Fatal(err)
	}
	active.Brief = "有人物的包括多个人物"
	active.Checks = []protocol.Check{
		{Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true},
		{Name: "has_people", Label: "画面中有人物", Type: protocol.CheckTypeYesNo, Enabled: true},
		{Name: "blurry_or_dark", Label: "画面模糊或过暗", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "BLUR"},
	}
	active.Routing = nil
	if err := e.st.SaveActiveRule(ctx, active); err != nil {
		t.Fatal(err)
	}
	var storedRouting string
	if err := e.st.ReadDB().QueryRowContext(ctx, `SELECT COALESCE(routing_config_json,'') FROM rule_sets WHERE id=?`, store.ActiveRuleSetID).Scan(&storedRouting); err != nil {
		t.Fatal(err)
	}
	if storedRouting != "" {
		t.Fatalf("expected legacy empty routing_config_json, got %q", storedRouting)
	}
	legacy, err := e.st.GetActiveRule(ctx)
	if err != nil || legacy.Routing != nil {
		t.Fatalf("legacy active rule should load with nil routing: %+v err=%v", legacy, err)
	}
	seedCalibrationSyntheticSource(t, e, "legacy-cal", legacy)

	rec := e.do("POST", "/api/v1/active-rule/calibration/apply", map[string]any{"source_id": "legacy-cal"}, nil)
	mustStatus(t, rec, 200)
	var res struct {
		OK           bool             `json:"ok"`
		RuleSet      protocol.RuleSet `json:"rule_set"`
		ChangedTotal int              `json:"changed_total"`
	}
	decodeJSONBody(t, rec, &res)
	if !res.OK || res.RuleSet.Routing == nil || res.RuleSet.Routing.Mode != protocol.RoutingModeWeighted ||
		res.RuleSet.Routing.Calibration == nil || res.RuleSet.Routing.Calibration.ManualKeptCount != 4 || res.ChangedTotal <= 0 {
		t.Fatalf("calibration apply on legacy nil routing failed: %+v", res)
	}
	rec = e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var persisted protocol.RuleSet
	decodeJSONBody(t, rec, &persisted)
	if persisted.Routing == nil || persisted.Routing.Calibration == nil || persisted.Signature != res.RuleSet.Signature {
		t.Fatalf("legacy calibration not persisted: %+v", persisted)
	}
}

func delayedDecisionRT(t *testing.T, delay time.Duration) rtFunc {
	t.Helper()
	base := defaultRT(t)
	return func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Path, "/v1/decisions") {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return base(r)
	}
}

func waitTaskRunningProgress(t *testing.T, e *testEnv, taskID string, minDone int) protocol.ScreeningTask {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		tk, err := e.st.GetTask(context.Background(), taskID)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status == protocol.TaskStatusDone {
			t.Fatalf("task finished before concurrent update could be injected: %+v", tk)
		}
		if tk.Status == protocol.TaskStatusRunning && tk.DoneCount >= minDone {
			return *tk
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for running task progress >=%d: %+v", minDone, tk)
		}
		time.Sleep(3 * time.Millisecond)
	}
}

func TestActiveRuleRerouteDuringRunningTaskSyncsTaskAndDecisions(t *testing.T) {
	e := newEnv(t, delayedDecisionRT(t, 25*time.Millisecond))
	src := createLocalSourceWithFiles(t, e, "r1.jpg", "r2.jpg", "r3.jpg", "r4.jpg", "r5.jpg", "r6.jpg", "r7.jpg", "r8.jpg")
	rec := e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var active1 protocol.RuleSet
	decodeJSONBody(t, rec, &active1)

	rec = e.do("POST", "/api/v1/tasks", map[string]any{
		"source_id": src.ID, "rule_set_id": store.ActiveRuleSetID, "rule_signature": active1.Signature,
		"scope": map[string]any{"concurrency": 2},
	}, nil)
	mustStatus(t, rec, 201)
	var tk protocol.ScreeningTask
	decodeJSONBody(t, rec, &tk)
	waitTaskRunningProgress(t, e, tk.ID, 2)

	rec = e.do("POST", "/api/v1/active-rule/reroute", map[string]any{"routing_mode": "or"}, nil)
	mustStatus(t, rec, 200)
	var rerouteRes struct {
		OK      bool             `json:"ok"`
		RuleSet protocol.RuleSet `json:"rule_set"`
	}
	decodeJSONBody(t, rec, &rerouteRes)
	if !rerouteRes.OK || rerouteRes.RuleSet.Signature == active1.Signature {
		t.Fatalf("reroute during running task failed: %+v", rerouteRes)
	}
	newSig := rerouteRes.RuleSet.Signature

	done := waitTask(t, e, tk.ID, protocol.TaskStatusDone)
	if done.DoneCount != 8 || done.TotalCount != 8 || done.ErrorCount != 0 || done.RuleSignature != newSig {
		t.Fatalf("task finished under stale signature: %+v", done)
	}
	if done.Scope.RuleSnapshot == nil || done.Scope.RuleSnapshot.Signature != newSig {
		t.Fatalf("task snapshot not synced: %+v", done.Scope.RuleSnapshot)
	}
	rec = e.do("GET", "/api/v1/assets?source_id="+src.ID+"&page_size=100", nil, nil)
	mustStatus(t, rec, 200)
	var page protocol.AssetPage
	decodeJSONBody(t, rec, &page)
	if page.Total != 8 || page.Counts.All != 8 || page.Counts.Pending != 0 {
		t.Fatalf("expected 0 pending orphans after reroute, page=%+v counts=%+v", page, page.Counts)
	}
	for _, item := range page.Items {
		rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d", item.ID), nil, nil)
		mustStatus(t, rec, 200)
		var detail protocol.Asset
		decodeJSONBody(t, rec, &detail)
		if detail.Decision == nil || detail.Decision.RuleSignature != newSig || detail.Status == protocol.StatusPending {
			t.Fatalf("asset %d straggler: %+v", item.ID, detail)
		}
	}
}

func TestCalibrationApplyDuringRunningTaskSyncsTaskAndDecisions(t *testing.T) {
	e := newEnv(t, delayedDecisionRT(t, 25*time.Millisecond))
	ctx := context.Background()
	if err := e.st.CreateSource(ctx, &protocol.Source{ID: "cal-src-run", Name: "cal-src-run", Kind: protocol.SourceKindMobile}); err != nil {
		t.Fatal(err)
	}
	rec := e.do("PUT", "/api/v1/active-rule", map[string]any{
		"name": "当前筛选规则", "brief": "有人物的包括多个人物",
		"checks": []map[string]any{
			{"name": "matches_brief", "label": "核心匹配", "type": "yesno", "enabled": true},
			{"name": "has_people", "label": "画面中有人物", "type": "yesno", "enabled": true},
			{"name": "blurry_or_dark", "label": "画面模糊或过暗", "type": "exclude", "tag": "BLUR", "enabled": true},
		},
		"keep_threshold": 75, "reject_threshold": 35, "exclude_threshold": 65,
		"routing": map[string]any{"mode": "weighted"},
	}, nil)
	mustStatus(t, rec, 200)
	var active1 protocol.RuleSet
	decodeJSONBody(t, rec, &active1)
	seedCalibrationSyntheticSource(t, e, "cal-src-run", &active1)

	src := createLocalSourceWithFiles(t, e, "c1.jpg", "c2.jpg", "c3.jpg", "c4.jpg", "c5.jpg", "c6.jpg", "c7.jpg", "c8.jpg")
	rec = e.do("POST", "/api/v1/tasks", map[string]any{
		"source_id": src.ID, "rule_set_id": store.ActiveRuleSetID, "rule_signature": active1.Signature,
		"scope": map[string]any{"concurrency": 2},
	}, nil)
	mustStatus(t, rec, 201)
	var tk protocol.ScreeningTask
	decodeJSONBody(t, rec, &tk)
	waitTaskRunningProgress(t, e, tk.ID, 2)

	rec = e.do("POST", "/api/v1/active-rule/calibration/apply", map[string]any{"source_id": "cal-src-run"}, nil)
	mustStatus(t, rec, 200)
	var applyRes struct {
		OK      bool             `json:"ok"`
		RuleSet protocol.RuleSet `json:"rule_set"`
	}
	decodeJSONBody(t, rec, &applyRes)
	if !applyRes.OK || applyRes.RuleSet.Routing == nil || applyRes.RuleSet.Routing.Calibration == nil ||
		applyRes.RuleSet.Signature == active1.Signature {
		t.Fatalf("calibration apply during running task failed: %+v", applyRes)
	}
	newSig := applyRes.RuleSet.Signature

	done := waitTask(t, e, tk.ID, protocol.TaskStatusDone)
	if done.DoneCount != 8 || done.TotalCount != 8 || done.ErrorCount != 0 || done.RuleSignature != newSig {
		t.Fatalf("task finished under stale signature after calibration apply: %+v", done)
	}
	rec = e.do("GET", "/api/v1/assets?source_id="+src.ID+"&page_size=100", nil, nil)
	mustStatus(t, rec, 200)
	var page protocol.AssetPage
	decodeJSONBody(t, rec, &page)
	if page.Total != 8 || page.Counts.All != 8 || page.Counts.Pending != 0 {
		t.Fatalf("expected 0 pending orphans after calibration apply, page=%+v counts=%+v", page, page.Counts)
	}
	for _, item := range page.Items {
		rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d", item.ID), nil, nil)
		mustStatus(t, rec, 200)
		var detail protocol.Asset
		decodeJSONBody(t, rec, &detail)
		if detail.Decision == nil || detail.Decision.RuleSignature != newSig || detail.Status == protocol.StatusPending {
			t.Fatalf("asset %d straggler after calibration apply: %+v", item.ID, detail)
		}
	}
}

type blockingDecisionEngine struct {
	started chan struct{}
	once    sync.Once
}

func (b *blockingDecisionEngine) Evaluate(ctx context.Context, a protocol.Asset, rs protocol.RuleSet, frames []string) (map[string]float64, json.RawMessage, int, int, error) {
	b.once.Do(func() { close(b.started) })
	<-ctx.Done()
	return nil, nil, 0, 0, ctx.Err()
}

func TestDeleteSourceCancelsRunningTaskAndCleansRowsAndPreviews(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, defaultRT(t))
	eng := &blockingDecisionEngine{started: make(chan struct{})}
	e.srv.Runner.EngineFactory = func(cfg protocol.Settings) decision.Engine { return eng }

	// Preview cache entries: one exclusive to source 1, one shared with source 2.
	if err := e.srv.Previewer.SaveUploadedFrames("exclusive-preview", [][]byte{[]byte("exclusive-frame")}); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Previewer.SaveUploadedFrames("shared-preview", [][]byte{[]byte("shared-frame")}); err != nil {
		t.Fatal(err)
	}

	createMobile := func(name string) protocol.Source {
		rec := e.do("POST", "/api/v1/sources", map[string]any{"name": name, "kind": "mobile"}, nil)
		mustStatus(t, rec, 201)
		var src protocol.Source
		decodeJSONBody(t, rec, &src)
		return src
	}
	src := createMobile("delete-running-phone")
	other := createMobile("keep-phone")

	rec := e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", protocol.MobileSyncRequest{
		SeenGeneration: 1,
		Assets: []protocol.MobileAsset{
			{
				AssetKey: "ex1.jpg", RelPath: "DCIM/ex1.jpg", Filename: "ex1.jpg", MediaType: "image",
				Size: 100, Mtime: 1700000100, Fingerprint: "fp-ex1",
				PreviewKey: "exclusive-preview", PreviewFrameCount: 1,
			},
			{
				AssetKey: "ex2.jpg", RelPath: "DCIM/ex2.jpg", Filename: "ex2.jpg", MediaType: "image",
				Size: 100, Mtime: 1700000101, Fingerprint: "fp-ex2",
				PreviewKey: "shared-preview", PreviewFrameCount: 1,
			},
		},
	}, nil)
	mustStatus(t, rec, 200)

	rec = e.do("POST", "/api/v1/mobile/"+other.ID+"/sync", protocol.MobileSyncRequest{
		SeenGeneration: 1,
		Assets: []protocol.MobileAsset{{
			AssetKey: "keep.jpg", RelPath: "DCIM/keep.jpg", Filename: "keep.jpg", MediaType: "image",
			Size: 100, Mtime: 1700000102, Fingerprint: "fp-keep",
			PreviewKey: "shared-preview", PreviewFrameCount: 1,
		}},
	}, nil)
	mustStatus(t, rec, 200)

	// Fetch asset ids for the source being deleted.
	rec = e.do("GET", "/api/v1/assets?source_id="+src.ID+"&page_size=10", nil, nil)
	mustStatus(t, rec, 200)
	var page protocol.AssetPage
	decodeJSONBody(t, rec, &page)
	if len(page.Items) != 2 {
		t.Fatalf("source assets=%d want 2", len(page.Items))
	}
	var exAsset protocol.Asset
	for _, a := range page.Items {
		if a.AssetKey == "ex1.jpg" {
			exAsset = a
		}
	}
	if exAsset.ID == 0 {
		t.Fatal("missing ex1.jpg asset")
	}

	// Seed every source-scoped table that delete must clean.
	if err := e.st.UpsertDecision(ctx, &protocol.Decision{
		AssetID: exAsset.ID, SourceID: src.ID, RuleSetID: "seed-rule", RuleSignature: "seed-sig",
		AssetFingerprint: exAsset.Fingerprint, Status: protocol.StatusFiltered, Scores: map[string]float64{},
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.CreateDeleteIntent(ctx, &protocol.DeleteIntent{
		SourceID: src.ID, AssetID: exAsset.ID, AssetKey: exAsset.AssetKey, Reason: "seed",
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.UpsertAssetVision(ctx, protocol.AssetVision{
		AssetID: exAsset.ID, SourceID: src.ID, AssetFingerprint: exAsset.Fingerprint, PersonCount: 1,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.st.UpsertAssetEmbeddings(ctx, []store.AssetEmbedding{{
		AssetID: exAsset.ID, SourceID: src.ID, ModelID: "seed-model",
		AssetFingerprint: exAsset.Fingerprint, Dim: 2, Vector: []byte{1, 2, 3, 4},
	}}); err != nil {
		t.Fatal(err)
	}

	rec = e.do("GET", "/api/v1/active-rule", nil, nil)
	mustStatus(t, rec, 200)
	var active protocol.RuleSet
	decodeJSONBody(t, rec, &active)

	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	rec = e.do("POST", "/api/v1/tasks", map[string]any{
		"source_id": src.ID, "rule_set_id": store.ActiveRuleSetID, "rule_signature": active.Signature,
		"scope": map[string]any{"concurrency": 1},
	}, nil)
	mustStatus(t, rec, 201)
	var task protocol.ScreeningTask
	decodeJSONBody(t, rec, &task)

	// Wait until the screening goroutine is actually in Evaluate and blocked.
	select {
	case <-eng.started:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for running screening engine to start")
	}

	rec = e.do("DELETE", "/api/v1/sources/"+src.ID, nil, nil)
	mustStatus(t, rec, 200)
	var delRes struct {
		OK                 bool   `json:"ok"`
		SourceID           string `json:"source_id"`
		RemovedPreviews    int    `json:"removed_previews"`
		RemovedPreviewKeys int    `json:"removed_preview_keys"`
	}
	decodeJSONBody(t, rec, &delRes)
	if !delRes.OK || delRes.SourceID != src.ID || delRes.RemovedPreviews != 1 || delRes.RemovedPreviewKeys != 1 {
		t.Fatalf("delete response mismatch: %+v", delRes)
	}

	// The running task goroutine was safely cancelled before deletion.
	evs := waitForEvents(t, col, 2*time.Second, func(evs []protocol.SSEEvent) bool {
		return len(eventsOfType(evs, "sources.changed", src.ID)) >= 1
	})
	taskEvs := eventsOfType(evs, "task.status", src.ID)
	if len(taskEvs) == 0 {
		t.Fatalf("expected task.status event during source delete cancel, got %+v", evs)
	}
	lastTaskEv := taskEvs[len(taskEvs)-1]
	if lastTaskEv.Task == nil || lastTaskEv.Task.ID != task.ID || lastTaskEv.Task.Status != protocol.TaskStatusCancelled {
		t.Fatalf("task should be cancelled before source delete: %+v", lastTaskEv.Task)
	}

	// Every source-scoped table has zero rows for the deleted source.
	for _, table := range []string{"assets", "decisions", "screening_tasks", "delete_intents", "asset_vision_features", "asset_embeddings"} {
		var n int
		if err := e.st.ReadDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE source_id=?", src.ID).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if n != 0 {
			t.Fatalf("%s still has %d rows for deleted source", table, n)
		}
	}
	if _, err := e.st.GetSource(ctx, src.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted source still exists: %v", err)
	}

	// Disk preview cleanup: exclusive removed, shared and other source untouched.
	if _, err := os.Stat(filepath.Join(e.srv.Previewer.Dir, "exclusive-preview")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("exclusive preview dir should be removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.srv.Previewer.Dir, "shared-preview", "0.jpg")); err != nil {
		t.Fatalf("shared preview dir should survive: %v", err)
	}
	if _, err := e.st.GetSource(ctx, other.ID); err != nil {
		t.Fatalf("other source should survive: %v", err)
	}
	var otherAssets int
	if err := e.st.ReadDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM assets WHERE source_id=?", other.ID).Scan(&otherAssets); err != nil || otherAssets != 1 {
		t.Fatalf("other source assets=%d err=%v", otherAssets, err)
	}

	// No late writes from the cancelled goroutine after the response returned.
	time.Sleep(150 * time.Millisecond)
	for _, table := range []string{"assets", "decisions", "screening_tasks", "delete_intents"} {
		var n int
		if err := e.st.ReadDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE source_id=?", src.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("late write detected in %s after delete: %d rows", table, n)
		}
	}
}

func TestWriteQuarantineErrorWrappedNotExist(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantCode int
		wantType string
	}{
		{
			name:     "direct os.ErrNotExist",
			err:      os.ErrNotExist,
			wantCode: http.StatusNotFound,
			wantType: "not_found",
		},
		{
			name:     "wrapped os.ErrNotExist",
			err:      fmt.Errorf("restore manifest lookup failed: %w", os.ErrNotExist),
			wantCode: http.StatusNotFound,
			wantType: "not_found",
		},
		{
			name:     "non-not-exist error",
			err:      errors.New("entry is not active"),
			wantCode: http.StatusBadRequest,
			wantType: "invalid_argument",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeQuarantineError(rec, tc.err)
			if rec.Code != tc.wantCode {
				t.Fatalf("status=%d want %d body=%s", rec.Code, tc.wantCode, rec.Body.String())
			}
			var body struct {
				Error struct {
					Type string `json:"type"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if body.Error.Type != tc.wantType {
				t.Fatalf("error type=%q want %q", body.Error.Type, tc.wantType)
			}
		})
	}
}

func TestMobileSyncEmptyBatchWireFormat(t *testing.T) {
	e := newEnv(t, defaultRT(t))
	rec := e.do("POST", "/api/v1/sources", map[string]any{"name": "empty-sync-phone", "kind": protocol.SourceKindMobile}, nil)
	mustStatus(t, rec, 201)
	var src protocol.Source
	decodeJSONBody(t, rec, &src)

	rec = e.do("POST", "/api/v1/mobile/"+src.ID+"/sync", protocol.MobileSyncRequest{
		SeenGeneration: 55,
		Assets:         []protocol.MobileAsset{},
		Complete:       true,
	}, nil)
	mustStatus(t, rec, 200)

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal raw response: %v", err)
	}
	for field, want := range map[string]string{
		"assets":                    "[]",
		"asset_map":                 "{}",
		"missing_preview_asset_ids": "[]",
		"missing_marked":            "0",
	} {
		got, ok := raw[field]
		if !ok {
			t.Fatalf("missing field %q in mobile sync response: %s", field, rec.Body.String())
		}
		if strings.TrimSpace(string(got)) != want {
			t.Fatalf("field %q = %s, want %s", field, string(got), want)
		}
	}

	var resp protocol.MobileSyncResponse
	decodeJSONBody(t, rec, &resp)
	if resp.SourceID != src.ID || resp.Generation != 55 || resp.Upserted != 0 || resp.MissingMarked != 0 {
		t.Fatalf("unexpected decoded response: %+v", resp)
	}
}
