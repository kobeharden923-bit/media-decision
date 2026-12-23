package decision

import (
	"fmt"
	"media-decision/internal/protocol"
	"strconv"
	"strings"
)

func provenanceStatusLabel(status string) string {
	switch status {
	case protocol.StatusKept:
		return "已保留"
	case protocol.StatusReview:
		return "待复核"
	case protocol.StatusFiltered:
		return "已过滤"
	case protocol.StatusError:
		return "错误"
	case protocol.StatusPending:
		return "待处理"
	default:
		if status == "" {
			return "待处理"
		}
		return status
	}
}

func provenanceRoutingMode(rs *protocol.RuleSet) string {
	if rs == nil || rs.Routing == nil {
		return protocol.RoutingModeWeighted
	}
	mode := strings.ToLower(strings.TrimSpace(rs.Routing.Mode))
	switch mode {
	case "", protocol.RoutingModeAuto:
		return protocol.RoutingModeWeighted
	case protocol.RoutingModeWeighted, protocol.RoutingModeOr, protocol.RoutingModeAnd, protocol.RoutingModePrimary:
		return mode
	default:
		return protocol.RoutingModeWeighted
	}
}

func provenanceRoutingModeLabel(mode string) string {
	switch mode {
	case protocol.RoutingModeOr:
		return "宽松召回 OR"
	case protocol.RoutingModeAnd:
		return "严格匹配 AND"
	case protocol.RoutingModePrimary:
		return "仅核心匹配"
	default:
		return "综合加权"
	}
}

func findExcludeHit(rs *protocol.RuleSet, reasonTag string, scores map[string]float64) (tag, label string, score float64, hasScore bool, hit bool) {
	if rs == nil {
		return "", "", 0, false, false
	}
	rt := strings.ToLower(strings.TrimSpace(reasonTag))
	if rt == "" {
		return "", "", 0, false, false
	}
	for _, c := range rs.Checks {
		if c.Type != protocol.CheckTypeExclude || !c.Enabled {
			continue
		}
		cTag := strings.ToLower(strings.TrimSpace(c.Tag))
		cName := strings.ToLower(strings.TrimSpace(c.Name))
		if rt != cTag && rt != cName {
			continue
		}
		disp := strings.TrimSpace(c.Tag)
		if disp == "" {
			disp = strings.ToUpper(strings.TrimSpace(c.Name))
		}
		lbl := strings.TrimSpace(c.Label)
		if lbl == "" {
			lbl = c.Name
		}
		v, ok := scores[c.Name]
		return disp, lbl, v, ok, true
	}
	return "", "", 0, false, false
}

