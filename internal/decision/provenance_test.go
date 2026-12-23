package decision

import (
	"media-decision/internal/protocol"
	"strings"
	"testing"
)

func TestDescribeProvenanceAllStages(t *testing.T) {
	score84 := 84
	score11 := 11
	rule := &protocol.RuleSet{
		Checks: []protocol.Check{
			{Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true},
			{Name: "has_watermark", Label: "水印", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "WATERMARK"},
		},
		Routing: &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted},
	}

	t.Run("pending", func(t *testing.T) {
		asset := &protocol.Asset{ID: 1, Filename: "a.jpg", Status: protocol.StatusPending}
		got := DescribeProvenance(asset, nil, rule)
		if got.Stage != "pending" || got.Label != "待评估" || got.Summary == "" {
			t.Fatalf("pending provenance wrong: %+v", got)
		}
	})

	t.Run("manual", func(t *testing.T) {
		dec := &protocol.Decision{Status: protocol.StatusKept, MatchScore: &score84, ReasonTag: "manual", ManualOverride: true, LatencyMs: 12}
		got := DescribeProvenance(&protocol.Asset{ID: 1}, dec, rule)
		if got.Stage != "manual" || got.Label != "人工覆盖" || !strings.Contains(got.Summary, "人工指定为「已保留」") {
			t.Fatalf("manual provenance wrong: %+v", got)
		}
		if got.Metrics["match_score"] != "84" || got.Metrics["latency_ms"] != "12ms" {
			t.Fatalf("manual metrics wrong: %+v", got.Metrics)
		}
		if strings.Contains(got.Summary, "原标签") {
			t.Fatalf("manual without original tag should not mention 原标签: %s", got.Summary)
		}
	})

	t.Run("manual_batch", func(t *testing.T) {
		dec := &protocol.Decision{Status: protocol.StatusFiltered, ReasonTag: "manual_batch", ManualOverride: true}
		got := DescribeProvenance(&protocol.Asset{ID: 1}, dec, rule)
		if got.Stage != "manual" || got.Label != "人工批量覆盖" || !strings.Contains(got.Summary, "已过滤") {
			t.Fatalf("manual_batch provenance wrong: %+v", got)
		}
	})

	t.Run("manual_preserves_original_tag", func(t *testing.T) {
		dec := &protocol.Decision{Status: protocol.StatusKept, ReasonTag: "OFF-BRIEF", ManualOverride: true}
		got := DescribeProvenance(&protocol.Asset{ID: 1}, dec, rule)
		if !strings.Contains(got.Summary, "原标签：OFF-BRIEF") {
			t.Fatalf("manual should mention original tag: %s", got.Summary)
		}
	})

	t.Run("semantic_skip", func(t *testing.T) {
		dec := &protocol.Decision{
			Status: protocol.StatusFiltered, MatchScore: &score11, ReasonTag: "SEMANTIC-SKIP",
			Scores: map[string]float64{"semantic_prob": 11.4},
		}
		got := DescribeProvenance(&protocol.Asset{ID: 2}, dec, rule)
		if got.Stage != "semantic_skip" || got.Label != "SigLIP 粗排跳过" {
			t.Fatalf("semantic_skip provenance wrong: %+v", got)
		}
		if got.Metrics["semantic_prob"] != "11.4%" || !strings.Contains(got.Summary, "11.4%") || !strings.Contains(got.Summary, "跳过 d1") {
			t.Fatalf("semantic_skip metrics/summary wrong: %+v", got)
		}
	})

	t.Run("burst_skip", func(t *testing.T) {
		dec := &protocol.Decision{
			Status: protocol.StatusFiltered, MatchScore: &score11, ReasonTag: "BURST-SKIP",
			Scores: map[string]float64{"matches_brief": 11},
		}
		asset := &protocol.Asset{ID: 3, Vision: &protocol.AssetVision{Sharpness: 0.82}}
		got := DescribeProvenance(asset, dec, rule)
		if got.Stage != "burst_skip" || got.Label != "连拍聚类跳过" {
			t.Fatalf("burst_skip provenance wrong: %+v", got)
		}
		if got.Metrics["sharpness"] != "0.82" || !strings.Contains(got.Summary, "0.82") || !strings.Contains(got.Summary, "代表帧") {
			t.Fatalf("burst_skip metrics/summary wrong: %+v", got)
		}
	})

	t.Run("error", func(t *testing.T) {
		dec := &protocol.Decision{Status: protocol.StatusError, ErrorMsg: "empty image body", LatencyMs: 5}
		got := DescribeProvenance(&protocol.Asset{ID: 4}, dec, rule)
		if got.Stage != "error" || got.Label != "评估异常" || !strings.Contains(got.Summary, "empty image body") {
			t.Fatalf("error provenance wrong: %+v", got)
		}
	})

	t.Run("d1_route_with_exclude_hit", func(t *testing.T) {
		rs := &protocol.RuleSet{
			Checks: []protocol.Check{
				{Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true},
				{Name: "has_watermark", Label: "水印", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "WATERMARK"},
			},
			Routing: &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted},
		}
		dec := &protocol.Decision{
			Status: protocol.StatusFiltered, MatchScore: &score84, ReasonTag: "WATERMARK", LatencyMs: 215,
			Scores: map[string]float64{"matches_brief": 84, "has_watermark": 78},
		}
		got := DescribeProvenance(&protocol.Asset{ID: 5}, dec, rs)
		if got.Stage != "d1_route" || got.Label != "d1 精判 · 综合加权" {
			t.Fatalf("d1_route provenance wrong: %+v", got)
		}
		if got.Metrics["match_score"] != "84" || got.Metrics["latency_ms"] != "215ms" ||
			got.Metrics["exclude_tag"] != "WATERMARK" || got.Metrics["exclude_score"] != "78.0" {
			t.Fatalf("d1_route metrics wrong: %+v", got.Metrics)
		}
		if !strings.Contains(got.Summary, "水印") || !strings.Contains(got.Summary, "WATERMARK") || !strings.Contains(got.Summary, "78.0") {
			t.Fatalf("d1_route exclude summary wrong: %s", got.Summary)
		}
	})

	t.Run("d1_route_routing_modes", func(t *testing.T) {
		for _, tc := range []struct {
			mode string
			want string
		}{
			{"", "综合加权"},
			{"weighted", "综合加权"},
			{"or", "宽松召回 OR"},
			{"and", "严格匹配 AND"},
			{"primary", "仅核心匹配"},
		} {
			rs := &protocol.RuleSet{
				Checks:  []protocol.Check{{Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true}},
				Routing: &protocol.RoutingConfig{Mode: tc.mode},
			}
			dec := &protocol.Decision{Status: protocol.StatusKept, MatchScore: &score84, ReasonTag: "HIGH MATCH", LatencyMs: 30, Scores: map[string]float64{"matches_brief": 84}}
			got := DescribeProvenance(&protocol.Asset{ID: 6}, dec, rs)
			if got.Stage != "d1_route" || got.Label != "d1 精判 · "+tc.want {
				t.Fatalf("mode %q label=%q want %q", tc.mode, got.Label, "d1 精判 · "+tc.want)
			}
		}
	})

	t.Run("calibrated_route", func(t *testing.T) {
		rs := &protocol.RuleSet{
			Checks: []protocol.Check{{Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true}},
			Routing: &protocol.RoutingConfig{
				Mode: protocol.RoutingModeWeighted,
				Calibration: &protocol.CalibrationModel{
					Weights: map[string]float64{"matches_brief": 2.5}, Bias: -1,
				},
			},
		}
		dec := &protocol.Decision{Status: protocol.StatusReview, MatchScore: &score84, ReasonTag: "BORDERLINE", LatencyMs: 41, Scores: map[string]float64{"matches_brief": 84}}
		got := DescribeProvenance(&protocol.Asset{ID: 7}, dec, rs)
		if got.Stage != "calibrated_route" || got.Label != "d1 精判 · 校准路由" {
			t.Fatalf("calibrated provenance wrong: %+v", got)
		}
		if got.Metrics["routing_mode"] != "校准路由" || !strings.Contains(got.Summary, "校准") {
			t.Fatalf("calibrated metrics/summary wrong: %+v", got)
		}
	})
}
