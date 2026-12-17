package decision

import (
	"math"
	"media-decision/internal/protocol"
	"strings"
)

func ApplyRoutingRule(rs protocol.RuleSet, scores map[string]float64) (string, int, string) {
	var p *protocol.Check
	for i := range rs.Checks {
		if rs.Checks[i].Enabled && rs.Checks[i].Name == "matches_brief" {
			p = &rs.Checks[i]
			break
		}
	}
	if p == nil {
		for i := range rs.Checks {
			if rs.Checks[i].Enabled && rs.Checks[i].Type != "exclude" {
				p = &rs.Checks[i]
				break
			}
		}
	}
	if p == nil && len(rs.Checks) > 0 {
		p = &rs.Checks[0]
	}
	raw := 0.0
	if p != nil {
		raw = scores[p.Name]
	}
	score := int(math.Round(raw))
	if p != nil && p.Type == protocol.CheckTypeScore {
		score = int(math.Round(raw * 25))
	}
	top := 0.0
	tag := ""
	for _, c := range rs.Checks {
		if c.Enabled && c.Type == protocol.CheckTypeExclude && scores[c.Name] > top {
			top = scores[c.Name]
			tag = c.Tag
			if tag == "" {
				tag = strings.ToUpper(c.Name)
			}
		}
	}
	if score >= rs.KeepThreshold && top < float64(rs.ExcludeThreshold-5) {
		return protocol.StatusKept, score, "HIGH MATCH"
	}
	if score <= rs.RejectThreshold || top >= float64(rs.ExcludeThreshold) {
		if top >= float64(rs.ExcludeThreshold-20) {
			return protocol.StatusFiltered, score, tag
		}
		return protocol.StatusFiltered, score, "OFF-BRIEF"
	}
	return protocol.StatusReview, score, "BORDERLINE"
}
