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

func TestRoutingModesAndNormalization(t *testing.T) {
	checks2 := []protocol.Check{
		{Name: "matches_brief", Type: protocol.CheckTypeYesNo, Enabled: true},
		{Name: "has_people", Type: protocol.CheckTypeYesNo, Enabled: true},
	}
	base := protocol.RuleSet{Checks: checks2, KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65}

	// Default/empty/auto resolve to weighted.
	for _, rc := range []*protocol.RoutingConfig{nil, {Mode: ""}, {Mode: protocol.RoutingModeAuto}} {
		rs := base
		rs.Routing = rc
		st, sc, _ := ApplyRoutingRule(rs, map[string]float64{"matches_brief": 60, "has_people": 90})
		if st != protocol.StatusKept || sc != 81 {
			t.Fatalf("weighted routing rc=%+v: status=%s score=%d want kept/81", rc, st, sc)
		}
	}
	// Weighted without matches_brief uses equal average; with matches_brief 0.3/0.7.
	rs := protocol.RuleSet{Checks: []protocol.Check{
		{Name: "has_people", Type: protocol.CheckTypeYesNo, Enabled: true},
		{Name: "has_cat", Type: protocol.CheckTypeYesNo, Enabled: true},
	}, KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65, Routing: &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted}}
	if st, sc, _ := ApplyRoutingRule(rs, map[string]float64{"has_people": 90, "has_cat": 70}); st != protocol.StatusKept || sc != 80 {
		t.Fatalf("weighted average: status=%s score=%d want kept/80", st, sc)
	}
	rsMix := base
	rsMix.Routing = &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted}
	if st, sc, _ := ApplyRoutingRule(rsMix, map[string]float64{"matches_brief": 60, "has_people": 90}); st != protocol.StatusKept || sc != 81 {
		t.Fatalf("weighted matches mix: status=%s score=%d want kept/81", st, sc)
	}
	// Score type normalizes 0-4 -> 0-100 and clamps out-of-range values.
	rsOne := protocol.RuleSet{Checks: []protocol.Check{{Name: "quality", Type: protocol.CheckTypeScore, Enabled: true}}, KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65}
	if st, sc, _ := ApplyRoutingRule(rsOne, map[string]float64{"quality": 3.2}); st != protocol.StatusKept || sc != 80 {
		t.Fatalf("score normalize: %s %d", st, sc)
	}
	if _, sc, _ := ApplyRoutingRule(rsOne, map[string]float64{"quality": 9}); sc != 100 {
		t.Fatalf("score clamp high=%d", sc)
	}
	if _, sc, _ := ApplyRoutingRule(rsOne, map[string]float64{"quality": -2}); sc != 0 {
		t.Fatalf("score clamp low=%d", sc)
	}

	// OR uses specific positive checks (excluding matches_brief when present).
	rsOr := protocol.RuleSet{Checks: []protocol.Check{
		{Name: "matches_brief", Type: protocol.CheckTypeYesNo, Enabled: true},
		{Name: "has_people", Type: protocol.CheckTypeYesNo, Enabled: true},
		{Name: "has_cat", Type: protocol.CheckTypeYesNo, Enabled: true},
	}, KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65, Routing: &protocol.RoutingConfig{Mode: protocol.RoutingModeOr}}
	if st, sc, _ := ApplyRoutingRule(rsOr, map[string]float64{"matches_brief": 10, "has_people": 90, "has_cat": 40}); st != protocol.StatusKept || sc != 90 {
		t.Fatalf("or specific: %s %d want kept/90", st, sc)
	}
	if st, _, _ := ApplyRoutingRule(rsOr, map[string]float64{"matches_brief": 10, "has_people": 0, "has_cat": 0}); st != protocol.StatusFiltered {
		t.Fatalf("or low: %s", st)
	}
	rsOrM := protocol.RuleSet{Checks: []protocol.Check{{Name: "matches_brief", Type: protocol.CheckTypeYesNo, Enabled: true}}, KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65, Routing: &protocol.RoutingConfig{Mode: protocol.RoutingModeOr}}
	if st, _, _ := ApplyRoutingRule(rsOrM, map[string]float64{"matches_brief": 10}); st != protocol.StatusFiltered {
		t.Fatalf("or matches fallback: %s", st)
	}

	// AND uses minimum of all enabled positive checks.
	rsAnd := rsOr
	rsAnd.Routing = &protocol.RoutingConfig{Mode: protocol.RoutingModeAnd}
	if st, sc, _ := ApplyRoutingRule(rsAnd, map[string]float64{"matches_brief": 90, "has_people": 95, "has_cat": 20}); st != protocol.StatusFiltered || sc != 20 {
		t.Fatalf("and low: %s %d want filtered/20", st, sc)
	}
	if st, sc, _ := ApplyRoutingRule(rsAnd, map[string]float64{"matches_brief": 80, "has_people": 90, "has_cat": 85}); st != protocol.StatusKept || sc != 80 {
		t.Fatalf("and high: %s %d want kept/80", st, sc)
	}

	// PRIMARY only uses matches_brief.
	rsPrimary := rsOr
	rsPrimary.Routing = &protocol.RoutingConfig{Mode: protocol.RoutingModePrimary}
	if st, sc, _ := ApplyRoutingRule(rsPrimary, map[string]float64{"matches_brief": 80, "has_people": 0, "has_cat": 0}); st != protocol.StatusKept || sc != 80 {
		t.Fatalf("primary: %s %d want kept/80", st, sc)
	}

	// Hard exclude veto uses normalized/clamped exclude scores.
	rsEx := protocol.RuleSet{Checks: []protocol.Check{
		{Name: "matches_brief", Type: protocol.CheckTypeYesNo, Enabled: true},
		{Name: "blurry", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "BLUR"},
	}, KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65, Routing: &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted}}
	if st, _, reason := ApplyRoutingRule(rsEx, map[string]float64{"matches_brief": 90, "blurry": 120}); st != protocol.StatusFiltered || reason != "BLUR" {
		t.Fatalf("exclude clamp veto: %s %s", st, reason)
	}
}

