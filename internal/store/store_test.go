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
