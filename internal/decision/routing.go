package decision

import (
	"math"
	"media-decision/internal/protocol"
	"strings"
)

func normalizeCheckScore(c protocol.Check, raw float64) float64 {
	if math.IsNaN(raw) || math.IsInf(raw, 0) {
		raw = 0
	}
	v := raw
	if c.Type == protocol.CheckTypeScore {
		v = raw * 25
	}
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func routingMode(rs protocol.RuleSet) string {
	if rs.Routing == nil {
		return protocol.RoutingModeWeighted
	}
	mode := strings.ToLower(strings.TrimSpace(rs.Routing.Mode))
	switch mode {
	case "", protocol.RoutingModeAuto:
		return protocol.RoutingModeWeighted
	case protocol.RoutingModeOr, protocol.RoutingModeAnd, protocol.RoutingModePrimary, protocol.RoutingModeWeighted:
		return mode
	default:
		return protocol.RoutingModeWeighted
	}
}

func primaryCheck(rs protocol.RuleSet) *protocol.Check {
	for i := range rs.Checks {
		if rs.Checks[i].Enabled && rs.Checks[i].Name == "matches_brief" {
			return &rs.Checks[i]
		}
	}
	for i := range rs.Checks {
		if rs.Checks[i].Enabled && rs.Checks[i].Type != protocol.CheckTypeExclude {
			return &rs.Checks[i]
		}
	}
	if len(rs.Checks) > 0 {
		return &rs.Checks[0]
	}
	return nil
}

func computeBaseRoutingScore(rs protocol.RuleSet, scores map[string]float64) float64 {
	mode := routingMode(rs)
	if mode == protocol.RoutingModePrimary {
		p := primaryCheck(rs)
		if p == nil {
			return 0
		}
		return normalizeCheckScore(*p, scores[p.Name])
	}
	positive := make([]protocol.Check, 0, len(rs.Checks))
	for _, c := range rs.Checks {
		if c.Enabled && c.Type != protocol.CheckTypeExclude {
			positive = append(positive, c)
		}
	}
	if len(positive) == 0 {
		return 0
	}
	switch mode {
	case protocol.RoutingModeOr:
		var matches *protocol.Check
		best := 0.0
		hasSpecific := false
		for i := range positive {
			c := positive[i]
			if c.Name == "matches_brief" {
				cp := c
				matches = &cp
				continue
			}
			hasSpecific = true
			v := normalizeCheckScore(c, scores[c.Name])
			if v > best {
				best = v
			}
		}
		if hasSpecific {
			return best
		}
		if matches != nil {
			return normalizeCheckScore(*matches, scores[matches.Name])
		}
		return 0
	case protocol.RoutingModeAnd:
		lowest := math.Inf(1)
		for _, c := range positive {
			v := normalizeCheckScore(c, scores[c.Name])
			if v < lowest {
				lowest = v
			}
		}
		if math.IsInf(lowest, 1) {
			return 0
		}
		return lowest
	default: // weighted
		if len(positive) == 1 {
			return normalizeCheckScore(positive[0], scores[positive[0].Name])
		}
		var matches *protocol.Check
		others := make([]protocol.Check, 0, len(positive))
		for i := range positive {
			c := positive[i]
			if c.Name == "matches_brief" {
				cp := c
				matches = &cp
				continue
			}
			others = append(others, c)
		}
		if matches != nil && len(others) > 0 {
			avg := 0.0
			for _, c := range others {
				avg += normalizeCheckScore(c, scores[c.Name])
			}
			avg /= float64(len(others))
			return 0.3*normalizeCheckScore(*matches, scores[matches.Name]) + 0.7*avg
		}
		sum := 0.0
		for _, c := range positive {
			sum += normalizeCheckScore(c, scores[c.Name])
		}
		return sum / float64(len(positive))
	}
}

func sigmoid(z float64) float64 {
	if z >= 0 {
		return 1 / (1 + math.Exp(-z))
	}
	e := math.Exp(z)
	return e / (1 + e)
}

func calibratedScore(rs protocol.RuleSet, scores map[string]float64, cal *protocol.CalibrationModel) float64 {
	z := cal.Bias
	for _, c := range rs.Checks {
		if !c.Enabled {
			continue
		}
		w, ok := cal.Weights[c.Name]
		if !ok {
			continue
		}
		z += w * (normalizeCheckScore(c, scores[c.Name]) / 100.0)
	}
	return sigmoid(z) * 100
}

func computeRoutingScore(rs protocol.RuleSet, scores map[string]float64) float64 {
	if rs.Routing != nil && rs.Routing.Calibration != nil && len(rs.Routing.Calibration.Weights) > 0 {
		return calibratedScore(rs, scores, rs.Routing.Calibration)
	}
	return computeBaseRoutingScore(rs, scores)
}

func excludeVeto(rs protocol.RuleSet, scores map[string]float64, skip map[string]bool) (float64, string) {
	top := 0.0
	tag := ""
	for _, c := range rs.Checks {
		if !c.Enabled || c.Type != protocol.CheckTypeExclude || skip[c.Name] {
			continue
		}
		v := normalizeCheckScore(c, scores[c.Name])
		if v > top {
			top = v
			tag = c.Tag
			if tag == "" {
				tag = strings.ToUpper(c.Name)
			}
		}
	}
	return top, tag
}

func relaxedExcludeSet(rs protocol.RuleSet) map[string]bool {
	if rs.Routing == nil || rs.Routing.Calibration == nil || len(rs.Routing.Calibration.RelaxedExcludes) == 0 {
		return nil
	}
	out := make(map[string]bool, len(rs.Routing.Calibration.RelaxedExcludes))
	for _, name := range rs.Routing.Calibration.RelaxedExcludes {
		name = strings.TrimSpace(name)
		if name != "" {
			out[name] = true
		}
	}
	return out
}

func ApplyRoutingRule(rs protocol.RuleSet, scores map[string]float64) (string, int, string) {
	scoreRaw := computeRoutingScore(rs, scores)
	score := int(math.Round(scoreRaw))
	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}
	top, tag := excludeVeto(rs, scores, relaxedExcludeSet(rs))
	if score >= rs.KeepThreshold && top < float64(rs.ExcludeThreshold-5) {
		return protocol.StatusKept, score, "HIGH MATCH"
	}
	if score <= rs.RejectThreshold || top >= float64(rs.ExcludeThreshold) {
		if top >= float64(rs.ExcludeThreshold-20) && tag != "" {
			return protocol.StatusFiltered, score, tag
		}
		return protocol.StatusFiltered, score, "OFF-BRIEF"
	}
	return protocol.StatusReview, score, "BORDERLINE"
}