func TestRequestGenerateRulePlanAndPrompt(t *testing.T) {
	var bodies []string
	c := client(func(r *http.Request) (*http.Response, error) {
		bodies = append(bodies, readBody(r))
		content := `{"routing_mode":"or","checks":[{"name":"matches_brief","label":"画面中是否出现至少一名人物（单人或多人均算满足）","type":"yesno"},{"name":"has_people","label":"画面中出现人物","type":"yesno"}]}`
		payload, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
		})
		return resp(200, string(payload)), nil
	})
	plan, err := RequestGenerateRulePlan(context.Background(), c, "http://example.invalid", "gen-model", "key", "有人物的包括多个人物")
	if err != nil {
		t.Fatal(err)
	}
	if plan.RoutingMode != protocol.RoutingModeOr || len(plan.Checks) != 2 || plan.Checks[0].Label != "画面中是否出现至少一名人物（单人或多人均算满足）" {
		t.Fatalf("plan mismatch: %+v", plan)
	}
	prompt := bodies[0]
	for _, want := range []string{
		"routing_mode", "matches_brief", "核心匹配", "包括", "或者", "任意", "只要有", "必须同时", "且", "高清特写",
		"exclude", "模糊", "过暗", "不要杜撰",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("generator prompt missing %q: %s", want, prompt)
		}
	}
	// Legacy response without routing_mode defaults to weighted.
	c2 := client(func(r *http.Request) (*http.Response, error) {
		content := `{"checks":[{"name":"matches_brief","label":"自定义判定","type":"yesno"}]}`
		payload, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
		})
		return resp(200, string(payload)), nil
	})
	plan2, err := RequestGenerateRulePlan(context.Background(), c2, "http://example.invalid", "m", "k", "测试")
	if err != nil || plan2.RoutingMode != protocol.RoutingModeWeighted {
		t.Fatalf("legacy plan mode=%q err=%v", plan2.RoutingMode, err)
	}
	checks, raw, err := RequestGenerateChecks(context.Background(), c2, "http://example.invalid", "m", "k", "测试")
	if err != nil || len(checks) != 1 || len(raw) == 0 {
		t.Fatalf("legacy wrapper checks=%+v rawlen=%d err=%v", checks, len(raw), err)
	}
}

