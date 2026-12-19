package store

import (
	"context"
	"media-decision/internal/protocol"
	"testing"
)

func TestAssetsAndDecisions(t *testing.T) {
	s, e := Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx := context.Background()
	src := &protocol.Source{ID: "s", Name: "x", Kind: protocol.SourceKindLocal}
	if e = s.CreateSource(ctx, src); e != nil {
		t.Fatal(e)
	}
	rs := &protocol.RuleSet{ID: "r", Name: "r", Checks: []protocol.Check{{Name: "matches_brief", Type: "yesno", Enabled: true}}}
	if e = s.CreateRuleSet(ctx, rs); e != nil {
		t.Fatal(e)
	}
	id, e := s.UpsertAsset(ctx, "s", protocol.AssetInput{AssetKey: "a.jpg", RelPath: "a.jpg", Filename: "a.jpg", MediaType: "image", Size: 1, Fingerprint: "1"})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.UpsertDecision(ctx, &protocol.Decision{AssetID: id, SourceID: "s", RuleSetID: "r", RuleSignature: rs.Signature, AssetFingerprint: "1", Status: "kept", MatchScore: intp(80), Scores: map[string]float64{"matches_brief": 80}}); e != nil {
		t.Fatal(e)
	}
	p, e := s.ListAssets(ctx, protocol.AssetQuery{SourceID: "s", RuleSignature: rs.Signature})
	if e != nil || len(p.Items) != 1 || p.Items[0].Status != "kept" {
		t.Fatal(e, p)
	}
	if e = s.OverrideDecision(ctx, id, "s", "r", rs.Signature, "1", protocol.StatusFiltered, "MANUAL"); e != nil {
		t.Fatal(e)
	}
}
func intp(x int) *int { return &x }

