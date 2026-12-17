package decision

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"media-decision/internal/protocol"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Engine interface {
	Evaluate(context.Context, protocol.Asset, protocol.RuleSet, []string) (map[string]float64, json.RawMessage, int, int, error)
}
type D1 struct {
	Endpoint, Model, APIKey string
	Client                  *http.Client
}

func ResolveEndpoint(raw, proto string) string {
	p := "/v1/chat/completions"
	if proto == protocol.ProtocolNativeDecision {
		p = "/v1/decisions"
	}
	u, e := url.Parse(strings.TrimSpace(raw))
	if e != nil {
		return raw
	}
	if u.Path == "" || u.Path == "/" || u.Path == "/v1" {
		u.Path = p
	}
	return u.String()
}
func buildDecisionState(brief string, frames []string, a protocol.Asset) string {
	p := []string{"你是客观的图片/视频素材筛选决策器。"}
	if brief != "" {
		p = append(p, "创作 Brief："+brief)
	}
	if a.MediaType == protocol.MediaTypeVideo {
		p = append(p, fmt.Sprintf("以下是从视频 %s 按时间顺序抽取的 %d 帧画面，请综合判断。", a.Filename, len(frames)))
	} else if len(frames) > 1 {
		p = append(p, fmt.Sprintf("以下是同一素材的 %d 张相关画面，请综合判断。", len(frames)))
	} else if len(frames) == 1 {
		p = append(p, "以下附有 1 张待判断的画面。")
	}
	return strings.Join(p, "\n")
}
func buildDecisionQuestions(rs protocol.RuleSet) map[string]any {
	q := map[string]any{}
	for _, c := range rs.Checks {
		if !c.Enabled {
			continue
		}
		base := fmt.Sprintf("%s (%s)", c.Label, c.Name)
		if c.Type == protocol.CheckTypeScore {
			q[c.Name] = map[string]any{"type": "score", "instructions": base + "：请评估该素材与创作 Brief 的契合程度，0 分最差、4 分最佳。", "criteria": []string{"0 分 完全不符", "1 分 较差", "2 分 一般", "3 分 良好", "4 分 非常契合"}}
		} else {
			q[c.Name] = map[string]any{"type": "noul", "instructions": base + "：该素材是否满足条件？"}
		}
	}
	return q
}
func convertAnswer(x any) float64 {
	m, ok := x.(map[string]any)
	if !ok {
		return 0
	}
	if n, ok := m["noul"].(float64); ok {
		return n * 100
	}
	if score, ok := m["score"].(float64); ok {
		count := lenMap(m, "legend")
		if count == 0 {
			count = lenMap(m, "probabilities")
		}
		if count > 1 {
			return score * 4 / (count - 1)
		}
		return score
	}
	if n, ok := m["number"].(float64); ok {
		return n
	}
	if c, ok := m["choice"].(string); ok {
		if p, ok := m["probabilities"].(map[string]any); ok {
			if n, ok := p[c].(float64); ok {
				return n * 100
			}
		}
	}
	if n, ok := m["confidence"].(float64); ok {
		return n * 100
	}
	return 0
}
func lenMap(m map[string]any, k string) float64 {
	if x, ok := m[k].(map[string]any); ok {
		return float64(len(x))
	}
	return 0
}
func (d D1) Evaluate(ctx context.Context, a protocol.Asset, rs protocol.RuleSet, frames []string) (map[string]float64, json.RawMessage, int, int, error) {
	if len(frames) > 6 {
		frames = frames[:6]
	}
	body := map[string]any{"model": d.Model, "state": buildDecisionState(rs.Brief, frames, a), "questions": buildDecisionQuestions(rs)}
	if len(frames) > 0 {
		body["images"] = frames
	}
	b, e := json.Marshal(body)
	if e != nil {
		return nil, nil, 0, 0, e
	}
	req, e := http.NewRequestWithContext(ctx, "POST", ResolveEndpoint(d.Endpoint, protocol.ProtocolNativeDecision), bytes.NewReader(b))
	if e != nil {
		return nil, nil, 0, 0, e
	}
	req.Header.Set("Content-Type", "application/json")
	if d.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+d.APIKey)
	}
	cl := d.Client
	if cl == nil {
		cl = http.DefaultClient
	}
	start := time.Now()
	resp, e := cl.Do(req)
	if e != nil {
		return nil, nil, 0, 0, e
	}
	defer resp.Body.Close()
	raw, e := io.ReadAll(resp.Body)
	lat := int(time.Since(start) / time.Millisecond)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, raw, 0, lat, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var v struct {
		Answers   map[string]any `json:"answers"`
		Decisions map[string]any `json:"decisions"`
		Scores    map[string]any `json:"scores"`
		Usage     struct {
			Output     int `json:"output_tokens"`
			Completion int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if e = json.Unmarshal(raw, &v); e != nil {
		return nil, raw, 0, lat, e
	}
	ans := v.Answers
	if ans == nil {
		ans = v.Decisions
	}
	if ans == nil {
		ans = v.Scores
	}
	scores := map[string]float64{}
	for k, x := range ans {
		scores[k] = convertAnswer(x)
	}
	tok := v.Usage.Output
	if tok == 0 {
		tok = v.Usage.Completion
	}
	return scores, raw, tok, lat, nil
}
