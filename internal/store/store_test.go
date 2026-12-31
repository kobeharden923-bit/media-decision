package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"media-decision/internal/decision"
	"media-decision/internal/protocol"
	"path/filepath"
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
	if _, sc, _ := decision.ApplyRoutingRule(newRS, map[string]float64{"matches_brief": 80.6}); sc != 81 {
		t.Fatalf("yesno rounding score=%d want 81", sc)
	}
	if _, sc, _ := decision.ApplyRoutingRule(scoreTypeRS, map[string]float64{"quality": 3.22}); sc != 81 {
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
	if def.Concurrency != 2 || def.FrameCount != 2 || def.MaxWidth != 256 || !def.BurstSkipEnabled {
		t.Fatalf("DefaultSettings concurrency=%d frames=%d max_width=%d burst_skip=%v want 2/2/256/true",
			def.Concurrency, def.FrameCount, def.MaxWidth, def.BurstSkipEnabled)
	}
	got, e := s.GetSettings(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if got.Concurrency != 2 || got.FrameCount != 2 || got.MaxWidth != 256 || !got.BurstSkipEnabled {
		t.Fatalf("fresh GetSettings concurrency=%d frames=%d max_width=%d burst_skip=%v want 2/2/256/true",
			got.Concurrency, got.FrameCount, got.MaxWidth, got.BurstSkipEnabled)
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
	if e := s.SaveSettings(ctx, protocol.Settings{Concurrency: 5, FrameCount: 4, MaxWidth: 0, BurstSkipEnabled: false}); e != nil {
		t.Fatal(e)
	}
	got, e = s.GetSettings(ctx)
	if e != nil || got.MaxWidth != 256 || got.BurstSkipEnabled {
		t.Fatalf("SaveSettings zero max_width/burst_skip -> %d/%v err=%v want 256/false", got.MaxWidth, got.BurstSkipEnabled, e)
	}
	if e := s.SetSetting(ctx, "burst_skip_enabled", "true"); e != nil {
		t.Fatal(e)
	}
	got, e = s.GetSettings(ctx)
	if e != nil || !got.BurstSkipEnabled {
		t.Fatalf("GetSettings burst_skip_enabled=true -> %v err=%v", got.BurstSkipEnabled, e)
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

func TestMigrationV1ToV2PreservesRulesAndDecisions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSource(ctx, &protocol.Source{ID: "legacy-src", Name: "旧源", Kind: protocol.SourceKindLocal}); err != nil {
		t.Fatal(err)
	}
	legacyRule := &protocol.RuleSet{
		ID: "legacy-rule", Name: "旧规则", Brief: "旧版规则",
		Checks:        []protocol.Check{{Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true}},
		KeepThreshold: 80, RejectThreshold: 30, ExcludeThreshold: 60,
	}
	if err := s.CreateRuleSet(ctx, legacyRule); err != nil {
		t.Fatal(err)
	}
	assetID, err := s.UpsertAsset(ctx, "legacy-src", protocol.AssetInput{
		AssetKey: "old.jpg", RelPath: "old.jpg", Filename: "old.jpg", MediaType: "image", Size: 12, Fingerprint: "fp-old",
	})
	if err != nil {
		t.Fatal(err)
	}
	oldScore := 88
	if err := s.UpsertDecision(ctx, &protocol.Decision{
		AssetID: assetID, SourceID: "legacy-src", RuleSetID: legacyRule.ID, RuleSignature: legacyRule.Signature,
		AssetFingerprint: "fp-old", Status: protocol.StatusKept, MatchScore: &oldScore,
		Scores: map[string]float64{"matches_brief": 88}, ReasonTag: "HIGH MATCH",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `ALTER TABLE rule_sets DROP COLUMN routing_config_json`); err != nil {
		raw.Close()
		t.Fatalf("simulate v1 schema: %v", err)
	}
	if _, err := raw.ExecContext(ctx, `PRAGMA user_version = 1`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	migrated, err := Open(path)
	if err != nil {
		t.Fatalf("reopen v1 database: %v", err)
	}
	defer migrated.Close()
	var version int
	if err := migrated.ReadDB().QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("user_version=%d want %d", version, schemaVersion)
	}
	rows, err := migrated.ReadDB().QueryContext(ctx, `PRAGMA table_info(rule_sets)`)
	if err != nil {
		t.Fatal(err)
	}
	hasRoutingCol := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, colType string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if name == "routing_config_json" {
			hasRoutingCol = true
		}
	}
	rows.Close()
	if !hasRoutingCol {
		t.Fatal("routing_config_json column missing after v1->v2 migration")
	}

	gotRule, err := migrated.GetRuleSet(ctx, legacyRule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRule.Brief != legacyRule.Brief || gotRule.Signature != legacyRule.Signature ||
		len(gotRule.Checks) != 1 || gotRule.Checks[0].Name != "matches_brief" || gotRule.Routing != nil {
		t.Fatalf("legacy rule not preserved: %+v", gotRule)
	}
	gotDecision, err := migrated.GetDecision(ctx, assetID, legacyRule.Signature)
	if err != nil {
		t.Fatalf("legacy decision lost: %v", err)
	}
	if gotDecision.Status != protocol.StatusKept || gotDecision.MatchScore == nil || *gotDecision.MatchScore != 88 ||
		gotDecision.Scores["matches_brief"] != 88 {
		t.Fatalf("legacy decision not preserved: %+v", gotDecision)
	}
}

func TestRoutingConfigPersistenceAndSignature(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mk := func(id, name string, routing *protocol.RoutingConfig) *protocol.RuleSet {
		rs := &protocol.RuleSet{
			ID: id, Name: name, Brief: "有猫", Checks: []protocol.Check{
				{Name: "matches_brief", Label: "核心", Type: protocol.CheckTypeYesNo, Enabled: true},
				{Name: "has_cat", Label: "有猫", Type: protocol.CheckTypeYesNo, Enabled: true},
			},
			KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65, Routing: routing,
		}
		if err := s.CreateRuleSet(ctx, rs); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		return rs
	}
	r1 := mk("r1", "规则一", &protocol.RoutingConfig{
		Mode: protocol.RoutingModeAuto,
		Calibration: &protocol.CalibrationModel{
			Weights: map[string]float64{"has_cat": 1.4, "matches_brief": 0.2}, Bias: -0.1,
			RelaxedExcludes: []string{" blur ", "dark", "blur", ""},
		},
	})
	got, err := s.GetRuleSet(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Routing == nil || got.Routing.Mode != protocol.RoutingModeWeighted ||
		got.Routing.Calibration == nil || got.Routing.Calibration.Bias != -0.1 ||
		got.Routing.Calibration.Weights["has_cat"] != 1.4 ||
		strings.Join(got.Routing.Calibration.RelaxedExcludes, ",") != "blur,dark" {
		t.Fatalf("normalized routing not persisted: %+v", got.Routing)
	}
	if got.Signature != r1.Signature {
		t.Fatalf("signature changed on round trip: got=%s want=%s", got.Signature, r1.Signature)
	}
	r2 := mk("r2", "规则二", &protocol.RoutingConfig{
		Mode: protocol.RoutingModeWeighted,
		Calibration: &protocol.CalibrationModel{
			Weights: map[string]float64{"matches_brief": 0.2, "has_cat": 1.4}, Bias: -0.1,
			RelaxedExcludes: []string{"dark", "blur"},
		},
	})
	if r2.Signature != r1.Signature {
		t.Fatalf("equivalent canonical routing should share signature: %s vs %s", r2.Signature, r1.Signature)
	}
	r3 := mk("r3", "规则三", &protocol.RoutingConfig{Mode: protocol.RoutingModeOr})
	if r3.Signature == r1.Signature {
		t.Fatal("different routing mode must change signature")
	}
	r3.Routing.Mode = protocol.RoutingModeAnd
	if err := s.UpdateRuleSet(ctx, r3); err != nil {
		t.Fatal(err)
	}
	updated, err := s.GetRuleSet(ctx, "r3")
	if err != nil || updated.Routing == nil || updated.Routing.Mode != protocol.RoutingModeAnd || updated.Signature != r3.Signature {
		t.Fatalf("update routing persistence mismatch: %+v err=%v", updated, err)
	}
	// SaveActiveRule persists calibration too.
	active, err := s.GetActiveRule(ctx)
	if err != nil {
		t.Fatal(err)
	}
	active.Routing = &protocol.RoutingConfig{
		Mode: protocol.RoutingModeOr,
		Calibration: &protocol.CalibrationModel{
			Weights: map[string]float64{"has_people": 2.1}, Bias: 0.25, RelaxedExcludes: []string{"blur"},
			ManualKeptCount: 4, ManualFilteredCount: 2, Summary: "测试", UpdatedAt: "2026-01-01T00:00:00Z",
		},
	}
	if err := s.SaveActiveRule(ctx, active); err != nil {
		t.Fatal(err)
	}
	reloaded, err := s.GetActiveRule(ctx)
	if err != nil || reloaded.Routing == nil || reloaded.Routing.Mode != protocol.RoutingModeOr ||
		reloaded.Routing.Calibration == nil || reloaded.Routing.Calibration.Weights["has_people"] != 2.1 ||
		reloaded.Routing.Calibration.ManualKeptCount != 4 || reloaded.Signature != active.Signature {
		t.Fatalf("active routing not persisted: %+v err=%v", reloaded, err)
	}
	// Invalid mode rejected.
	bad := &protocol.RuleSet{
		ID: "bad", Name: "bad", Brief: "b",
		Checks:  []protocol.Check{{Name: "matches_brief", Type: protocol.CheckTypeYesNo, Enabled: true}},
		Routing: &protocol.RoutingConfig{Mode: "bogus"},
	}
	if err := s.CreateRuleSet(ctx, bad); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("invalid routing mode err=%v want ErrInvalidArgument", err)
	}
}

func TestRerouteByRuleSetUsesWeightedRoutingAndPreservesManualOverride(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateSource(ctx, &protocol.Source{ID: "rr", Name: "rr", Kind: protocol.SourceKindMobile}); err != nil {
		t.Fatal(err)
	}
	a1, _ := s.UpsertAsset(ctx, "rr", protocol.AssetInput{AssetKey: "a1.jpg", RelPath: "a1.jpg", Filename: "a1.jpg", MediaType: "image", Size: 1, Fingerprint: "f1"})
	a2, _ := s.UpsertAsset(ctx, "rr", protocol.AssetInput{AssetKey: "a2.jpg", RelPath: "a2.jpg", Filename: "a2.jpg", MediaType: "image", Size: 2, Fingerprint: "f2"})
	oldScore1, oldScore2 := 10, 20
	if err := s.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a1, SourceID: "rr", RuleSetID: "r", RuleSignature: "old-rr", AssetFingerprint: "f1",
		Status: protocol.StatusFiltered, MatchScore: &oldScore1,
		Scores: map[string]float64{"matches_brief": 60, "has_people": 90, "blurry_or_dark": 10},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a2, SourceID: "rr", RuleSetID: "r", RuleSignature: "old-rr", AssetFingerprint: "f2",
		Status: protocol.StatusKept, MatchScore: &oldScore2, ManualOverride: true, ReasonTag: "manual",
		Scores: map[string]float64{"matches_brief": 10, "has_people": 5, "blurry_or_dark": 80},
	}); err != nil {
		t.Fatal(err)
	}
	next := protocol.RuleSet{
		ID: "r", Name: "r", Brief: "b",
		Checks: []protocol.Check{
			{Name: "matches_brief", Type: protocol.CheckTypeYesNo, Enabled: true},
			{Name: "has_people", Type: protocol.CheckTypeYesNo, Enabled: true},
			{Name: "blurry_or_dark", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "BLUR"},
		},
		KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65,
		Routing: &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted}, Signature: "new-rr",
	}
	if err := s.RerouteByRuleSet(ctx, "old-rr", next); err != nil {
		t.Fatal(err)
	}
	d1, err := s.GetDecision(ctx, a1, "new-rr")
	if err != nil || d1.Status != protocol.StatusKept || d1.MatchScore == nil || *d1.MatchScore != 81 || d1.ReasonTag != "HIGH MATCH" {
		t.Fatalf("weighted reroute result wrong: %+v err=%v", d1, err)
	}
	d2, err := s.GetDecision(ctx, a2, "new-rr")
	if err != nil || d2.Status != protocol.StatusKept || !d2.ManualOverride || d2.MatchScore == nil || *d2.MatchScore != 20 ||
		d2.ReasonTag != "manual" || d2.RuleSignature != "new-rr" {
		t.Fatalf("manual override not preserved during reroute: %+v err=%v", d2, err)
	}
	if _, err := s.GetDecision(ctx, a1, "old-rr"); err != ErrNotFound {
		t.Fatalf("old signature row should be migrated: %v", err)
	}
}

func TestRerouteByRuleSetPreservesTargetManualAndErrorRows(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateSource(ctx, &protocol.Source{ID: "rr2", Name: "rr2", Kind: protocol.SourceKindMobile}); err != nil {
		t.Fatal(err)
	}
	a1, _ := s.UpsertAsset(ctx, "rr2", protocol.AssetInput{AssetKey: "a1.jpg", RelPath: "a1.jpg", Filename: "a1.jpg", MediaType: "image", Size: 1, Fingerprint: "f1"})
	a2, _ := s.UpsertAsset(ctx, "rr2", protocol.AssetInput{AssetKey: "a2.jpg", RelPath: "a2.jpg", Filename: "a2.jpg", MediaType: "image", Size: 2, Fingerprint: "f2"})
	a3, _ := s.UpsertAsset(ctx, "rr2", protocol.AssetInput{AssetKey: "a3.jpg", RelPath: "a3.jpg", Filename: "a3.jpg", MediaType: "image", Size: 3, Fingerprint: "f3"})
	next := protocol.RuleSet{
		ID: "r2", Name: "r2", Brief: "b",
		Checks: []protocol.Check{
			{Name: "matches_brief", Type: protocol.CheckTypeYesNo, Enabled: true},
			{Name: "has_people", Type: protocol.CheckTypeYesNo, Enabled: true},
			{Name: "blurry_or_dark", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "BLUR"},
		},
		KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65,
		Routing: &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted}, Signature: "target-sig",
	}
	// Existing manual override already on target signature for a1 must stay untouched.
	protectedScore := 99
	if err := s.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a1, SourceID: "rr2", RuleSetID: next.ID, RuleSignature: next.Signature, AssetFingerprint: "f1",
		Status: protocol.StatusKept, MatchScore: &protectedScore, ReasonTag: "manual_protected", ManualOverride: true,
		Scores: map[string]float64{"matches_brief": 20},
	}); err != nil {
		t.Fatal(err)
	}
	protectedBefore, err := s.GetDecision(ctx, a1, next.Signature)
	if err != nil {
		t.Fatal(err)
	}
	oldScore := 10
	if err := s.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a1, SourceID: "rr2", RuleSetID: next.ID, RuleSignature: "old-sig", AssetFingerprint: "f1",
		Status: protocol.StatusFiltered, MatchScore: &oldScore, ReasonTag: "OFF-BRIEF",
		Scores: map[string]float64{"matches_brief": 20, "has_people": 10},
	}); err != nil {
		t.Fatal(err)
	}
	// Error / empty-score row must remain an error decision after reroute.
	if err := s.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a2, SourceID: "rr2", RuleSetID: next.ID, RuleSignature: "old-sig", AssetFingerprint: "f2",
		Status: protocol.StatusError, ErrorMsg: "preview failed", Scores: map[string]float64{},
	}); err != nil {
		t.Fatal(err)
	}
	// Ordinary non-manual row migrates and routes using the new weighted rule.
	if err := s.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a3, SourceID: "rr2", RuleSetID: next.ID, RuleSignature: "old-sig", AssetFingerprint: "f3",
		Status: protocol.StatusFiltered, MatchScore: &oldScore,
		Scores: map[string]float64{"matches_brief": 60, "has_people": 90, "blurry_or_dark": 10},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RerouteByRuleSet(ctx, "old-sig", next); err != nil {
		t.Fatalf("RerouteByRuleSet: %v", err)
	}
	if _, err := s.GetDecision(ctx, a1, "old-sig"); err != ErrNotFound {
		t.Fatalf("redundant oldSig row should be removed: %v", err)
	}
	protectedAfter, err := s.GetDecision(ctx, a1, next.Signature)
	if err != nil || protectedAfter.ID != protectedBefore.ID || !protectedAfter.ManualOverride ||
		protectedAfter.Status != protocol.StatusKept || protectedAfter.ReasonTag != "manual_protected" ||
		protectedAfter.MatchScore == nil || *protectedAfter.MatchScore != 99 {
		t.Fatalf("target manual override row was modified: before=%+v after=%+v err=%v", protectedBefore, protectedAfter, err)
	}
	var targetCount int
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions WHERE asset_id=? AND rule_signature=?`, a1, next.Signature).Scan(&targetCount); err != nil || targetCount != 1 {
		t.Fatalf("expected single target row for a1, count=%d err=%v", targetCount, err)
	}
	errDec, err := s.GetDecision(ctx, a2, next.Signature)
	if err != nil || errDec.Status != protocol.StatusError || errDec.ErrorMsg != "preview failed" ||
		errDec.RuleSignature != next.Signature || errDec.RuleSetID != next.ID {
		t.Fatalf("error row not preserved cleanly: %+v err=%v", errDec, err)
	}
	if errDec.MatchScore != nil {
		t.Fatalf("error row match_score should stay nil: %+v", errDec)
	}
	d3, err := s.GetDecision(ctx, a3, next.Signature)
	if err != nil || d3.Status != protocol.StatusKept || d3.MatchScore == nil || *d3.MatchScore != 81 {
		t.Fatalf("ordinary reroute mismatch: %+v err=%v", d3, err)
	}
}

func TestUpsertAssetsBatchNewConflictPreservePreviewAndRollback(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateSource(ctx, &protocol.Source{ID: "batch-src", Name: "batch", Kind: protocol.SourceKindLocal}); err != nil {
		t.Fatal(err)
	}

	// Empty input is a no-op.
	if out, err := s.UpsertAssetsBatch(ctx, "batch-src", nil); err != nil || len(out) != 0 {
		t.Fatalf("empty batch out=%v err=%v", out, err)
	}
	// Invalid arguments roll back the whole batch without inserting earlier rows.
	badBatch := []protocol.AssetInput{
		{AssetKey: "rollback.jpg", RelPath: "DCIM/rollback.jpg", Filename: "rollback.jpg", MediaType: protocol.MediaTypeImage, Size: 10, Mtime: 1700000000, Fingerprint: "rb", PreviewKey: "rb-pk", PreviewFrameCount: 1},
		{AssetKey: "missing-rel.jpg", RelPath: "", Filename: "missing-rel.jpg", MediaType: protocol.MediaTypeImage, Size: 11, Mtime: 1700000001},
	}
	if _, err := s.UpsertAssetsBatch(ctx, "batch-src", badBatch); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("invalid batch err=%v want ErrInvalidArgument", err)
	}
	var rollbackCount int
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM assets WHERE source_id=? AND asset_key='rollback.jpg'`, "batch-src").Scan(&rollbackCount); err != nil {
		t.Fatal(err)
	}
	if rollbackCount != 0 {
		t.Fatalf("invalid batch should not insert rollback.jpg, count=%d", rollbackCount)
	}
	emptyKeyBatch := []protocol.AssetInput{
		{AssetKey: "rollback2.jpg", RelPath: "DCIM/rollback2.jpg", Filename: "rollback2.jpg", MediaType: protocol.MediaTypeImage, Size: 10, Fingerprint: "rb2"},
		{AssetKey: "", RelPath: "DCIM/bad.jpg", Filename: "bad.jpg", MediaType: protocol.MediaTypeImage, Size: 11},
	}
	if _, err := s.UpsertAssetsBatch(ctx, "batch-src", emptyKeyBatch); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("empty asset key batch err=%v want ErrInvalidArgument", err)
	}
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM assets WHERE source_id=? AND asset_key='rollback2.jpg'`, "batch-src").Scan(&rollbackCount); err != nil {
		t.Fatal(err)
	}
	if rollbackCount != 0 {
		t.Fatalf("invalid empty-key batch should not insert rollback2.jpg, count=%d", rollbackCount)
	}
	if _, err := s.UpsertAssetsBatch(ctx, "", []protocol.AssetInput{{AssetKey: "x.jpg", RelPath: "x.jpg"}}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("empty source err=%v want ErrInvalidArgument", err)
	}

	// New rows: defaults for fingerprint/folder match UpsertAsset; preview
	// fields are stored and returned.
	inputs := []protocol.AssetInput{
		{
			AssetKey: "b1.jpg", RelPath: "DCIM/b1.jpg", Filename: "b1.jpg", MediaType: protocol.MediaTypeImage,
			Size: 100, Mtime: 1700000000, TakenAt: 1700000001,
			PreviewKey: "pk-b1", PreviewFrameCount: 2,
		},
		{
			AssetKey: "b2.jpg", RelPath: "FOLDER/b2.jpg", Filename: "b2.jpg", Folder: "CustomFolder",
			MediaType: protocol.MediaTypeImage, Size: 200, Mtime: 1700000010,
			Fingerprint: "explicit-fp", TakenAt: 1700000011,
			PreviewKey: "pk-b2", PreviewFrameCount: 1,
		},
	}
	metas, err := s.UpsertAssetsBatch(ctx, "batch-src", inputs)
	if err != nil {
		t.Fatalf("UpsertAssetsBatch new: %v", err)
	}
	if len(metas) != 2 {
		t.Fatalf("metas=%d want 2", len(metas))
	}
	if metas[0].ID == 0 || metas[1].ID == 0 || metas[0].ID == metas[1].ID {
		t.Fatalf("bad batch IDs: %+v", metas)
	}
	if metas[0].PreviewKey != "pk-b1" || metas[0].PreviewFrameCount != 2 ||
		metas[1].PreviewKey != "pk-b2" || metas[1].PreviewFrameCount != 1 {
		t.Fatalf("batch metas preview wrong: %+v", metas)
	}
	a1, err := s.GetAsset(ctx, metas[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if a1.Folder != "DCIM" || a1.Fingerprint != protocol.Fingerprint(100, 1700000000) ||
		a1.PreviewKey != "pk-b1" || a1.PreviewFrameCount != 2 || a1.TakenAt != 1700000001 {
		t.Fatalf("batch asset defaults wrong: %+v", a1)
	}
	a2, err := s.GetAsset(ctx, metas[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if a2.Folder != "CustomFolder" || a2.Fingerprint != "explicit-fp" {
		t.Fatalf("batch explicit fields wrong: %+v", a2)
	}

	// Conflict update: scalar fields update, while stored preview_key/frame
	// count are preserved and returned (even if the client echoes stale/empty
	// preview values or a different key).
	updates := []protocol.AssetInput{
		{
			AssetKey: "b1.jpg", RelPath: "DCIM/b1-renamed.jpg", Filename: "b1-renamed.jpg",
			MediaType: protocol.MediaTypeImage, Size: 150, Mtime: 1700000020,
			Fingerprint: "updated-fp", SeenGeneration: 99,
			PreviewKey: "", PreviewFrameCount: 0,
		},
		{
			AssetKey: "b2.jpg", RelPath: "FOLDER/b2.jpg", Filename: "b2.jpg",
			MediaType: protocol.MediaTypeImage, Size: 250, Mtime: 1700000021,
			PreviewKey: "ignored-new-key", PreviewFrameCount: 9, SeenGeneration: 99,
		},
		{
			AssetKey: "b3.jpg", RelPath: "DCIM/b3.jpg", Filename: "b3.jpg",
			MediaType: protocol.MediaTypeImage, Size: 300, Mtime: 1700000022,
			PreviewKey: "pk-b3", PreviewFrameCount: 3, SeenGeneration: 99,
		},
	}
	metas2, err := s.UpsertAssetsBatch(ctx, "batch-src", updates)
	if err != nil {
		t.Fatalf("UpsertAssetsBatch update: %v", err)
	}
	if len(metas2) != 3 || metas2[0].ID != metas[0].ID || metas2[1].ID != metas[1].ID || metas2[2].ID == 0 {
		t.Fatalf("conflict IDs/order wrong: %+v vs %+v", metas2, metas)
	}
	if metas2[0].PreviewKey != "pk-b1" || metas2[0].PreviewFrameCount != 2 {
		t.Fatalf("conflict should preserve b1 preview metadata: %+v", metas2[0])
	}
	if metas2[1].PreviewKey != "pk-b2" || metas2[1].PreviewFrameCount != 1 {
		t.Fatalf("conflict should preserve b2 preview metadata: %+v", metas2[1])
	}
	if metas2[2].PreviewKey != "pk-b3" || metas2[2].PreviewFrameCount != 3 {
		t.Fatalf("new b3 preview metadata wrong: %+v", metas2[2])
	}
	a1, err = s.GetAsset(ctx, metas2[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if a1.RelPath != "DCIM/b1-renamed.jpg" || a1.Filename != "b1-renamed.jpg" || a1.Size != 150 ||
		a1.Fingerprint != "updated-fp" || a1.SeenGeneration != 99 ||
		a1.PreviewKey != "pk-b1" || a1.PreviewFrameCount != 2 {
		t.Fatalf("conflict update result wrong: %+v", a1)
	}
	a2, err = s.GetAsset(ctx, metas2[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if a2.Size != 250 || a2.PreviewKey != "pk-b2" || a2.PreviewFrameCount != 1 {
		t.Fatalf("conflict b2 result wrong: %+v", a2)
	}
	var total int
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM assets WHERE source_id=?`, "batch-src").Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 3 {
		t.Fatalf("asset total=%d want 3", total)
	}
}

