package decision

import (
	"context"
	"encoding/json"
	"io"
	"media-decision/internal/protocol"
	"net/http"
	"strings"
	"testing"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func resp(code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func client(f rtFunc) *http.Client { return &http.Client{Transport: f} }

func readBody(r *http.Request) string {
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	return string(b)
}

func TestResolveAndD1(t *testing.T) {
	if ResolveEndpoint("http://x", "native_decision") != "http://x/v1/decisions" {
		t.Fatal("endpoint")
	}
	var gotPath string
	var gotBody string
	c := client(func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		gotBody = readBody(r)
		return resp(200, `{"answers":{"matches_brief":{"noul":0.8},"quality":{"score":2}},"usage":{"completion_tokens":3}}`), nil
	})
	d := D1{Endpoint: "http://example.invalid", Client: c}
	rs := protocol.RuleSet{Brief: "x", Checks: []protocol.Check{{Name: "matches_brief", Type: "yesno", Enabled: true}, {Name: "quality", Type: "score", Enabled: true}}}
	scores, raw, tok, lat, e := d.Evaluate(context.Background(), protocol.Asset{}, rs, nil)
	if e != nil || len(raw) == 0 || tok != 0 || lat < 0 || scores["matches_brief"] != 80 || scores["quality"] != 2 {
		t.Fatalf("%v %#v %d %d", e, scores, tok, lat)
	}
	if gotPath != "/v1/decisions" || !strings.Contains(gotBody, "matches_brief") {
		t.Fatalf("path=%q body=%q", gotPath, gotBody)
	}
}

func TestOpenAIEvaluateRetryReturnsResponseBody(t *testing.T) {
	var bodies []string
	c := client(func(r *http.Request) (*http.Response, error) {
		b := readBody(r)
		bodies = append(bodies, b)
		if len(bodies) == 1 {
			return resp(400, `{"error":"response_format not supported"}`), nil
		}
		content, _ := json.Marshal("```json\n{\"matches_brief\":80}\n```")
		return resp(200, `{"choices":[{"message":{"content":`+string(content)+`}}],"usage":{}}`), nil
	})
	o := OpenAI{Endpoint: "http://example.invalid", Model: "m", Client: c}
	rs := protocol.RuleSet{Brief: "brief", Checks: []protocol.Check{{Name: "matches_brief", Type: "yesno", Enabled: true}}}
	scores, raw, tok, _, e := o.Evaluate(context.Background(), protocol.Asset{Filename: "a.jpg"}, rs, []string{"data:image/jpeg;base64,AA=="})
	if e != nil {
		t.Fatal(e)
	}
	if scores["matches_brief"] != 80 {
		t.Fatalf("scores=%v", scores)
	}
	if len(bodies) != 2 {
		t.Fatalf("expected 2 attempts, got %d", len(bodies))
	}
	if !strings.Contains(bodies[0], "response_format") || strings.Contains(bodies[1], "response_format") {
		t.Fatalf("response_format retry wrong: %q | %q", bodies[0], bodies[1])
	}
	if !strings.Contains(string(raw), `"choices"`) {
		t.Fatalf("raw should be the HTTP response body, got %s", raw)
	}
	// Output token counts are intentionally not parsed or estimated.
	if tok != 0 {
		t.Fatalf("expected zero output tokens, got %d", tok)
	}
	// Error status surfaces and still returns response body.
	c2 := client(func(r *http.Request) (*http.Response, error) {
		return resp(500, `{"error":"boom"}`), nil
	})
	_, raw2, _, _, e := OpenAI{Endpoint: "http://example.invalid", Client: c2}.Evaluate(context.Background(), protocol.Asset{}, rs, nil)
	if e == nil || !strings.Contains(e.Error(), "HTTP 500") || !strings.Contains(string(raw2), "boom") {
		t.Fatalf("err=%v raw=%s", e, raw2)
	}
}

func TestRouting(t *testing.T) {
	rs := protocol.RuleSet{KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65, Checks: []protocol.Check{
		{Name: "matches_brief", Type: "yesno", Enabled: true},
		{Name: "is_blurry", Type: "exclude", Enabled: true, Tag: "BLUR"},
	}}
	st, score, reason := ApplyRoutingRule(rs, map[string]float64{"matches_brief": 80})
	if st != protocol.StatusKept || score != 80 || reason != "HIGH MATCH" {
		t.Fatal(st, score, reason)
	}
	st, _, reason = ApplyRoutingRule(rs, map[string]float64{"matches_brief": 80, "is_blurry": 70})
	if st != protocol.StatusFiltered || reason != "BLUR" {
		t.Fatal(st, reason)
	}
	st, _, reason = ApplyRoutingRule(rs, map[string]float64{"matches_brief": 10})
	if st != protocol.StatusFiltered || reason != "OFF-BRIEF" {
		t.Fatal(st, reason)
	}
	st, _, reason = ApplyRoutingRule(rs, map[string]float64{"matches_brief": 55})
	if st != protocol.StatusReview || reason != "BORDERLINE" {
		t.Fatal(st, reason)
	}
	// score-type primary check scales 0-4 to 0-100.
	rs2 := protocol.RuleSet{KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65, Checks: []protocol.Check{{Name: "quality", Type: "score", Enabled: true}}}
	st, score, _ = ApplyRoutingRule(rs2, map[string]float64{"quality": 3.2})
	if st != protocol.StatusKept || score != 80 {
		t.Fatal(st, score)
	}
}

func TestRequestGenerateChecksRetryAndParse(t *testing.T) {
	var bodies []string
	c := client(func(r *http.Request) (*http.Response, error) {
		b := readBody(r)
		bodies = append(bodies, b)
		if len(bodies) == 1 {
			return resp(422, `{"error":"unsupported response_format"}`), nil
		}
		content := `{"checks":[
			{"name":"Matches Brief","label":"","type":"yesno"},
			{"name":"has_lamp","label":"有灯","type":"yesno"},
			{"name":"has_lamp","label":"重复项","type":"yesno"},
			{"name":"is_blurry","label":"模糊","type":"exclude","tag":"very blurry tag"},
			{"name":"quality","label":"质量","type":"score"}
		]}`
		payload, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
		})
		return resp(200, string(payload)), nil
	})
	checks, raw, e := RequestGenerateChecks(context.Background(), c, "http://example.invalid", "gen-model", "key", "找一个温暖的房间")
	if e != nil {
		t.Fatal(e)
	}
	if len(bodies) != 2 {
		t.Fatalf("expected retry, got %d attempts", len(bodies))
	}
	if !strings.Contains(bodies[0], `"response_format"`) || strings.Contains(bodies[1], `"response_format"`) {
		t.Fatal("response_format retry not applied")
	}
	if !strings.Contains(bodies[0], "视觉素材筛选助手") || !strings.Contains(bodies[0], `"max_tokens":1200`) {
		t.Fatalf("system prompt / params missing: %s", bodies[0])
	}
	if !strings.Contains(string(raw), `"choices"`) {
		t.Fatalf("raw response body expected, got %s", raw)
	}
	names := []string{}
	for _, ch := range checks {
		names = append(names, ch.Name)
	}
	if strings.Join(names, ",") != "matches_brief,has_lamp,has_lamp_2,is_blurry,quality" {
		t.Fatalf("names=%v checks=%+v", names, checks)
	}
	if checks[0].Label != "matches_brief" {
		// empty label falls back to sanitized name
		t.Fatalf("label fallback=%q", checks[0].Label)
	}
	if checks[3].Type != "exclude" || checks[3].Tag != "VERY_BLURRY" {
		t.Fatalf("tag sanitize failed: %+v", checks[3])
	}
	if !strings.Contains(bodies[0], "找一个温暖的房间") {
		t.Fatal("brief not included")
	}
}

