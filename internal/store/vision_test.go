package store

import (
	"context"
	"database/sql"
	"errors"
	"media-decision/internal/protocol"
	"path/filepath"
	"testing"
)

func TestAssetVisionStorageQueriesAndPrefilter(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateSource(ctx, &protocol.Source{ID: "s1", Name: "src", Kind: protocol.SourceKindLocal}); err != nil {
		t.Fatal(err)
	}
	rs := &protocol.RuleSet{
		ID: "r", Name: "vision-rule", Brief: "vision",
		Checks: []protocol.Check{{Name: "matches_brief", Label: "匹配", Type: protocol.CheckTypeYesNo, Enabled: true}},
		KeepThreshold: 75, RejectThreshold: 35, ExcludeThreshold: 65,
	}
	if err := s.CreateRuleSet(ctx, rs); err != nil {
		t.Fatal(err)
	}
	seed := func(key, fp, preview string, taken int64) int64 {
		t.Helper()
		id, err := s.UpsertAsset(ctx, "s1", protocol.AssetInput{
			AssetKey: key, RelPath: key, Filename: key, MediaType: protocol.MediaTypeImage,
			Size: 10, Fingerprint: fp, PreviewKey: preview, TakenAt: taken,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a1 := seed("meeting.jpg", "fp1", "pk1", 100)
	a2 := seed("portrait.jpg", "fp2", "pk2", 101)
	a3 := seed("raw.jpg", "fp3", "pk3", 102)
	a4 := seed("nopreview.jpg", "fp4", "", 103)

	v1 := protocol.AssetVision{
		AssetID: a1, SourceID: "s1", AssetFingerprint: "fp1",
		PersonCount: 2, FaceCount: 2, MaxFaceArea: 0.18, Sharpness: 0.81, Brightness: 0.72,
		OCRText: "会议纪要 Project Alpha", FeatureDim: 3, HasEmbedding: true,
	}
	if err := s.UpsertAssetVision(ctx, v1, []byte{0, 0, 128, 63}); err != nil {
		t.Fatal(err)
	}
	v2 := protocol.AssetVision{
		AssetID: a2, SourceID: "s1", AssetFingerprint: "fp2",
		PersonCount: 1, FaceCount: 0, Sharpness: 0.55, Brightness: 0.5,
		OCRText: "", FeatureDim: 3, HasEmbedding: true,
	}
	if err := s.UpsertAssetVision(ctx, v2, []byte{0, 0, 0, 64}); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetAssetVision(ctx, a1)
	if err != nil {
		t.Fatal(err)
	}
	if got.PersonCount != 2 || got.FaceCount != 2 || got.OCRText != v1.OCRText ||
		!got.HasEmbedding || got.FeatureDim != 3 || got.UpdatedAt == "" {
		t.Fatalf("GetAssetVision mismatch: %+v", got)
	}
	if _, err := s.GetAssetVision(ctx, a3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unindexed asset err=%v want ErrNotFound", err)
	}

	st, err := s.GetVisionStats(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if st.Total != 4 || st.Indexed != 2 || st.WithPeople != 2 || st.WithText != 1 {
		t.Fatalf("vision stats wrong: %+v", st)
	}

	unindexed, err := s.ListUnindexedVisionAssets(ctx, "s1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(unindexed) != 1 || unindexed[0].ID != a3 {
		t.Fatalf("unindexed should only contain asset with preview and no feature row: %+v", unindexed)
	}

	embs, err := s.ListVisionEmbeddings(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(embs) != 2 || embs[0].AssetID != a1 || embs[1].AssetID != a2 {
		t.Fatalf("embeddings mismatch: %+v", embs)
	}
	if embs[0].PersonCount != 2 || embs[0].OCRText == "" || embs[0].FeatureDim != 3 || len(embs[0].FeatureVec) != 4 || embs[0].Sharpness == 0 {
		t.Fatalf("embedding metadata missing: %+v", embs[0])
	}

	// OCR search + Vision pre-filters in ListAssets.
	checkIDs := func(q protocol.AssetQuery, want ...int64) {
		t.Helper()
		q.SourceID = "s1"
		q.RuleSignature = rs.Signature
		q.PageSize = 50
		page, err := s.ListAssets(ctx, q)
		if err != nil {
			t.Fatalf("ListAssets(%+v): %v", q, err)
		}
		if len(page.Items) != len(want) {
			t.Fatalf("ListAssets(%+v) got %d items want %d: %+v", q, len(page.Items), len(want), page.Items)
		}
		for i, id := range want {
			if page.Items[i].ID != id {
				t.Fatalf("ListAssets(%+v) item %d=%d want %d", q, i, page.Items[i].ID, id)
			}
		}
	}
	// Results default sort is match_score DESC; use name_asc for deterministic IDs.
	checkIDs(protocol.AssetQuery{Query: "会议", Sort: "name_asc"}, a1)
	checkIDs(protocol.AssetQuery{Query: "project alpha", Sort: "name_asc"}, a1)
	checkIDs(protocol.AssetQuery{VisionFilter: "has_people", Sort: "name_asc"}, a1, a2)
	checkIDs(protocol.AssetQuery{VisionFilter: "multi_people", Sort: "name_asc"}, a1)
	checkIDs(protocol.AssetQuery{VisionFilter: "has_text", Sort: "name_asc"}, a1)

	// Task-scope Vision/query prefiltering.
	pending, err := s.ListPendingAssetsForTask(ctx, "s1", rs.Signature, protocol.TaskScope{VisionFilter: "has_text", Force: true}, 10, 0)
	if err != nil || len(pending) != 1 || pending[0].ID != a1 {
		t.Fatalf("TaskScope vision_filter has_text: %+v err=%v", pending, err)
	}
	pending, err = s.ListPendingAssetsForTask(ctx, "s1", rs.Signature, protocol.TaskScope{Query: "会议", Force: true}, 10, 0)
	if err != nil || len(pending) != 1 || pending[0].ID != a1 {
		t.Fatalf("TaskScope OCR query: %+v err=%v", pending, err)
	}
	pending, err = s.ListPendingAssetsForTask(ctx, "s1", rs.Signature, protocol.TaskScope{VisionFilter: "multi_people", Force: true}, 10, 0)
	if err != nil || len(pending) != 1 || pending[0].ID != a1 {
		t.Fatalf("TaskScope vision_filter multi_people: %+v err=%v", pending, err)
	}

	// Manual kept seeds for similarity rescue (non-manual filtered must not match).
	score := 90
	if err := s.OverrideDecision(ctx, a1, "s1", rs.ID, rs.Signature, "fp1", protocol.StatusKept, "manual"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDecision(ctx, &protocol.Decision{
		AssetID: a2, SourceID: "s1", RuleSetID: rs.ID, RuleSignature: rs.Signature,
		AssetFingerprint: "fp2", Status: protocol.StatusKept, MatchScore: &score,
		Scores: map[string]float64{"matches_brief": 90},
	}); err != nil {
		t.Fatal(err)
	}
	seeds, err := s.ListManualKeptAssetIDs(ctx, "s1", rs.Signature)
	if err != nil || len(seeds) != 1 || seeds[0] != a1 {
		t.Fatalf("manual kept seeds wrong: %+v err=%v", seeds, err)
	}

	// Fingerprint change makes an existing Vision row stale until re-indexed.
	if _, err := s.UpsertAsset(ctx, "s1", protocol.AssetInput{
		AssetKey: "meeting.jpg", RelPath: "meeting.jpg", Filename: "meeting.jpg",
		MediaType: protocol.MediaTypeImage, Size: 11, Fingerprint: "fp1-new", PreviewKey: "pk1", TakenAt: 100,
	}); err != nil {
		t.Fatal(err)
	}
	unindexed, err = s.ListUnindexedVisionAssets(ctx, "s1", 10)
	if err != nil || len(unindexed) != 2 || unindexed[0].ID != a1 || unindexed[1].ID != a3 {
		t.Fatalf("stale vision not re-queued: %+v err=%v", unindexed, err)
	}
	st, err = s.GetVisionStats(ctx, "s1")
	if err != nil || st.Indexed != 1 || st.WithPeople != 1 || st.WithText != 0 {
		t.Fatalf("stats should ignore stale fingerprint rows: %+v err=%v", st, err)
	}
	checkIDs(protocol.AssetQuery{Query: "会议", Sort: "name_asc"})
	// Reindexing the changed asset restores search and stats.
	if err := s.UpsertAssetVision(ctx, protocol.AssetVision{
		AssetID: a1, SourceID: "s1", AssetFingerprint: "fp1-new",
		PersonCount: 2, FaceCount: 1, OCRText: "会议纪要 v2", FeatureDim: 3, HasEmbedding: true,
	}, []byte{0, 0, 128, 63}); err != nil {
		t.Fatal(err)
	}
	checkIDs(protocol.AssetQuery{Query: "会议纪要 v2", Sort: "name_asc"}, a1)
	st, err = s.GetVisionStats(ctx, "s1")
	if err != nil || st.Indexed != 2 || st.WithText != 1 {
		t.Fatalf("stats after reindex wrong: %+v err=%v", st, err)
	}
	// Unused asset variable guard (all synthetic assets are intentionally exercised).
	if a4 <= 0 {
		t.Fatal("invalid synthetic asset")
	}
}

func TestMigrationV2ToV3CreatesVisionSchemaAndPreservesData(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSource(ctx, &protocol.Source{ID: "legacy-src", Name: "旧源", Kind: protocol.SourceKindLocal}); err != nil {
		t.Fatal(err)
	}
	rs := &protocol.RuleSet{
		ID: "legacy-rule", Name: "旧规则", Brief: "旧版规则",
		Checks:        []protocol.Check{{Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true}},
		KeepThreshold: 80, RejectThreshold: 30, ExcludeThreshold: 60,
	}
	if err := s.CreateRuleSet(ctx, rs); err != nil {
		t.Fatal(err)
	}
	assetID, err := s.UpsertAsset(ctx, "legacy-src", protocol.AssetInput{
		AssetKey: "legacy.jpg", RelPath: "legacy.jpg", Filename: "legacy.jpg",
		MediaType: protocol.MediaTypeImage, Size: 10, Fingerprint: "fp-legacy",
	})
	if err != nil {
		t.Fatal(err)
	}
	score := 88
	if err := s.UpsertDecision(ctx, &protocol.Decision{
		AssetID: assetID, SourceID: "legacy-src", RuleSetID: rs.ID, RuleSignature: rs.Signature,
		AssetFingerprint: "fp-legacy", Status: protocol.StatusKept, MatchScore: &score,
		Scores: map[string]float64{"matches_brief": 88},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate a v2 database that has no Vision table/indexes.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP INDEX IF EXISTS idx_vision_source_fp`,
		`DROP INDEX IF EXISTS idx_vision_source_person`,
		`DROP TABLE IF EXISTS asset_vision_features`,
		`PRAGMA user_version = 2`,
	} {
		if _, err := raw.ExecContext(ctx, stmt); err != nil {
			raw.Close()
			t.Fatalf("simulate v2 schema (%s): %v", stmt, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	migrated, err := Open(path)
	if err != nil {
		t.Fatalf("reopen v2 database: %v", err)
	}
	defer migrated.Close()
	var version int
	if err := migrated.ReadDB().QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("user_version=%d want %d", version, schemaVersion)
	}
	for _, idx := range []string{"idx_vision_source_fp", "idx_vision_source_person"} {
		var name string
		if err := migrated.ReadDB().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&name); err != nil {
			t.Fatalf("vision index %s missing after migration: %v", idx, err)
		}
	}
	if err := migrated.UpsertAssetVision(ctx, protocol.AssetVision{
		AssetID: assetID, SourceID: "legacy-src", AssetFingerprint: "fp-legacy",
		PersonCount: 1, OCRText: "legacy text", FeatureDim: 2, HasEmbedding: true,
	}, []byte{0, 0, 128, 63, 0, 0, 0, 64}); err != nil {
		t.Fatalf("insert vision after migration: %v", err)
	}
	got, err := migrated.GetAssetVision(ctx, assetID)
	if err != nil || got.OCRText != "legacy text" || got.PersonCount != 1 {
		t.Fatalf("vision row missing after migration: %+v err=%v", got, err)
	}
	gotRule, err := migrated.GetRuleSet(ctx, rs.ID)
	if err != nil || gotRule.Brief != rs.Brief || gotRule.Signature != rs.Signature {
		t.Fatalf("rule not preserved across v2->v3: %+v err=%v", gotRule, err)
	}
	gotDecision, err := migrated.GetDecision(ctx, assetID, rs.Signature)
	if err != nil || gotDecision.Status != protocol.StatusKept || gotDecision.MatchScore == nil || *gotDecision.MatchScore != 88 {
		t.Fatalf("decision not preserved across v2->v3: %+v err=%v", gotDecision, err)
	}
}