func synthDecision(id int64, scores map[string]float64, manual bool, manualStatus string, rs protocol.RuleSet) protocol.Decision {
	d := protocol.Decision{ID: id, AssetID: id, SourceID: "synthetic", RuleSetID: "r", RuleSignature: "sig", Scores: scores}
	st, sc, reason := ApplyRoutingRule(rs, scores)
	d.Status = st
	d.MatchScore = &sc
	d.ReasonTag = reason
	if manual {
		d.ManualOverride = true
		d.Status = manualStatus
		d.ReasonTag = "manual"
	}
	return d
}

func TestCalibrateFromDecisionsTwoSidedAndDeterministic(t *testing.T) {
	rs := protocol.RuleSet{
		Brief: "有猫的照片", KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65,
		Routing: &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted},
		Checks: []protocol.Check{
			{Name: "matches_brief", Type: protocol.CheckTypeYesNo, Enabled: true, Label: "核心匹配"},
			{Name: "has_cat", Type: protocol.CheckTypeYesNo, Enabled: true, Label: "画面中有猫"},
			{Name: "blurry_or_dark", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "BLUR", Label: "画面模糊或过暗"},
		},
	}
	var decisions []protocol.Decision
	id := int64(1)
	// Both-sided manual corrections: kept samples have slightly noisy matches_brief.
	for range 6 {
		decisions = append(decisions, synthDecision(id, map[string]float64{"matches_brief": 50, "has_cat": 96, "blurry_or_dark": 10}, true, protocol.StatusKept, rs))
		id++
	}
	// Manually filtered samples lack cats.
	for range 6 {
		decisions = append(decisions, synthDecision(id, map[string]float64{"matches_brief": 85, "has_cat": 8, "blurry_or_dark": 10}, true, protocol.StatusFiltered, rs))
		id++
	}
	for i := range 12 {
		decisions = append(decisions, synthDecision(id, map[string]float64{"matches_brief": 50, "has_cat": 78, "blurry_or_dark": 10}, false, "", rs))
		id++
		if i%2 == 0 {
			decisions = append(decisions, synthDecision(id, map[string]float64{"matches_brief": 85, "has_cat": 48, "blurry_or_dark": 10}, false, "", rs))
			id++
		}
	}
	p1 := CalibrateFromDecisions(rs, decisions)
	if !p1.Ready || p1.ProposedCalibration == nil || p1.ManualKeptCount != 6 || p1.ManualFilteredCount != 6 || p1.ChangedTotal == 0 {
		t.Fatalf("two-sided calibration not ready: %+v", p1)
	}
	if p1.Summary == "" || len(p1.SampleChanges) == 0 || len(p1.Transitions) == 0 {
		t.Fatalf("two-sided preview missing summary/samples/transitions: %+v", p1)
	}
	if len(p1.SampleChanges) > 12 {
		t.Fatalf("sample changes capped at 12, got %d", len(p1.SampleChanges))
	}
	p2 := CalibrateFromDecisions(rs, decisions)
	if p2.Ready != p1.Ready || p2.Summary != p1.Summary || p2.ChangedTotal != p1.ChangedTotal ||
		p2.ProposedCalibration.Bias != p1.ProposedCalibration.Bias ||
		p2.ProposedCalibration.Weights["has_cat"] != p1.ProposedCalibration.Weights["has_cat"] {
		t.Fatalf("calibration not deterministic: p1=%+v p2=%+v", p1, p2)
	}
	if p1.ProposedCalibration.Weights["has_cat"] <= p1.ProposedCalibration.Weights["matches_brief"] {
		t.Fatalf("expected has_cat weight > matches_brief: %+v", p1.ProposedCalibration.Weights)
	}
	// Applying proposed calibration keeps all manual labels correct.
	calRule := rs
	calRule.Routing = &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted, Calibration: p1.ProposedCalibration}
	correct := 0
	for _, d := range decisions {
		if !d.ManualOverride {
			continue
		}
		if st, _, _ := ApplyRoutingRule(calRule, d.Scores); st == d.Status {
			correct++
		}
	}
	if correct != 12 {
		t.Fatalf("manual samples correct after calibration=%d want 12", correct)
	}
}

