package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"math"
	"media-decision/internal/protocol"
	"path/filepath"
	"testing"
)

func TestMigrationV3ToV4CreatesEmbeddingSchemaAndPreservesData(t *testing.T) {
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
		MediaType: protocol.MediaTypeImage, Size: 10, Fingerprint: "fp-legacy", PreviewKey: "pk-legacy",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertAssetVision(ctx, protocol.AssetVision{
		AssetID: assetID, SourceID: "legacy-src", AssetFingerprint: "fp-legacy",
		PersonCount: 1, OCRText: "legacy vision text", FeatureDim: 2, HasEmbedding: true,
	}, []byte{0, 0, 128, 63, 0, 0, 0, 64}); err != nil {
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

	// Simulate a v3 database without the embedding table/index.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP INDEX IF EXISTS idx_embed_source_model_fp`,
		`DROP TABLE IF EXISTS asset_embeddings`,
		`PRAGMA user_version = 3`,
	} {
		if _, err := raw.ExecContext(ctx, stmt); err != nil {
			raw.Close()
			t.Fatalf("simulate v3 schema (%s): %v", stmt, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	migrated, err := Open(path)
	if err != nil {
		t.Fatalf("reopen v3 database: %v", err)
	}
	defer migrated.Close()
	var version int
	if err := migrated.ReadDB().QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("user_version=%d want %d", version, schemaVersion)
	}
	var idxName string
	if err := migrated.ReadDB().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name='idx_embed_source_model_fp'`).Scan(&idxName); err != nil {
		t.Fatalf("embedding index missing after migration: %v", err)
	}
	// Existing rows remain intact.
	gotVision, err := migrated.GetAssetVision(ctx, assetID)
	if err != nil || gotVision.OCRText != "legacy vision text" || gotVision.PersonCount != 1 {
		t.Fatalf("vision row lost across v3->v4: %+v err=%v", gotVision, err)
	}
	gotRule, err := migrated.GetRuleSet(ctx, rs.ID)
	if err != nil || gotRule.Brief != rs.Brief || gotRule.Signature != rs.Signature {
		t.Fatalf("rule lost across v3->v4: %+v err=%v", gotRule, err)
	}
	gotDecision, err := migrated.GetDecision(ctx, assetID, rs.Signature)
	if err != nil || gotDecision.Status != protocol.StatusKept || gotDecision.MatchScore == nil || *gotDecision.MatchScore != 88 {
		t.Fatalf("decision lost across v3->v4: %+v err=%v", gotDecision, err)
	}
	// Embedding table is now usable.
	if err := migrated.UpsertAssetEmbeddings(ctx, []AssetEmbedding{{
		AssetID: assetID, SourceID: "legacy-src", ModelID: "siglip2-base-patch16-256",
		AssetFingerprint: "fp-legacy", Dim: 2, Vector: testEncFloat32s([]float32{1, 0}),
	}}); err != nil {
		t.Fatalf("insert embedding after migration: %v", err)
	}
	embs, err := migrated.ListSourceEmbeddings(ctx, "legacy-src", "siglip2-base-patch16-256")
	if err != nil || len(embs) != 1 || embs[0].AssetID != assetID {
		t.Fatalf("embedding not readable after migration: %+v err=%v", embs, err)
	}
}

func TestEmbeddingCRUDBatchStatsStaleAndSettings(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateSource(ctx, &protocol.Source{ID: "s1", Name: "src", Kind: protocol.SourceKindLocal}); err != nil {
		t.Fatal(err)
	}
	seed := func(name, fp, pk string, taken int64) int64 {
		t.Helper()
		id, err := s.UpsertAsset(ctx, "s1", protocol.AssetInput{
			AssetKey: name, RelPath: name, Filename: name, MediaType: protocol.MediaTypeImage,
			Size: 10, Fingerprint: fp, PreviewKey: pk, TakenAt: taken,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a1 := seed("a1.jpg", "fp1", "pk1", 100)
	a2 := seed("a2.jpg", "fp2", "pk2", 101)
	a3 := seed("a3.jpg", "fp3", "pk3", 102)
	a4 := seed("a4.jpg", "fp4", "", 103)
	modelA := "siglip2-base-patch16-256"
	modelB := "other-model"

	v1 := testEncFloat32s([]float32{1, 0, 0})
	v2 := testEncFloat32s([]float32{0.8, 0.6, 0})
	// Batch upsert: a1 omits source/fingerprint/dim to verify auto-fill; a2 full.
	if err := s.UpsertAssetEmbeddings(ctx, []AssetEmbedding{
		{AssetID: a1, ModelID: modelA, Vector: v1},
		{AssetID: a2, SourceID: "s1", ModelID: modelA, AssetFingerprint: "fp2", Dim: 3, Vector: v2},
	}); err != nil {
		t.Fatalf("batch upsert: %v", err)
	}
	// Separate model for a1.
	if err := s.UpsertAssetEmbeddings(ctx, []AssetEmbedding{
		{AssetID: a1, ModelID: modelB, Dim: 3, Vector: v2},
	}); err != nil {
		t.Fatal(err)
	}
	// Empty batch is a no-op; invalid args / missing asset error.
	if err := s.UpsertAssetEmbeddings(ctx, nil); err != nil {
		t.Fatalf("empty batch: %v", err)
	}
	if err := s.UpsertAssetEmbeddings(ctx, []AssetEmbedding{{AssetID: 0, ModelID: modelA}}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("invalid asset id err=%v want ErrInvalidArgument", err)
	}
	if err := s.UpsertAssetEmbeddings(ctx, []AssetEmbedding{{AssetID: a1, ModelID: ""}}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("missing model err=%v want ErrInvalidArgument", err)
	}
	if err := s.UpsertAssetEmbeddings(ctx, []AssetEmbedding{{AssetID: 999999, ModelID: modelA, Vector: v1}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing asset err=%v want ErrNotFound", err)
	}

	stA, err := s.GetEmbeddingStats(ctx, "s1", modelA)
	if err != nil || stA.Indexed != 2 || stA.Total != 3 {
		t.Fatalf("stats modelA=%+v err=%v want indexed2 total3", stA, err)
	}
	stB, err := s.GetEmbeddingStats(ctx, "s1", modelB)
	if err != nil || stB.Indexed != 1 || stB.Total != 3 {
		t.Fatalf("stats modelB=%+v err=%v want indexed1 total3", stB, err)
	}
	unA, err := s.ListUnindexedEmbeddingAssets(ctx, "s1", modelA, 10)
	if err != nil || len(unA) != 1 || unA[0].ID != a3 {
		t.Fatalf("unindexed modelA=%+v err=%v want [a3]", unA, err)
	}
	unB, err := s.ListUnindexedEmbeddingAssets(ctx, "s1", modelB, 10)
	if err != nil || len(unB) != 2 || unB[0].ID != a2 || unB[1].ID != a3 {
		t.Fatalf("unindexed modelB=%+v err=%v want [a2 a3]", unB, err)
	}
	listA, err := s.ListSourceEmbeddings(ctx, "s1", modelA)
	if err != nil || len(listA) != 2 || listA[0].AssetID != a1 || listA[1].AssetID != a2 {
		t.Fatalf("list modelA=%+v err=%v", listA, err)
	}
	if listA[0].Dim != 3 || len(listA[0].Vector) != 12 || listA[0].TakenAt != 100 {
		t.Fatalf("embedding metadata not auto-filled: %+v", listA[0])
	}
	if testCosine(testDecFloat32s(listA[0].Vector), []float32{1, 0, 0}) < 0.999 {
		t.Fatalf("stored vector corrupted")
	}
	listB, err := s.ListSourceEmbeddings(ctx, "s1", modelB)
	if err != nil || len(listB) != 1 || listB[0].AssetID != a1 {
		t.Fatalf("list modelB=%+v err=%v", listB, err)
	}

	// Batch update existing modelA/a1 vector + fill modelA/a3 in one tx.
	v3 := testEncFloat32s([]float32{0, 1, 0})
	if err := s.UpsertAssetEmbeddings(ctx, []AssetEmbedding{
		{AssetID: a1, ModelID: modelA, Dim: 3, Vector: v3},
		{AssetID: a3, ModelID: modelA, Dim: 3, Vector: testEncFloat32s([]float32{0, 0, 1})},
	}); err != nil {
		t.Fatal(err)
	}
	stA, _ = s.GetEmbeddingStats(ctx, "s1", modelA)
	if stA.Indexed != 3 {
		t.Fatalf("after upsert stats indexed=%d want 3", stA.Indexed)
	}
	listA, _ = s.ListSourceEmbeddings(ctx, "s1", modelA)
	gotVec := testDecFloat32s(listA[0].Vector)
	if len(gotVec) != 3 || gotVec[1] < 0.99 {
		t.Fatalf("batch update did not replace vector: %v", gotVec)
	}

	// Fingerprint change makes embedding stale: excluded from list/stats, re-indexable.
	if _, err := s.UpsertAsset(ctx, "s1", protocol.AssetInput{
		AssetKey: "a2.jpg", RelPath: "a2.jpg", Filename: "a2.jpg", MediaType: protocol.MediaTypeImage,
		Size: 11, Fingerprint: "fp2-new", PreviewKey: "pk2", TakenAt: 101,
	}); err != nil {
		t.Fatal(err)
	}
	stA, _ = s.GetEmbeddingStats(ctx, "s1", modelA)
	if stA.Indexed != 2 || stA.Total != 3 {
		t.Fatalf("stale embedding counted: %+v", stA)
	}
	listA, _ = s.ListSourceEmbeddings(ctx, "s1", modelA)
	for _, e := range listA {
		if e.AssetID == a2 {
			t.Fatalf("stale fingerprint embedding returned: %+v", listA)
		}
	}
	unA, _ = s.ListUnindexedEmbeddingAssets(ctx, "s1", modelA, 10)
	if len(unA) != 1 || unA[0].ID != a2 {
		t.Fatalf("stale asset not queued: %+v", unA)
	}
	if err := s.UpsertAssetEmbeddings(ctx, []AssetEmbedding{{AssetID: a2, ModelID: modelA, Vector: v2}}); err != nil {
		t.Fatal(err)
	}
	stA, _ = s.GetEmbeddingStats(ctx, "s1", modelA)
	if stA.Indexed != 3 {
		t.Fatalf("reindexed asset stats=%+v want indexed3", stA)
	}
	if a4 <= 0 {
		t.Fatal("invalid asset")
	}

	// Settings defaults and persistence for semantic recall.
	def := DefaultSettings()
	if !def.SemanticRecallEnabled || def.SemanticRecallPercent != 40 {
		t.Fatalf("default semantic recall=%v/%d want true/40", def.SemanticRecallEnabled, def.SemanticRecallPercent)
	}
	got, err := s.GetSettings(ctx)
	if err != nil || !got.SemanticRecallEnabled || got.SemanticRecallPercent != 40 {
		t.Fatalf("fresh settings semantic recall=%v/%d err=%v", got.SemanticRecallEnabled, got.SemanticRecallPercent, err)
	}
	cfg := got
	cfg.SemanticRecallEnabled = false
	cfg.SemanticRecallPercent = 5
	if err := s.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetSettings(ctx)
	if got.SemanticRecallEnabled || got.SemanticRecallPercent != 15 {
		t.Fatalf("saved clamp semantic recall=%v/%d want false/15", got.SemanticRecallEnabled, got.SemanticRecallPercent)
	}
	if err := s.SetSetting(ctx, "semantic_recall_percent", "200"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetSettings(ctx)
	if got.SemanticRecallPercent != 100 {
		t.Fatalf("high clamp percent=%d want 100", got.SemanticRecallPercent)
	}
	if err := s.SetSetting(ctx, "semantic_recall_enabled", "true"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting(ctx, "semantic_recall_percent", "65"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetSettings(ctx)
	if !got.SemanticRecallEnabled || got.SemanticRecallPercent != 65 {
		t.Fatalf("persisted semantic recall=%v/%d want true/65", got.SemanticRecallEnabled, got.SemanticRecallPercent)
	}
}

func testEncFloat32s(vals []float32) []byte {
	var norm float64
	for _, v := range vals {
		norm += float64(v) * float64(v)
	}
	norm = math.Sqrt(norm)
	out := make([]byte, len(vals)*4)
	for i, v := range vals {
		f := float32(float64(v) / norm)
		binary.LittleEndian.PutUint32(out[i*4:], math.Float32bits(f))
	}
	return out
}

func testDecFloat32s(b []byte) []float32 {
	out := make([]float32, len(b)/4)
	var norm float64
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
		norm += float64(out[i]) * float64(out[i])
	}
	if norm > 0 {
		for i := range out {
			out[i] = float32(float64(out[i]) / math.Sqrt(norm))
		}
	}
	return out
}

func testCosine(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