func TestDeleteSourceReturningPreviewKeysCleansAllTablesAndPreservesShared(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	rs := &protocol.RuleSet{ID: "rules-del", Name: "del", Checks: []protocol.Check{{Name: "matches_brief", Type: "yesno", Enabled: true}}}
	if err := s.CreateRuleSet(ctx, rs); err != nil {
		t.Fatal(err)
	}
	src1 := &protocol.Source{ID: "src-del-1", Name: "one", Kind: protocol.SourceKindMobile}
	src2 := &protocol.Source{ID: "src-del-2", Name: "two", Kind: protocol.SourceKindMobile}
	if err := s.CreateSource(ctx, src1); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSource(ctx, src2); err != nil {
		t.Fatal(err)
	}

	a1, err := s.UpsertAsset(ctx, src1.ID, protocol.AssetInput{
		AssetKey: "a1.jpg", RelPath: "a1.jpg", Filename: "a1.jpg", MediaType: "image",
		Size: 10, Fingerprint: "fp-a1", PreviewKey: "exclusive-key-1", PreviewFrameCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	a2, err := s.UpsertAsset(ctx, src1.ID, protocol.AssetInput{
		AssetKey: "a2.jpg", RelPath: "a2.jpg", Filename: "a2.jpg", MediaType: "image",
		Size: 10, Fingerprint: "fp-a2", PreviewKey: "shared-key", PreviewFrameCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.UpsertAsset(ctx, src1.ID, protocol.AssetInput{
		AssetKey: "a3.jpg", RelPath: "a3.jpg", Filename: "a3.jpg", MediaType: "image",
		Size: 10, Fingerprint: "fp-a3", PreviewKey: "exclusive-key-2", PreviewFrameCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	b1, err := s.UpsertAsset(ctx, src2.ID, protocol.AssetInput{
		AssetKey: "b1.jpg", RelPath: "b1.jpg", Filename: "b1.jpg", MediaType: "image",
		Size: 10, Fingerprint: "fp-b1", PreviewKey: "shared-key", PreviewFrameCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	b2, err := s.UpsertAsset(ctx, src2.ID, protocol.AssetInput{
		AssetKey: "b2.jpg", RelPath: "b2.jpg", Filename: "b2.jpg", MediaType: "image",
		Size: 10, Fingerprint: "fp-b2", PreviewKey: "other-source-key", PreviewFrameCount: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := s.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a1, SourceID: src1.ID, RuleSetID: rs.ID, RuleSignature: rs.Signature,
		AssetFingerprint: "fp-a1", Status: protocol.StatusKept, Scores: map[string]float64{"matches_brief": 80},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDecision(ctx, &protocol.Decision{
		AssetID: b1, SourceID: src2.ID, RuleSetID: rs.ID, RuleSignature: rs.Signature,
		AssetFingerprint: "fp-b1", Status: protocol.StatusReview, Scores: map[string]float64{"matches_brief": 50},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateDeleteIntent(ctx, &protocol.DeleteIntent{
		SourceID: src1.ID, AssetID: a1, AssetKey: "a1.jpg", Reason: "test",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertAssetVision(ctx, protocol.AssetVision{
		AssetID: a1, SourceID: src1.ID, AssetFingerprint: "fp-a1", PersonCount: 1,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertAssetVision(ctx, protocol.AssetVision{
		AssetID: b1, SourceID: src2.ID, AssetFingerprint: "fp-b1", PersonCount: 2,
	}, nil); err != nil {
		t.Fatal(err)
	}
	vec := []byte{0, 0, 128, 63, 0, 0, 0, 64}
	if err := s.UpsertAssetEmbeddings(ctx, []AssetEmbedding{
		{AssetID: a2, SourceID: src1.ID, ModelID: "test-model", AssetFingerprint: "fp-a2", Dim: 2, Vector: vec},
		{AssetID: b1, SourceID: src2.ID, ModelID: "test-model", AssetFingerprint: "fp-b1", Dim: 2, Vector: vec},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTask(ctx, &protocol.ScreeningTask{
		ID: "task-del", SourceID: src1.ID, RuleSetID: rs.ID, RuleSignature: rs.Signature,
		Status: protocol.TaskStatusPaused, Scope: protocol.TaskScope{},
	}); err != nil {
		t.Fatal(err)
	}

	keys, err := s.DeleteSourceReturningPreviewKeys(ctx, src1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys[0] != "exclusive-key-1" || keys[1] != "exclusive-key-2" {
		t.Fatalf("exclusive preview keys mismatch: %+v", keys)
	}

	count := func(table, where string, args ...any) int {
		t.Helper()
		var n int
		if err := s.ReadDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE "+where, args...).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}
	for _, tc := range []struct {
		table string
		where string
	}{
		{"assets", "source_id=?"},
		{"decisions", "source_id=?"},
		{"screening_tasks", "source_id=?"},
		{"delete_intents", "source_id=?"},
		{"asset_vision_features", "source_id=?"},
		{"asset_embeddings", "source_id=?"},
	} {
		if n := count(tc.table, tc.where, src1.ID); n != 0 {
			t.Fatalf("%s still has %d rows for deleted source", tc.table, n)
		}
	}
	if _, err := s.GetSource(ctx, src1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted source lookup err=%v want ErrNotFound", err)
	}

	// Other source rows and its shared preview key remain intact.
	if got, err := s.GetSource(ctx, src2.ID); err != nil || got.ID != src2.ID {
		t.Fatalf("other source lost: %+v err=%v", got, err)
	}
	if n := count("assets", "source_id=?", src2.ID); n != 2 {
		t.Fatalf("other source assets=%d want 2", n)
	}
	if n := count("decisions", "source_id=?", src2.ID); n != 1 {
		t.Fatalf("other source decisions=%d want 1", n)
	}
	if n := count("asset_vision_features", "source_id=?", src2.ID); n != 1 {
		t.Fatalf("other source vision=%d want 1", n)
	}
	if n := count("asset_embeddings", "source_id=?", src2.ID); n != 1 {
		t.Fatalf("other source embeddings=%d want 1", n)
	}
	if n := count("assets", "id=? AND preview_key=?", b1, "shared-key"); n != 1 {
		t.Fatalf("other source shared preview asset lost")
	}
	if n := count("assets", "id=? AND preview_key=?", b2, "other-source-key"); n != 1 {
		t.Fatalf("other source preview asset lost")
	}
	if _, err := s.DeleteSourceReturningPreviewKeys(ctx, src1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete err=%v want ErrNotFound", err)
	}
}

func TestNormalizeLocalRootMissingDir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := NormalizeLocalRoot(missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("NormalizeLocalRoot(%q) err=%v want ErrNotFound", missing, err)
	}
}