func TestCalibrateFromDecisionsOneSidedKeepOnlyRescuesTargets(t *testing.T) {
	rs := protocol.RuleSet{
		Brief: "有人物的包括多个人物", KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65,
		Routing: &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted},
		Checks: []protocol.Check{
			{Name: "matches_brief", Type: protocol.CheckTypeYesNo, Enabled: true, Label: "核心匹配"},
			{Name: "has_people", Type: protocol.CheckTypeYesNo, Enabled: true, Label: "画面中有人物"},
			{Name: "blurry_or_dark", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "BLUR", Label: "画面模糊或过暗"},
		},
	}
	var decisions []protocol.Decision
	id := int64(100)
	// 4 manual keep-only corrections on noisy matches_brief + high people + over-strict exclude.
	for range 4 {
		decisions = append(decisions, synthDecision(id, map[string]float64{
			"matches_brief": 45, "has_people": 95, "blurry_or_dark": 72,
		}, true, protocol.StatusKept, rs))
		id++
	}
	// Rescue targets: old rule filtered due exclude or review due noisy matches_brief.
	for i := range 8 {
		decisions = append(decisions, synthDecision(id, map[string]float64{
			"matches_brief": 45, "has_people": 94 - float64(i%4), "blurry_or_dark": 72 - float64(i%5),
		}, false, "", rs))
		id++
	}
	// Kept anchors (high people, crisp).
	for range 8 {
		decisions = append(decisions, synthDecision(id, map[string]float64{
			"matches_brief": 82, "has_people": 90, "blurry_or_dark": 20,
		}, false, "", rs))
		id++
	}
	// Filtered anchors with no people.
	for i := range 29 {
		decisions = append(decisions, synthDecision(id, map[string]float64{
			"matches_brief": 40 + float64(i%10), "has_people": 10 + float64(i%15), "blurry_or_dark": 20,
		}, false, "", rs))
		id++
	}
	decisions = append(decisions, synthDecision(id, map[string]float64{
		"matches_brief": 60, "has_people": 75, "blurry_or_dark": 20,
	}, false, "", rs))
	if len(decisions) != 50 {
		t.Fatalf("synthetic decisions=%d want 50", len(decisions))
	}

	p := CalibrateFromDecisions(rs, decisions)
	if !p.Ready || p.ProposedCalibration == nil {
		t.Fatalf("one-sided keep-only calibration not ready: %+v", p)
	}
	if p.ManualKeptCount != 4 || p.ManualFilteredCount != 0 {
		t.Fatalf("manual counts wrong: kept=%d filtered=%d", p.ManualKeptCount, p.ManualFilteredCount)
	}
	hasRelaxed := false
	for _, name := range p.ProposedCalibration.RelaxedExcludes {
		if name == "blurry_or_dark" {
			hasRelaxed = true
		}
	}
	if !hasRelaxed {
		t.Fatalf("blurry_or_dark should be auto-relaxed: %+v", p.ProposedCalibration.RelaxedExcludes)
	}
	if p.ChangedTotal == 0 || len(p.SampleChanges) == 0 || p.Transitions["filtered->kept"]+p.Transitions["review->kept"] == 0 {
		t.Fatalf("expected rescued review/filtered targets: %+v", p)
	}
	// Prioritized samples start with rescue transitions and asset IDs are deterministic.
	first := p.SampleChanges[0]
	if !(first.OldStatus == protocol.StatusReview && first.NewStatus == protocol.StatusKept) &&
		!(first.OldStatus == protocol.StatusFiltered && first.NewStatus == protocol.StatusKept) {
		t.Fatalf("sample changes should prioritize rescue transitions, got %+v", first)
	}
	for i := 1; i < len(p.SampleChanges); i++ {
		prev, cur := p.SampleChanges[i-1], p.SampleChanges[i]
		if prev.OldStatus == protocol.StatusReview && prev.NewStatus == protocol.StatusKept &&
			!(cur.OldStatus == protocol.StatusReview || cur.OldStatus == protocol.StatusFiltered) {
			t.Fatalf("priority ordering broken: %+v -> %+v", prev, cur)
		}
	}
	// Applying the proposed calibrated rule rescues at least one targeted asset to kept.
	calRule := rs
	calRule.Routing = &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted, Calibration: p.ProposedCalibration}
	rescued := 0
	for _, d := range decisions {
		if d.ManualOverride {
			continue
		}
		if d.Scores["has_people"] >= 80 && d.Scores["blurry_or_dark"] >= 60 {
			if st, _, _ := ApplyRoutingRule(calRule, d.Scores); st == protocol.StatusKept {
				rescued++
			}
		}
	}
	if rescued == 0 {
		t.Fatalf("calibration did not rescue any noisy high-people target; weights=%+v bias=%v", p.ProposedCalibration.Weights, p.ProposedCalibration.Bias)
	}
}