// DescribeProvenance explains the stage and key metrics behind an asset's
// current decision. It is a pure function used by the asset detail API and
// tests.
func DescribeProvenance(asset *protocol.Asset, dec *protocol.Decision, rs *protocol.RuleSet) protocol.DecisionProvenance {
	if dec == nil {
		return protocol.DecisionProvenance{
			Stage:   "pending",
			Label:   "待评估",
			Summary: "尚未评估，等待筛选任务生成判定",
		}
	}

	if dec.ManualOverride {
		label := "人工覆盖"
		if dec.ReasonTag == "manual_batch" {
			label = "人工批量覆盖"
		}
		summary := fmt.Sprintf("人工指定为「%s」", provenanceStatusLabel(dec.Status))
		if rt := strings.TrimSpace(dec.ReasonTag); rt != "" && rt != "manual" && rt != "manual_batch" {
			summary += fmt.Sprintf("（原标签：%s）", rt)
		}
		metrics := map[string]string{}
		if dec.MatchScore != nil {
			metrics["match_score"] = strconv.Itoa(*dec.MatchScore)
		}
		if dec.LatencyMs > 0 {
			metrics["latency_ms"] = fmt.Sprintf("%dms", dec.LatencyMs)
		}
		return protocol.DecisionProvenance{Stage: "manual", Label: label, Summary: summary, Metrics: metrics}
	}

	scores := dec.Scores
	if len(scores) == 0 && asset != nil && len(asset.Scores) > 0 {
		scores = asset.Scores
	}

	if dec.ReasonTag == "SEMANTIC-SKIP" {
		metrics := map[string]string{}
		summary := "SigLIP 语义粗排判定相关度过低，已跳过 d1 精判并直接按过滤处理"
		if prob, ok := scores["semantic_prob"]; ok {
			metrics["semantic_prob"] = fmt.Sprintf("%.1f%%", prob)
			summary = fmt.Sprintf("SigLIP 语义粗排判定相关度仅 %.1f%%，低于粗召回阈值，已跳过 d1 精判并直接按过滤处理", prob)
		}
		if dec.MatchScore != nil {
			metrics["match_score"] = strconv.Itoa(*dec.MatchScore)
		}
		return protocol.DecisionProvenance{Stage: "semantic_skip", Label: "SigLIP 粗排跳过", Summary: summary, Metrics: metrics}
	}

	if dec.ReasonTag == "BURST-SKIP" {
		metrics := map[string]string{}
		summary := "复用同组连拍代表帧的过滤结论，未再调用 d1 精判"
		if asset != nil && asset.Vision != nil && asset.Vision.Sharpness > 0 {
			metrics["sharpness"] = fmt.Sprintf("%.2f", asset.Vision.Sharpness)
			summary += fmt.Sprintf("（本帧清晰度 %.2f）", asset.Vision.Sharpness)
		}
		if dec.MatchScore != nil {
			metrics["match_score"] = strconv.Itoa(*dec.MatchScore)
		}
		return protocol.DecisionProvenance{Stage: "burst_skip", Label: "连拍聚类跳过", Summary: summary, Metrics: metrics}
	}

	if dec.Status == protocol.StatusError {
		msg := strings.TrimSpace(dec.ErrorMsg)
		if msg == "" {
			msg = "未返回错误信息"
		}
		summary := "d1 精判评估异常：" + msg
		metrics := map[string]string{}
		if dec.LatencyMs > 0 {
			metrics["latency_ms"] = fmt.Sprintf("%dms", dec.LatencyMs)
		}
		return protocol.DecisionProvenance{Stage: "error", Label: "评估异常", Summary: summary, Metrics: metrics}
	}

	switch dec.Status {
	case protocol.StatusKept, protocol.StatusReview, protocol.StatusFiltered:
		calibrated := rs != nil && rs.Routing != nil && rs.Routing.Calibration != nil
		stage := "d1_route"
		label := "d1 精判 · " + provenanceRoutingModeLabel(provenanceRoutingMode(rs))
		if calibrated {
			stage = "calibrated_route"
			label = "d1 精判 · 校准路由"
		}
		metrics := map[string]string{}
		scoreText := "—"
		if dec.MatchScore != nil {
			scoreText = strconv.Itoa(*dec.MatchScore)
			metrics["match_score"] = scoreText
		}
		metrics["latency_ms"] = fmt.Sprintf("%dms", dec.LatencyMs)
		if calibrated {
			metrics["routing_mode"] = "校准路由"
		} else {
			metrics["routing_mode"] = provenanceRoutingModeLabel(provenanceRoutingMode(rs))
		}
		summary := fmt.Sprintf("d1 精判输出「%s」（匹配分 %s）", provenanceStatusLabel(dec.Status), scoreText)
		if calibrated {
			summary += "，经自动校准模型重算分流"
		} else {
			summary += "，按分流策略「" + provenanceRoutingModeLabel(provenanceRoutingMode(rs)) + "」路由"
		}
		if tag, lbl, sc, hasSc, hit := findExcludeHit(rs, dec.ReasonTag, scores); hit {
			metrics["exclude_tag"] = tag
			if hasSc {
				metrics["exclude_score"] = fmt.Sprintf("%.1f", sc)
				summary += fmt.Sprintf("；命中排除项「%s」（%s，分值 %.1f）", lbl, tag, sc)
			} else {
				summary += fmt.Sprintf("；命中排除项「%s」（%s）", lbl, tag)
			}
		}
		return protocol.DecisionProvenance{Stage: stage, Label: label, Summary: summary, Metrics: metrics}
	}

	if asset != nil {
		switch asset.Status {
		case protocol.StatusKept, protocol.StatusReview, protocol.StatusFiltered, protocol.StatusError:
			// Fall back to asset fields when the decision structure is sparse.
			cp := *dec
			cp.Status = asset.Status
			if cp.MatchScore == nil {
				cp.MatchScore = asset.MatchScore
			}
			if cp.ReasonTag == "" {
				cp.ReasonTag = asset.ReasonTag
			}
			if len(cp.Scores) == 0 {
				cp.Scores = asset.Scores
			}
			if cp.ErrorMsg == "" {
				cp.ErrorMsg = asset.ErrorMsg
			}
			return DescribeProvenance(asset, &cp, rs)
		}
	}
	return protocol.DecisionProvenance{
		Stage:   "pending",
		Label:   "待评估",
		Summary: "尚未评估，等待筛选任务生成判定",
	}
}