func TestSanitizeGeneratedChecksEdgeCases(t *testing.T) {
	// Array input without matches_brief gets one prepended and is capped at 8.
	raw := []any{
		map[string]any{"name": "123 bad", "label": "bad name", "type": "yesno"},
		map[string]any{"name": "very_long_check_name_exceeding_thirty_two_chars", "label": "long", "type": "score"},
		map[string]any{"name": "blur", "label": "", "type": "exclude", "tag": "blurry!!"},
		"plain string check",
		map[string]any{"name": "a", "type": "weird", "tag": "X"},
		map[string]any{"name": "b", "type": "yesno"},
		map[string]any{"name": "c", "type": "yesno"},
		map[string]any{"name": "d", "type": "yesno"},
		map[string]any{"name": "e", "type": "yesno"},
	}
	checks := SanitizeGeneratedChecks(raw)
	if len(checks) != 8 {
		t.Fatalf("expected max 8, got %d", len(checks))
	}
	if checks[0].Name != "matches_brief" || checks[0].Type != "yesno" {
		t.Fatalf("first should be matches_brief: %+v", checks[0])
	}
	byName := map[string]protocol.Check{}
	for _, c := range checks {
		byName[c.Name] = c
		if len(c.Name) > 32 || !validSanitizedCheckRE.MatchString(c.Name) {
			t.Fatalf("invalid name %q", c.Name)
		}
	}
	if byName["blur"].Tag != "BLURRY" || byName["blur"].Label != "blur" {
		t.Fatalf("blur check wrong: %+v", byName["blur"])
	}
	if _, ok := byName["check_1"]; !ok {
		t.Fatalf("invalid name not normalized: %+v", checks)
	}
	if c, ok := byName["a"]; !ok || c.Type != "exclude" || c.Tag != "X" {
		t.Fatalf("tag-based type fallback wrong: %+v", c)
	}
	// Map shape with all names duplicated.
	dup := SanitizeGeneratedChecks(map[string]any{"checks": []any{
		map[string]any{"name": "same", "label": "1"},
		map[string]any{"name": "same", "label": "2"},
		map[string]any{"name": "matches_brief", "label": "核心"},
	}})
	if len(dup) != 3 || dup[1].Name != "same_2" || dup[2].Name != "matches_brief" {
		t.Fatalf("dup handling wrong: %+v", dup)
	}
	// Empty input yields no checks (generator reports empty response).
	if got := SanitizeGeneratedChecks(map[string]any{"checks": []any{}}); len(got) != 0 {
		t.Fatalf("empty input should yield no checks: %+v", got)
	}
	// Content-part arrays are supported.
	if got := extractMessageContent(json.RawMessage(`[{"type":"text","text":"hello "},{"type":"text","text":"world"}]`)); got != "hello world" {
		t.Fatalf("content parts=%q", got)
	}
	if got := extractMessageContent(json.RawMessage(`"plain"`)); got != "plain" {
		t.Fatalf("content string=%q", got)
	}
}