func TestCalibrateFromDecisionsGuardrailAndMinSamples(t *testing.T) {
	rs := protocol.RuleSet{
		Brief: "x", KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65,
		Routing: &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted},
		Checks: []protocol.Check{
			{Name: "matches_brief", Type: protocol.CheckTypeYesNo, Enabled: true},
			{Name: "has_people", Type: protocol.CheckTypeYesNo, Enabled: true},
		},
	}
	// Fewer than 3 manual corrections -> not ready.
	var few []protocol.Decision
	few = append(few, synthDecision(1, map[string]float64{"matches_brief": 80, "has_people": 90}, true, protocol.StatusKept, rs))
	few = append(few, synthDecision(2, map[string]float64{"matches_brief": 20, "has_people": 10}, true, protocol.StatusFiltered, rs))
	p := CalibrateFromDecisions(rs, few)
	if p.Ready || p.ProposedCalibration != nil || p.ManualKeptCount != 1 || p.ManualFilteredCount != 1 {
		t.Fatalf("few samples should not be ready: %+v", p)
	}
	// Contradictory manual labels on identical scores cannot pass the guardrail.
	var bad []protocol.Decision
	for i := range 3 {
		bad = append(bad, synthDecision(int64(10+i), map[string]float64{"matches_brief": 50, "has_people": 50}, true, protocol.StatusKept, rs))
		bad = append(bad, synthDecision(int64(20+i), map[string]float64{"matches_brief": 50, "has_people": 50}, true, protocol.StatusFiltered, rs))
	}
	pb := CalibrateFromDecisions(rs, bad)
	if pb.Ready {
		t.Fatalf("guardrail should reject contradictory samples: %+v", pb)
	}
	// All error/pending/no-score rows are ignored.
	empty := CalibrateFromDecisions(rs, []protocol.Decision{
		{AssetID: 1, Status: protocol.StatusError, Scores: map[string]float64{"matches_brief": 80}},
		{AssetID: 2, Status: protocol.StatusPending, Scores: map[string]float64{"matches_brief": 80}},
		{AssetID: 3, Status: protocol.StatusKept, Scores: nil},
	})
	if empty.Ready || empty.ManualKeptCount != 0 || empty.ManualFilteredCount != 0 {
		t.Fatalf("invalid decisions should be ignored: %+v", empty)
	}
}

