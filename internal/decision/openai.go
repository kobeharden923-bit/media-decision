package decision

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"media-decision/internal/protocol"
	"net/http"
	"strings"
	"time"
)

type OpenAI struct {
	Endpoint, Model, APIKey string
	Client                  *http.Client
}

// extractMessageContent handles both string content and OpenAI content-part
// arrays as returned by OpenAI-compatible gateways.
func extractMessageContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []any
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			switch v := p.(type) {
			case string:
				b.WriteString(v)
			case map[string]any:
				if t, ok := v["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
		return b.String()
	}
	return ""
}

func buildOpenAIPrompt(rs protocol.RuleSet) string {
	var b strings.Builder
	b.WriteString("视觉筛选任务 Brief：\"" + rs.Brief + "\"。仅返回严格 JSON 对象。")
	b.WriteString("\n请评估以下启用的检测项并返回 JSON（key 为检测项 name，value 为数字）：")
	b.WriteString("\n值域：yesno 类型为 0-100；exclude 类型为 0-100；score 类型为 0-4。")
	for _, c := range rs.Checks {
		if !c.Enabled {
			continue
		}
		valueRange := "0-100"
		if c.Type == protocol.CheckTypeScore {
			valueRange = "0-4"
		}
		fmt.Fprintf(&b, "\n- name: %s | label: %s | type: %s | 值域: %s", c.Name, c.Label, c.Type, valueRange)
	}
	return b.String()
}

func (o OpenAI) Evaluate(ctx context.Context, a protocol.Asset, rs protocol.RuleSet, frames []string) (map[string]float64, json.RawMessage, int, int, error) {
	if len(frames) > 6 {
		frames = frames[:6]
	}
	content := []any{map[string]any{"type": "text", "text": buildOpenAIPrompt(rs)}}
	for _, f := range frames {
		content = append(content, map[string]any{"type": "image_url", "image_url": map[string]string{"url": f}})
	}
	base := map[string]any{"model": o.Model, "temperature": 0, "max_tokens": 120, "messages": []any{map[string]any{"role": "user", "content": content}}}
	with := func(format bool) []byte {
		b := map[string]any{}
		for k, v := range base {
			b[k] = v
		}
		if format {
			b["response_format"] = map[string]string{"type": "json_object"}
		}
		x, _ := json.Marshal(b)
		return x
	}
	cl := o.Client
	if cl == nil {
		cl = SharedHTTPClient()
	}
	start := time.Now()
	var raw []byte
	var resp *http.Response
	var e error
	for attempt := 0; attempt < 2; attempt++ {
		b := with(attempt == 0)
		var req *http.Request
		req, e = http.NewRequestWithContext(ctx, "POST", ResolveEndpoint(o.Endpoint, protocol.ProtocolOpenAIVision), bytes.NewReader(b))
		if e != nil {
			return nil, nil, 0, int(time.Since(start) / time.Millisecond), e
		}
		req.Header.Set("Content-Type", "application/json")
		if o.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+o.APIKey)
		}
		resp, e = cl.Do(req)
		if e != nil {
			return nil, nil, 0, int(time.Since(start) / time.Millisecond), e
		}
		raw, e = io.ReadAll(resp.Body)
		resp.Body.Close()
		if e != nil {
			return nil, raw, 0, int(time.Since(start) / time.Millisecond), e
		}
		if attempt == 0 && (resp.StatusCode == 400 || resp.StatusCode == 422) {
			continue
		}
		break
	}
	lat := int(time.Since(start) / time.Millisecond)
	if resp == nil {
		return nil, raw, 0, lat, fmt.Errorf("request failed")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, raw, 0, lat, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var v struct {
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if e = json.Unmarshal(raw, &v); e != nil {
		return nil, raw, 0, lat, e
	}
	text := ""
	if len(v.Choices) > 0 {
		text = extractMessageContent(v.Choices[0].Message.Content)
	}
	var val any
	if val, e = ParseJSONLoose(text); e != nil {
		return nil, raw, 0, lat, e
	}
	scores := map[string]float64{}
	if m, ok := val.(map[string]any); ok {
		for k, x := range m {
			if n, ok := x.(float64); ok {
				scores[k] = n
			}
		}
	}
	// Output token counts are intentionally not parsed or reported.
	return scores, raw, 0, lat, nil
}
