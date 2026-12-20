package decision

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"media-decision/internal/protocol"
	"net/http"
	"regexp"
	"strings"
)

func ParseJSONLoose(s string) (any, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("empty JSON content")
	}
	// Strip Markdown code fences if present.
	if strings.HasPrefix(s, "```") {
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		} else {
			s = strings.TrimPrefix(s, "```json")
			s = strings.TrimPrefix(s, "```")
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
		s = strings.TrimSpace(s)
	}
	var v any
	if json.Unmarshal([]byte(s), &v) == nil {
		return v, nil
	}
	for _, p := range [][2]byte{{'{', '}'}, {'[', ']'}} {
		i, j := strings.IndexByte(s, p[0]), strings.LastIndexByte(s, p[1])
		if i >= 0 && j > i && json.Unmarshal([]byte(s[i:j+1]), &v) == nil {
			return v, nil
		}
	}
	return nil, fmt.Errorf("invalid JSON")
}

var nonNameRE = regexp.MustCompile(`[^a-z0-9_]+`)
var nonTagRE = regexp.MustCompile(`[^A-Z0-9_]+`)
var validSanitizedCheckRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func sliceRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func SanitizeGeneratedChecks(raw any) []protocol.Check {
	var xs []any
	switch x := raw.(type) {
	case []any:
		xs = x
	case map[string]any:
		xs, _ = x["checks"].([]any)
	}
	out := []protocol.Check{}
	seen := map[string]bool{}
	for i := 0; i < len(xs); i++ {
		v := xs[i]
		if len(out) >= 8 {
			break
		}
		var m map[string]any
		switch x := v.(type) {
		case string:
			m = map[string]any{"name": fmt.Sprintf("check_%d", len(out)+1), "label": x, "type": "yesno"}
		case map[string]any:
			m = x
		default:
			continue
		}
		n, _ := m["name"].(string)
		n = strings.Trim(nonNameRE.ReplaceAllString(strings.ToLower(strings.TrimSpace(n)), "_"), "_")
		if !validSanitizedCheckRE.MatchString(n) {
			n = fmt.Sprintf("check_%d", len(out)+1)
		}
		if len(n) > 32 {
			n = n[:32]
		}
		label := sliceRunes(firstString(m, "label", "description", "instruction", "question"), 80)
		if label == "" {
			label = n
		}
		rawType, _ := m["type"].(string)
		rawType = strings.ToLower(strings.TrimSpace(rawType))
		typ := rawType
		if typ != "score" && typ != "exclude" && typ != "yesno" {
			if tagStr, _ := m["tag"].(string); strings.TrimSpace(tagStr) != "" {
				typ = "exclude"
			} else {
				typ = "yesno"
			}
		}
		tag := ""
		if typ == "exclude" {
			rawTag, _ := m["tag"].(string)
			tag = strings.ToUpper(strings.TrimSpace(rawTag))
			tag = nonTagRE.ReplaceAllString(tag, "_")
			tag = strings.Trim(tag, "_")
			tag = strings.Trim(sliceRunes(tag, 12), "_")
			if tag == "" {
				tag = strings.Trim(nonTagRE.ReplaceAllString(strings.ToUpper(n), "_"), "_")
				tag = sliceRunes(tag, 8)
				if tag == "" {
					tag = "EXCLUDE"
				}
			}
		}
		unique := n
		for k := 2; seen[unique]; k++ {
			base := n
			if len(base) > 28 {
				base = base[:28]
			}
			unique = fmt.Sprintf("%s_%d", base, k)
			if len(unique) > 32 {
				unique = unique[:32]
			}
		}
		seen[unique] = true
		out = append(out, protocol.Check{Name: unique, Label: label, Type: typ, Tag: tag, Enabled: true})
	}
	hasPrimary := false
	for _, c := range out {
		if c.Name == "matches_brief" {
			hasPrimary = true
			break
		}
	}
	if len(out) > 0 && !hasPrimary {
		out = append([]protocol.Check{{Name: "matches_brief", Label: "核心匹配", Type: "yesno", Tag: "", Enabled: true}}, out...)
		for len(out) > 8 {
			out = out[:len(out)-1]
		}
	}
	return out
}