func TestCalibrateFromDecisionsNoRenagWithUnchangedManualOverrides(t *testing.T) {
	rs := protocol.RuleSet{
		Brief: "有猫的照片", KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65,
		Routing: &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted},
		Checks: []protocol.Check{
			{Name: "matches_brief", Type: protocol.CheckTypeYesNo, Enabled: true, Label: "核心匹配"},
			{Name: "has_cat", Type: protocol.CheckTypeYesNo, Enabled: true, Label: "画面中有猫"},
			{Name: "blurry_or_dark", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "BLUR", Label: "画面模糊或过暗"},
		},
	}
	var decisions []protocol.Decision
	id := int64(1)
	for range 6 {
		decisions = append(decisions, synthDecision(id, map[string]float64{"matches_brief": 50, "has_cat": 96, "blurry_or_dark": 10}, true, protocol.StatusKept, rs))
		id++
	}
	for range 6 {
		decisions = append(decisions, synthDecision(id, map[string]float64{"matches_brief": 85, "has_cat": 8, "blurry_or_dark": 10}, true, protocol.StatusFiltered, rs))
		id++
	}
	for i := range 12 {
		decisions = append(decisions, synthDecision(id, map[string]float64{"matches_brief": 50, "has_cat": 78, "blurry_or_dark": 10}, false, "", rs))
		id++
		if i%2 == 0 {
			decisions = append(decisions, synthDecision(id, map[string]float64{"matches_brief": 85, "has_cat": 48, "blurry_or_dark": 10}, false, "", rs))
			id++
		}
	}
	first := CalibrateFromDecisions(rs, decisions)
	if !first.Ready || first.ProposedCalibration == nil {
		t.Fatalf("fixture calibration should be ready first: %+v", first)
	}
	calibrated := rs
	calibrated.Routing = &protocol.RoutingConfig{
		Mode:        protocol.RoutingModeWeighted,
		Calibration: first.ProposedCalibration,
	}
	again := CalibrateFromDecisions(calibrated, decisions)
	if again.Ready || again.ProposedCalibration != nil {
		t.Fatalf("unchanged manual overrides must not re-nag after calibration: %+v", again)
	}
	if again.ManualKeptCount != 6 || again.ManualFilteredCount != 6 {
		t.Fatalf("manual counts should still be reported: %+v", again)
	}
}

func TestParseJSONLoose(t *testing.T) {
	t.Run("single-line json fence object", func(t *testing.T) {
		got, err := ParseJSONLoose("```json{\"matches_brief\":80}```")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		m, ok := got.(map[string]any)
		if !ok || m["matches_brief"] != float64(80) {
			t.Fatalf("got=%#v", got)
		}
	})
	t.Run("single-line json fence scalar", func(t *testing.T) {
		got, err := ParseJSONLoose("```json\"ok\"```")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "ok" {
			t.Fatalf("got=%#v, want \"ok\"", got)
		}
	})
	t.Run("single-line plain fence", func(t *testing.T) {
		got, err := ParseJSONLoose("```[1,2]```")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		xs, ok := got.([]any)
		if !ok || len(xs) != 2 {
			t.Fatalf("got=%#v", got)
		}
	})
	t.Run("multi-line json fence", func(t *testing.T) {
		got, err := ParseJSONLoose("```json\n{\"ok\":true}\n```")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		m, ok := got.(map[string]any)
		if !ok || m["ok"] != true {
			t.Fatalf("got=%#v", got)
		}
	})
	t.Run("embedded object", func(t *testing.T) {
		got, err := ParseJSONLoose("Here is the result: {\"a\": 1} thanks")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		m, ok := got.(map[string]any)
		if !ok || m["a"] != float64(1) {
			t.Fatalf("got=%#v", got)
		}
	})
	t.Run("empty and invalid", func(t *testing.T) {
		if _, err := ParseJSONLoose("   "); err == nil {
			t.Fatal("expected error for empty input")
		}
		if _, err := ParseJSONLoose("```json```"); err == nil {
			t.Fatal("expected error for empty fenced input")
		}
	})
}