func TestOpenAIEvaluatePromptIncludesEnabledChecksAndExcludesDisabled(t *testing.T) {
	var body string
	c := client(func(r *http.Request) (*http.Response, error) {
		body = readBody(r)
		content, _ := json.Marshal("{\"matches_brief\":80}")
		return resp(200, `{"choices":[{"message":{"content":`+string(content)+`}}]}`), nil
	})
	rs := protocol.RuleSet{
		Brief: "手机截屏",
		Checks: []protocol.Check{
			{Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true},
			{Name: "ui_legibility", Label: "界面文字清晰度", Type: protocol.CheckTypeScore, Enabled: true},
			{Name: "moire_or_reflection", Label: "翻拍屏幕排除", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "MOIRE"},
			{Name: "disabled_check", Label: "不应出现的停用项", Type: protocol.CheckTypeYesNo, Enabled: false},
		},
	}
	o := OpenAI{Endpoint: "http://example.invalid", Model: "m", Client: c}
	if _, _, _, _, e := o.Evaluate(context.Background(), protocol.Asset{Filename: "a.jpg"}, rs, nil); e != nil {
		t.Fatal(e)
	}
	for _, want := range []string{
		"matches_brief", "核心匹配",
		"ui_legibility", "界面文字清晰度",
		"moire_or_reflection", "翻拍屏幕排除",
		"yesno", "score", "exclude",
		"0-100", "0-4",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("prompt missing %q: %s", want, body)
		}
	}
	for _, banned := range []string{"disabled_check", "不应出现的停用项"} {
		if strings.Contains(body, banned) {
			t.Fatalf("prompt must exclude disabled check %q: %s", banned, body)
		}
	}
}