func TestRerouteByRuleSetOnlyMigratesOldSignatureAndHandlesUniqueConflict(t *testing.T) {
	s, e := Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx := context.Background()
	if e = s.CreateSource(ctx, &protocol.Source{ID: "s", Name: "x", Kind: protocol.SourceKindLocal}); e != nil {
		t.Fatal(e)
	}
	a1, e := s.UpsertAsset(ctx, "s", protocol.AssetInput{AssetKey: "a1.jpg", RelPath: "a1.jpg", Filename: "a1.jpg", MediaType: "image", Size: 1, Fingerprint: "f1"})
	if e != nil {
		t.Fatal(e)
	}
	a2, e := s.UpsertAsset(ctx, "s", protocol.AssetInput{AssetKey: "a2.jpg", RelPath: "a2.jpg", Filename: "a2.jpg", MediaType: "image", Size: 2, Fingerprint: "f2"})
	if e != nil {
		t.Fatal(e)
	}
	a3, e := s.UpsertAsset(ctx, "s", protocol.AssetInput{AssetKey: "a3.jpg", RelPath: "a3.jpg", Filename: "a3.jpg", MediaType: "image", Size: 3, Fingerprint: "f3"})
	if e != nil {
		t.Fatal(e)
	}
	newRS := protocol.RuleSet{
		ID: "r", Name: "当前筛选规则", Brief: "b", KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65,
		Signature: "new-sig", Checks: []protocol.Check{{Name: "matches_brief", Type: "yesno", Enabled: true}},
	}
	mkDecision := func(assetID int64, ruleSetID, sig, status string, score int, scores map[string]float64) {
		t.Helper()
		if e := s.UpsertDecision(ctx, &protocol.Decision{
			AssetID: assetID, SourceID: "s", RuleSetID: ruleSetID, RuleSignature: sig,
			AssetFingerprint: "fp", Status: status, MatchScore: intp(score), Scores: scores,
		}); e != nil {
			t.Fatal(e)
		}
	}
	// Asset 1: one decision at oldSig (to migrate) and one unrelated historical
	// decision at a different signature that must never be revived/migrated.
	mkDecision(a1, "r", "old-sig", protocol.StatusKept, 80, map[string]float64{"matches_brief": 80.6})
	mkDecision(a1, "r", "ancient-sig", protocol.StatusFiltered, 10, map[string]float64{"matches_brief": 10})
	// Asset 2: both oldSig and a pre-existing target-sig row exist; reroute must
	// remove the target duplicate before moving oldSig without UNIQUE conflict.
	mkDecision(a2, "r", "old-sig", protocol.StatusReview, 50, map[string]float64{"matches_brief": 90})
	mkDecision(a2, "r", "new-sig", protocol.StatusError, 0, map[string]float64{"matches_brief": 0})
	// Asset 3: same oldSig but originally written under a template rule_set_id;
	// migration must still find it by rule_signature alone.
	mkDecision(a3, "builtin-phone-screenshot", "old-sig", protocol.StatusReview, 40, map[string]float64{"matches_brief": 72})
	mkDecision(a3, "builtin-phone-screenshot", "ancient-sig", protocol.StatusFiltered, 5, map[string]float64{"matches_brief": 5})

	if e := s.RerouteByRuleSet(ctx, "old-sig", newRS); e != nil {
		t.Fatalf("RerouteByRuleSet: %v", e)
	}
	if _, e := s.GetDecision(ctx, a1, "old-sig"); e != ErrNotFound {
		t.Fatalf("asset1 old-sig decision should be migrated away: %v", e)
	}
	if _, e := s.GetDecision(ctx, a2, "old-sig"); e != ErrNotFound {
		t.Fatalf("asset2 old-sig decision should be migrated away: %v", e)
	}
	if _, e := s.GetDecision(ctx, a3, "old-sig"); e != ErrNotFound {
		t.Fatalf("asset3 old-sig decision with template rule_set_id should be migrated away: %v", e)
	}
	stale, e := s.GetDecision(ctx, a1, "ancient-sig")
	if e != nil || stale.RuleSignature != "ancient-sig" || stale.Status != protocol.StatusFiltered || *stale.MatchScore != 10 {
		t.Fatalf("unrelated old signature decision must stay untouched: %+v err=%v", stale, e)
	}
	stale3, e := s.GetDecision(ctx, a3, "ancient-sig")
	if e != nil || stale3.RuleSignature != "ancient-sig" || stale3.RuleSetID != "builtin-phone-screenshot" || stale3.Status != protocol.StatusFiltered || *stale3.MatchScore != 5 {
		t.Fatalf("asset3 unrelated old signature decision must stay untouched: %+v err=%v", stale3, e)
	}
	d1, e := s.GetDecision(ctx, a1, "new-sig")
	if e != nil || d1.RuleSetID != "r" || d1.MatchScore == nil || *d1.MatchScore != 81 || d1.Status != protocol.StatusKept {
		t.Fatalf("asset1 migrated decision mismatch: %+v err=%v", d1, e)
	}
	d2, e := s.GetDecision(ctx, a2, "new-sig")
	if e != nil || d2.RuleSetID != "r" || d2.MatchScore == nil || *d2.MatchScore != 90 || d2.Status != protocol.StatusKept {
		t.Fatalf("asset2 target-conflict migration mismatch: %+v err=%v", d2, e)
	}
	d3, e := s.GetDecision(ctx, a3, "new-sig")
	if e != nil || d3.RuleSetID != "r" || d3.MatchScore == nil || *d3.MatchScore != 72 || d3.Status != protocol.StatusReview {
		t.Fatalf("asset3 cross-rule_set_id same-oldSig migration mismatch: %+v err=%v", d3, e)
	}

	// Rounding alignment with decision.ApplyRoutingRule.
	scoreTypeRS := protocol.RuleSet{Checks: []protocol.Check{{Name: "quality", Type: protocol.CheckTypeScore, Enabled: true}}}
	if _, sc, _ := route(newRS, map[string]float64{"matches_brief": 80.6}); sc != 81 {
		t.Fatalf("yesno rounding score=%d want 81", sc)
	}
	if _, sc, _ := route(scoreTypeRS, map[string]float64{"quality": 3.22}); sc != 81 {
		t.Fatalf("score rounding score=%d want 81", sc)
	}
}