const generatorSystemPrompt = `你是视觉素材筛选助手。根据用户的筛选需求 (Brief) 生成用于图片/视频并行决策的检测项与分流策略。
只返回一个 JSON 对象，不要输出任何解释或 Markdown。格式：
{"routing_mode":"or|weighted|and","checks":[{"name":"matches_brief","label":"针对 Brief 的清晰具体判断标准","type":"yesno","tag":""}, ...]}
规则：
1. 生成 3-8 个检测项，必须包含 name 为 "matches_brief" 的 yesno 项。请把 matches_brief 的 label 改写成针对当前 Brief 的清晰、无歧义、自包含的是非判断标准，供小型视觉模型直接回答（例如 Brief 为「有人物的包括多个人物」时，label 应写为「画面中是否出现至少一名人物（单人或多人均算满足）」），不要只写笼统的「核心匹配」。
2. 根据 Brief 自动选择 routing_mode："or" 用于包含/概括/备选类需求（包括、或者、任意、只要有、至少一个等）；"and" 用于严格多条件或高质量要求（必须同时、且、全部满足、高清特写等）；其他一般需求用 "weighted"。
3. 每个检测项字段：name（小写英文蛇形命名，仅 a-z0-9_，如 has_lamp）、label（简洁具体中文说明）、type（只能是 yesno / score / exclude）、tag（仅 exclude 需要大写英文短标签，如 BLUR，其余留空字符串）。
4. yesno 表示是非判断（如 是否有灯、画面中是否有人）；score 表示 0-4 分契合度/质量评分；exclude 表示需要排除的问题（如 模糊、过暗、舞台/PPT、空镜）。
5. 仅当用户的 Brief 明确要求画质/排除项（模糊、过暗、过曝、裁切、太小、水印、摩尔纹、翻拍等）时，才生成对应的 exclude 检测项；纯内容查找类 Brief 不要杜撰模糊、过暗等画质排除项。
6. 检测项要具体、可直接根据画面回答，避免与 Brief 无关的通用项。`

// GenerateRulePlan is the generated check list plus the recommended routing
// mode returned by the generator model.
type GenerateRulePlan struct {
	Checks      []protocol.Check
	RoutingMode string
	RawResponse json.RawMessage
}

func parseGeneratedRoutingMode(raw any) string {
	if m, ok := raw.(map[string]any); ok {
		if s, ok := m["routing_mode"].(string); ok {
			switch strings.ToLower(strings.TrimSpace(s)) {
			case protocol.RoutingModeOr:
				return protocol.RoutingModeOr
			case protocol.RoutingModeAnd:
				return protocol.RoutingModeAnd
			case protocol.RoutingModeWeighted, protocol.RoutingModeAuto:
				return protocol.RoutingModeWeighted
			}
		}
	}
	return protocol.RoutingModeWeighted
}

func RequestGenerateRulePlan(ctx context.Context, cl *http.Client, endpoint, model, key, brief string) (GenerateRulePlan, error) {
	if cl == nil {
		cl = SharedHTTPClient()
	}
	userPrompt := "筛选需求 Brief：\n" + brief + "\n\n请生成包含 routing_mode 与检测项的 JSON。"
	base := map[string]any{
		"model":       model,
		"temperature": 0,
		"max_tokens":  1200,
		"messages": []any{
			map[string]string{"role": "system", "content": generatorSystemPrompt},
			map[string]string{"role": "user", "content": userPrompt},
		},
	}
	var lastBody []byte
	var lastErr error
	for i := 0; i < 2; i++ {
		b := map[string]any{}
		for k, v := range base {
			b[k] = v
		}
		if i == 0 {
			b["response_format"] = map[string]string{"type": "json_object"}
		}
		raw, e := json.Marshal(b)
		if e != nil {
			return GenerateRulePlan{}, e
		}
		req, e := http.NewRequestWithContext(ctx, "POST", ResolveEndpoint(endpoint, protocol.ProtocolOpenAIVision), bytes.NewReader(raw))
		if e != nil {
			return GenerateRulePlan{}, e
		}
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		r, e := cl.Do(req)
		if e != nil {
			lastErr = e
			continue
		}
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()
		lastBody = body
		if i == 0 && (r.StatusCode == 400 || r.StatusCode == 422) {
			lastErr = fmt.Errorf("HTTP %d: %s", r.StatusCode, strings.TrimSpace(string(body)))
			continue
		}
		if r.StatusCode < 200 || r.StatusCode >= 300 {
			return GenerateRulePlan{}, fmt.Errorf("HTTP %d: %s", r.StatusCode, strings.TrimSpace(string(body)))
		}
		var v struct {
			Choices []struct {
				Message struct {
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if e = json.Unmarshal(body, &v); e != nil {
			return GenerateRulePlan{}, e
		}
		if len(v.Choices) == 0 {
			return GenerateRulePlan{}, fmt.Errorf("empty response")
		}
		text := extractMessageContent(v.Choices[0].Message.Content)
		x, e := ParseJSONLoose(text)
		if e != nil {
			return GenerateRulePlan{}, e
		}
		checks := SanitizeGeneratedChecks(x)
		if len(checks) == 0 {
			return GenerateRulePlan{}, fmt.Errorf("模型返回内容中没有可用的检测项")
		}
		return GenerateRulePlan{Checks: checks, RoutingMode: parseGeneratedRoutingMode(x), RawResponse: body}, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("request failed")
	}
	if lastBody != nil {
		return GenerateRulePlan{RawResponse: lastBody}, lastErr
	}
	return GenerateRulePlan{}, lastErr
}

// RequestGenerateChecks preserves the legacy generator API while exposing the
// new routing_mode plan through RequestGenerateRulePlan.
func RequestGenerateChecks(ctx context.Context, cl *http.Client, endpoint, model, key, brief string) ([]protocol.Check, json.RawMessage, error) {
	plan, err := RequestGenerateRulePlan(ctx, cl, endpoint, model, key, brief)
	if err != nil {
		return nil, plan.RawResponse, err
	}
	return plan.Checks, plan.RawResponse, nil
}
