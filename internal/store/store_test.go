package store

import (
	"context"
	"encoding/json"
	"media-decision/internal/protocol"
	"strings"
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

func TestBatchOverrideDecisions(t *testing.T) {
	s, e := Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx := context.Background()
	if e = s.CreateSource(ctx, &protocol.Source{ID: "s1", Name: "one", Kind: protocol.SourceKindLocal}); e != nil {
		t.Fatal(e)
	}
	if e = s.CreateSource(ctx, &protocol.Source{ID: "s2", Name: "two", Kind: protocol.SourceKindLocal}); e != nil {
		t.Fatal(e)
	}
	seedAsset := func(source, key string) int64 {
		t.Helper()
		id, err := s.UpsertAsset(ctx, source, protocol.AssetInput{AssetKey: key, RelPath: key, Filename: key, MediaType: "image", Size: 1, Fingerprint: "fp-" + key})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a1 := seedAsset("s1", "a1.jpg")
	a2 := seedAsset("s1", "a2.jpg")
	a3 := seedAsset("s1", "a3.jpg")
	b1 := seedAsset("s2", "b1.jpg")
	const sig = "active-sig"
	mk := func(assetID int64, sourceID, status string, score int, scores map[string]float64, raw string) {
		t.Helper()
		if err := s.UpsertDecision(ctx, &protocol.Decision{
			AssetID: assetID, SourceID: sourceID, RuleSetID: "__workspace__", RuleSignature: sig,
			AssetFingerprint: "fp", Status: status, MatchScore: intp(score), Scores: scores,
			RawResponse: json.RawMessage(raw),
		}); err != nil {
			t.Fatal(err)
		}
	}
	mk(a1, "s1", protocol.StatusKept, 88, map[string]float64{"matches_brief": 88, "ui_legibility": 3}, `{"answers":{"matches_brief":88}}`)
	mk(a2, "s1", protocol.StatusReview, 55, map[string]float64{"matches_brief": 55}, `{"answers":{"matches_brief":55}}`)
	mk(b1, "s2", protocol.StatusKept, 91, map[string]float64{"matches_brief": 91}, `{"answers":{"matches_brief":91}}`)

	updated, sourceID, err := s.BatchOverrideDecisions(ctx, []int64{a1, a1, 0, -1, a2, 999999}, "__workspace__", sig, protocol.StatusFiltered, "manual_batch")
	if err != nil {
		t.Fatalf("BatchOverrideDecisions: %v", err)
	}
	if sourceID != "s1" || len(updated) != 2 || updated[0] != a1 || updated[1] != a2 {
		t.Fatalf("batch result mismatch: ids=%v source=%q", updated, sourceID)
	}
	d1, err := s.GetDecision(ctx, a1, sig)
	if err != nil {
		t.Fatal(err)
	}
	if d1.Status != protocol.StatusFiltered || d1.ReasonTag != "manual_batch" || !d1.ManualOverride ||
		d1.MatchScore == nil || *d1.MatchScore != 88 || d1.Scores["matches_brief"] != 88 ||
		d1.Scores["ui_legibility"] != 3 || !strings.Contains(string(d1.RawResponse), `"matches_brief":88`) {
		t.Fatalf("existing AI fields not preserved for a1: %+v", d1)
	}
	d2, err := s.GetDecision(ctx, a2, sig)
	if err != nil || d2.Status != protocol.StatusFiltered || d2.MatchScore == nil || *d2.MatchScore != 55 || !d2.ManualOverride {
		t.Fatalf("a2 override mismatch: %+v err=%v", d2, err)
	}

	// Cross-source batch returns empty common sourceID; existing scores survive.
	updated, sourceID, err = s.BatchOverrideDecisions(ctx, []int64{a2, b1}, "__workspace__", sig, protocol.StatusKept, "manual_batch_cross")
	if err != nil {
		t.Fatalf("cross-source batch: %v", err)
	}
	if sourceID != "" || len(updated) != 2 {
		t.Fatalf("cross-source result mismatch: ids=%v source=%q", updated, sourceID)
	}
	db1, err := s.GetDecision(ctx, b1, sig)
	if err != nil || db1.Status != protocol.StatusKept || db1.ReasonTag != "manual_batch_cross" ||
		db1.MatchScore == nil || *db1.MatchScore != 91 || db1.Scores["matches_brief"] != 91 || !db1.ManualOverride {
		t.Fatalf("b1 override mismatch: %+v err=%v", db1, err)
	}

	// Asset without existing decision gets a new manual override row.
	updated, sourceID, err = s.BatchOverrideDecisions(ctx, []int64{a3}, "__workspace__", sig, protocol.StatusReview, "manual_new")
	if err != nil || sourceID != "s1" || len(updated) != 1 || updated[0] != a3 {
		t.Fatalf("new decision batch result: ids=%v source=%q err=%v", updated, sourceID, err)
	}
	d3, err := s.GetDecision(ctx, a3, sig)
	if err != nil || d3.Status != protocol.StatusReview || d3.ReasonTag != "manual_new" || !d3.ManualOverride {
		t.Fatalf("a3 new override mismatch: %+v err=%v", d3, err)
	}

	// Empty/invalid IDs is a no-op.
	updated, sourceID, err = s.BatchOverrideDecisions(ctx, []int64{0, -3}, "__workspace__", sig, protocol.StatusFiltered, "x")
	if err != nil || len(updated) != 0 || sourceID != "" {
		t.Fatalf("invalid ids should be no-op: ids=%v source=%q err=%v", updated, sourceID, err)
	}
}

func TestSettingsDefaultsAndPreserveSavedValues(t *testing.T) {
	s, e := Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx := context.Background()

	def := DefaultSettings()
	if def.Concurrency != 2 || def.FrameCount != 2 || def.MaxWidth != 256 {
		t.Fatalf("DefaultSettings concurrency=%d frames=%d max_width=%d want 2/2/256",
			def.Concurrency, def.FrameCount, def.MaxWidth)
	}
	got, e := s.GetSettings(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if got.Concurrency != 2 || got.FrameCount != 2 || got.MaxWidth != 256 {
		t.Fatalf("fresh GetSettings concurrency=%d frames=%d max_width=%d want 2/2/256",
			got.Concurrency, got.FrameCount, got.MaxWidth)
	}

	// Existing user-saved DB values must be loaded as-is, not overwritten by defaults.
	if e := s.SaveSettings(ctx, protocol.Settings{
		Protocol: protocol.ProtocolNativeDecision, Endpoint: "http://d1.test", Model: "m",
		Concurrency: 5, FrameCount: 4, MaxWidth: 768, PreviewCacheMaxMB: 32,
	}); e != nil {
		t.Fatal(e)
	}
	got, e = s.GetSettings(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if got.Concurrency != 5 || got.FrameCount != 4 || got.MaxWidth != 768 {
		t.Fatalf("saved user values changed: concurrency=%d frames=%d max_width=%d want 5/4/768",
			got.Concurrency, got.FrameCount, got.MaxWidth)
	}

	// Zero/invalid max_width falls back to 256; out-of-range values clamp to [128, 1280].
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{raw: "0", want: 256},
		{raw: "64", want: 128},
		{raw: "4096", want: 1280},
		{raw: "512", want: 512},
	} {
		if e := s.SetSetting(ctx, "max_width", tc.raw); e != nil {
			t.Fatal(e)
		}
		got, e = s.GetSettings(ctx)
		if e != nil || got.MaxWidth != tc.want {
			t.Fatalf("raw max_width=%s -> %d err=%v want %d", tc.raw, got.MaxWidth, e, tc.want)
		}
	}
	if e := s.SaveSettings(ctx, protocol.Settings{Concurrency: 5, FrameCount: 4, MaxWidth: 0}); e != nil {
		t.Fatal(e)
	}
	got, e = s.GetSettings(ctx)
	if e != nil || got.MaxWidth != 256 {
		t.Fatalf("SaveSettings zero max_width -> %d err=%v want 256", got.MaxWidth, e)
	}
}

func TestCancelDeleteIntentAndResetDecision(t *testing.T) {
	s, e := Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx := context.Background()
	if e := s.CreateSource(ctx, &protocol.Source{ID: "mob-reset", Name: "mob-reset", Kind: protocol.SourceKindMobile}); e != nil {
		t.Fatal(e)
	}
	seedAsset := func(key string) int64 {
		t.Helper()
		id, err := s.UpsertAsset(ctx, "mob-reset", protocol.AssetInput{
			AssetKey: key, RelPath: "DCIM/" + key, Filename: key,
			MediaType: protocol.MediaTypeImage, Size: 10, Fingerprint: "fp-" + key,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	assetID := seedAsset("IMG_1.JPG")
	asset2ID := seedAsset("IMG_2.JPG")
	const activeSig = "active-rule-sig"
	const oldSig = "historical-rule-sig"
	mkDecision := func(assetID int64, sig, status string, score int) {
		t.Helper()
		sc := intp(score)
		if err := s.UpsertDecision(ctx, &protocol.Decision{
			AssetID: assetID, SourceID: "mob-reset", RuleSetID: "active-rule", RuleSignature: sig,
			AssetFingerprint: "fp", Status: status, MatchScore: sc,
			Scores: map[string]float64{"matches_brief": float64(score)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	mkDecision(assetID, activeSig, protocol.StatusKept, 88)
	mkDecision(assetID, oldSig, protocol.StatusReview, 55)

	createIntent := func(assetID int64, key string) int64 {
		t.Helper()
		if err := s.CreateDeleteIntent(ctx, &protocol.DeleteIntent{
			SourceID: "mob-reset", AssetID: assetID, AssetKey: key, Reason: "test",
		}); err != nil {
			t.Fatal(err)
		}
		list, err := s.ListDeleteIntents(ctx, "mob-reset", protocol.IntentStatePending)
		if err != nil || len(list) == 0 {
			t.Fatalf("list pending intents: %+v err=%v", list, err)
		}
		for _, it := range list {
			if it.AssetID == assetID {
				return it.ID
			}
		}
		t.Fatalf("pending intent for asset %d not found", assetID)
		return 0
	}

	intentID := createIntent(assetID, "IMG_1.JPG")
	gotAssetID, gotKey, err := s.CancelDeleteIntentAndResetDecision(ctx, "mob-reset", intentID, activeSig)
	if err != nil {
		t.Fatalf("cancel intent: %v", err)
	}
	if gotAssetID != assetID || gotKey != "IMG_1.JPG" {
		t.Fatalf("cancel result asset=%d key=%q want %d / IMG_1.JPG", gotAssetID, gotKey, assetID)
	}
	if list, err := s.ListDeleteIntents(ctx, "mob-reset", protocol.IntentStatePending); err != nil || len(list) != 0 {
		t.Fatalf("pending intents after cancel=%+v err=%v", list, err)
	}
	if _, err := s.GetDecision(ctx, assetID, activeSig); err != ErrNotFound {
		t.Fatalf("active decision should be deleted, got err=%v", err)
	}
	old, err := s.GetDecision(ctx, assetID, oldSig)
	if err != nil || old.Status != protocol.StatusReview || old.MatchScore == nil || *old.MatchScore != 55 {
		t.Fatalf("historical decision should remain untouched: %+v err=%v", old, err)
	}

	// Cancelling the same (already deleted) intent returns ErrNotFound.
	if _, _, err := s.CancelDeleteIntentAndResetDecision(ctx, "mob-reset", intentID, activeSig); err != ErrNotFound {
		t.Fatalf("missing intent err=%v want ErrNotFound", err)
	}
	// Non-pending intent returns ErrConflict.
	intent2 := createIntent(asset2ID, "IMG_2.JPG")
	if err := s.ResolveDeleteIntent(ctx, intent2, protocol.IntentStateCancelled, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CancelDeleteIntentAndResetDecision(ctx, "mob-reset", intent2, activeSig); err != ErrConflict {
		t.Fatalf("non-pending intent err=%v want ErrConflict", err)
	}
}
