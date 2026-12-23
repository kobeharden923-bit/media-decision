package server

import (
	"context"
	"fmt"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"testing"
	"time"
)

type previewItemResp struct {
	AssetID          int64              `json:"asset_id"`
	Filename         string             `json:"filename"`
	MediaType        string             `json:"media_type"`
	PreviewKey       string             `json:"preview_key"`
	PreviewStatus    string             `json:"preview_status"`
	PreviewScore     *int               `json:"preview_score"`
	PreviewReasonTag string             `json:"preview_reason_tag"`
	Scores           map[string]float64 `json:"scores"`
	LatencyMs        int                `json:"latency_ms"`
	ErrorMsg         string             `json:"error_msg"`
	CurrentStatus    string             `json:"current_status"`
	CurrentScore     *int               `json:"current_score"`
	CurrentReasonTag string             `json:"current_reason_tag"`
	Changed          bool               `json:"changed"`
}

type previewResp struct {
	SourceID       string            `json:"source_id"`
	Items          []previewItemResp `json:"items"`
	SampleCount    int               `json:"sample_count"`
	ChangedCount   int               `json:"changed_count"`
	TotalLatencyMs int               `json:"total_latency_ms"`
	Summary        map[string]int    `json:"summary"`
}

func testPreviewRulePayload() map[string]any {
	return map[string]any{
		"name":  "测试试跑规则",
		"brief": "试跑示例",
		"checks": []map[string]any{
			{"name": "matches_brief", "label": "核心匹配", "type": "yesno", "enabled": true},
			{"name": "has_watermark", "label": "水印", "type": "exclude", "enabled": true, "tag": "WATERMARK"},
		},
		"keep_threshold":    75,
		"reject_threshold":  35,
		"exclude_threshold": 65,
		"routing":           map[string]any{"mode": "weighted"},
	}
}

func queryDecisionCount(t *testing.T, st *store.Store) int {
	t.Helper()
	var n int
	if err := st.ReadDB().QueryRow(`SELECT COUNT(*) FROM decisions`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func queryTaskCount(t *testing.T, st *store.Store) int {
	t.Helper()
	var n int
	if err := st.ReadDB().QueryRow(`SELECT COUNT(*) FROM screening_tasks`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func activeRuleState(t *testing.T, st *store.Store) (string, string) {
	t.Helper()
	rs, err := st.GetActiveRule(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return rs.Signature, rs.UpdatedAt
}

func seedPreviewSourceAndAssets(t *testing.T, e *testEnv, sourceID, kind string, n int) (protocol.RuleSet, []int64) {
	t.Helper()
	ctx := context.Background()
	if err := e.st.CreateSource(ctx, &protocol.Source{ID: sourceID, Name: sourceID, Kind: kind, RootPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	active, err := e.st.GetActiveRule(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, 0, n)
	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("preview-%02d.jpg", i)
		id, err := e.st.UpsertAsset(ctx, sourceID, protocol.AssetInput{
			AssetKey: name, RelPath: name, Filename: name, MediaType: protocol.MediaTypeImage,
			Size: int64(100 + i), Fingerprint: fmt.Sprintf("pfp-%d", i), TakenAt: int64(1000 + i),
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return *active, ids
}

func seedPreviewDecision(t *testing.T, st *store.Store, rs protocol.RuleSet, sourceID string, assetID int64, fp, status string, score int) {
	t.Helper()
	sc := score
	if err := st.UpsertDecision(context.Background(), &protocol.Decision{
		AssetID: assetID, SourceID: sourceID, RuleSetID: rs.ID, RuleSignature: rs.Signature,
		AssetFingerprint: fp, Status: status, MatchScore: &sc,
		Scores: map[string]float64{"matches_brief": float64(score)},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGetAssetReturnsStructuredProvenance(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, defaultRT(t))
	rs, ids := seedPreviewSourceAndAssets(t, e, "prov-src", protocol.SourceKindLocal, 1)
	score := 12
	if err := e.st.UpsertDecision(ctx, &protocol.Decision{
		AssetID: ids[0], SourceID: "prov-src", RuleSetID: rs.ID, RuleSignature: rs.Signature,
		AssetFingerprint: "pfp-1", Status: protocol.StatusFiltered, MatchScore: &score,
		ReasonTag: "SEMANTIC-SKIP", Scores: map[string]float64{"semantic_prob": 12.5},
	}); err != nil {
		t.Fatal(err)
	}
	rec := e.do("GET", fmt.Sprintf("/api/v1/assets/%d", ids[0]), nil, nil)
	mustStatus(t, rec, 200)
	var asset protocol.Asset
	decodeJSONBody(t, rec, &asset)
	if asset.Provenance == nil {
		t.Fatalf("missing provenance in asset detail: %s", rec.Body.String())
	}
	if asset.Provenance.Stage != "semantic_skip" || asset.Provenance.Label != "SigLIP 粗排跳过" ||
		asset.Provenance.Metrics["semantic_prob"] != "12.5%" || asset.Provenance.Summary == "" {
		t.Fatalf("unexpected provenance: %+v", asset.Provenance)
	}
	// Manual override provenance via the override endpoint.
	rec = e.do("POST", fmt.Sprintf("/api/v1/assets/%d/override", ids[0]), map[string]any{
		"status": "kept", "reason": "manual", "rule_set_id": rs.ID,
	}, nil)
	mustStatus(t, rec, 200)
	rec = e.do("GET", fmt.Sprintf("/api/v1/assets/%d", ids[0]), nil, nil)
	mustStatus(t, rec, 200)
	decodeJSONBody(t, rec, &asset)
	if asset.Provenance == nil || asset.Provenance.Stage != "manual" || asset.Provenance.Label != "人工覆盖" {
		t.Fatalf("manual provenance wrong: %+v", asset.Provenance)
	}
}

func TestRulePreviewAutoStratifiedSamplingAndNoSideEffects(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, defaultRT(t))
	rs, ids := seedPreviewSourceAndAssets(t, e, "preview-auto", protocol.SourceKindLocal, 12)
	// 3 review, 3 kept, 3 filtered (taken_at DESC => ids[11], ids[10], ids[9] ...),
	// plus 3 pending.
	statuses := []string{
		protocol.StatusFiltered, protocol.StatusReview, protocol.StatusKept,
		protocol.StatusFiltered, protocol.StatusReview, protocol.StatusKept,
		protocol.StatusFiltered, protocol.StatusReview, protocol.StatusKept,
	}
	scores := []int{30, 55, 88, 25, 60, 90, 20, 50, 85}
	for i := range statuses {
		seedPreviewDecision(t, e.st, rs, "preview-auto", ids[i], fmt.Sprintf("pfp-%d", i+1), statuses[i], scores[i])
	}
	// Grab one review decision id as manual override to ensure preview does not mutate it.
	if err := e.st.OverrideDecision(ctx, ids[7], "preview-auto", rs.ID, rs.Signature, "pfp-8", protocol.StatusReview, "manual"); err != nil {
		t.Fatal(err)
	}

	beforeSig, beforeUpdated := activeRuleState(t, e.st)
	beforeDecisions := queryDecisionCount(t, e.st)
	beforeTasks := queryTaskCount(t, e.st)
	ch, unsub := e.broker.Subscribe()
	defer unsub()
	col := collectEvents(ch)

	rec := e.do("POST", "/api/v1/active-rule/preview", map[string]any{
		"source_id": "preview-auto", "rule": testPreviewRulePayload(), "sample_count": 6,
	}, nil)
	mustStatus(t, rec, 200)
	var out previewResp
	decodeJSONBody(t, rec, &out)
	if out.SourceID != "preview-auto" || out.SampleCount != 6 || len(out.Items) != 6 {
		t.Fatalf("preview response shape wrong: %+v", out)
	}
	// Stratified: 2 review, 2 kept, 2 filtered, no pending.
	countsByStatus := map[string]int{}
	seen := map[int64]bool{}
	for _, it := range out.Items {
		countsByStatus[it.CurrentStatus]++
		if seen[it.AssetID] {
			t.Fatalf("duplicate sampled asset %d", it.AssetID)
		}
		seen[it.AssetID] = true
		if it.PreviewStatus != protocol.StatusFiltered || it.PreviewReasonTag != "WATERMARK" {
			t.Fatalf("dry-run routing not applied: %+v", it)
		}
		if it.PreviewScore == nil || *it.PreviewScore != 85 {
			t.Fatalf("preview score wrong: %+v", it)
		}
		if it.Scores["matches_brief"] != 85 || it.Scores["has_watermark"] != 85 {
			t.Fatalf("preview scores missing: %+v", it.Scores)
		}
		if it.Changed != (it.CurrentStatus != it.PreviewStatus) {
			t.Fatalf("changed flag mismatch: %+v", it)
		}
	}
	if countsByStatus[protocol.StatusReview] != 2 || countsByStatus[protocol.StatusKept] != 2 ||
		countsByStatus[protocol.StatusFiltered] != 2 || countsByStatus[protocol.StatusPending] != 0 {
		t.Fatalf("stratified sample counts wrong: %v", countsByStatus)
	}
	if out.Summary["filtered"] != 6 || out.Summary["kept"] != 0 || out.Summary["review"] != 0 || out.Summary["error"] != 0 {
		t.Fatalf("summary wrong: %+v", out.Summary)
	}
	if out.ChangedCount != 4 {
		t.Fatalf("changed_count=%d want 4 (2 review->filtered + 2 kept->filtered)", out.ChangedCount)
	}
	if out.TotalLatencyMs < 0 {
		t.Fatalf("total_latency_ms=%d want >=0", out.TotalLatencyMs)
	}
	// No side effects: active rule, decisions, tasks, SSE all unchanged.
	afterSig, afterUpdated := activeRuleState(t, e.st)
	if afterSig != beforeSig || afterUpdated != beforeUpdated {
		t.Fatalf("active rule changed by preview: %s/%s -> %s/%s", beforeSig, beforeUpdated, afterSig, afterUpdated)
	}
	if got := queryDecisionCount(t, e.st); got != beforeDecisions {
		t.Fatalf("decisions changed by preview: %d -> %d", beforeDecisions, got)
	}
	if got := queryTaskCount(t, e.st); got != beforeTasks {
		t.Fatalf("tasks changed by preview: %d -> %d", beforeTasks, got)
	}
	// Manual override decision row must remain untouched.
	md, err := e.st.GetDecision(ctx, ids[7], rs.Signature)
	if err != nil || md.Status != protocol.StatusReview || !md.ManualOverride {
		t.Fatalf("manual decision mutated by preview: %+v err=%v", md, err)
	}
	time.Sleep(40 * time.Millisecond)
	if evs := col.snapshot(); len(evs) != 0 {
		t.Fatalf("preview published SSE events: %+v", evs)
	}
}

func TestRulePreviewMobilePrefersPreviewKey(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, defaultRT(t))
	rs, ids := seedPreviewSourceAndAssets(t, e, "preview-mob", protocol.SourceKindMobile, 3)
	// Give the oldest asset a preview key while newer ones have none.
	if err := e.st.UpdatePreview(ctx, ids[0], "mob-key-1", 1); err != nil {
		t.Fatal(err)
	}
	for i := range ids {
		seedPreviewDecision(t, e.st, rs, "preview-mob", ids[i], fmt.Sprintf("pfp-%d", i+1), protocol.StatusReview, 55)
	}
	rec := e.do("POST", "/api/v1/active-rule/preview", map[string]any{
		"source_id": "preview-mob", "rule": testPreviewRulePayload(), "sample_count": 1,
	}, nil)
	mustStatus(t, rec, 200)
	var out previewResp
	decodeJSONBody(t, rec, &out)
	if len(out.Items) != 1 {
		t.Fatalf("sample_count=1 returned %d items", len(out.Items))
	}
	if out.Items[0].AssetID != ids[0] {
		t.Fatalf("mobile sample should prefer preview_key asset %d, got %d", ids[0], out.Items[0].AssetID)
	}
	if out.Items[0].PreviewKey != "mob-key-1" {
		t.Fatalf("preview key not echoed: %+v", out.Items[0])
	}
}

func TestRulePreviewExplicitAssetIDsOrderAndValidation(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, defaultRT(t))
	rs, ids := seedPreviewSourceAndAssets(t, e, "preview-explicit", protocol.SourceKindLocal, 4)
	_, otherIDs := seedPreviewSourceAndAssets(t, e, "preview-other", protocol.SourceKindLocal, 1)
	// Seed current decisions for two assets.
	seedPreviewDecision(t, e.st, rs, "preview-explicit", ids[0], "pfp-1", protocol.StatusKept, 90)
	seedPreviewDecision(t, e.st, rs, "preview-explicit", ids[1], "pfp-2", protocol.StatusKept, 90)

	rec := e.do("POST", "/api/v1/active-rule/preview", map[string]any{
		"source_id": "preview-explicit",
		"rule":      testPreviewRulePayload(),
		"asset_ids": []int64{ids[2], otherIDs[0], ids[0], ids[2], 99999, ids[3]},
	}, nil)
	mustStatus(t, rec, 200)
	var out previewResp
	decodeJSONBody(t, rec, &out)
	want := []int64{ids[2], ids[0], ids[3]}
	if len(out.Items) != len(want) {
		t.Fatalf("explicit items=%d want %d: %+v", len(out.Items), len(want), out.Items)
	}
	for i, id := range want {
		if out.Items[i].AssetID != id {
			t.Fatalf("explicit order[%d]=%d want %d", i, out.Items[i].AssetID, id)
		}
	}
	if out.Items[1].CurrentStatus != protocol.StatusKept || out.Items[1].CurrentScore == nil || *out.Items[1].CurrentScore != 90 {
		t.Fatalf("current decision not attached: %+v", out.Items[1])
	}
	if out.Items[2].CurrentStatus != protocol.StatusPending || out.Items[2].CurrentScore != nil {
		t.Fatalf("pending current status wrong: %+v", out.Items[2])
	}

	// Cross-source only -> 400.
	rec = e.do("POST", "/api/v1/active-rule/preview", map[string]any{
		"source_id": "preview-explicit", "rule": testPreviewRulePayload(), "asset_ids": []int64{otherIDs[0]},
	}, nil)
	mustStatus(t, rec, 400)

	// Validation errors.
	rec = e.do("POST", "/api/v1/active-rule/preview", map[string]any{
		"rule": testPreviewRulePayload(),
	}, nil)
	mustStatus(t, rec, 400)
	rec = e.do("POST", "/api/v1/active-rule/preview", map[string]any{
		"source_id": "preview-explicit",
	}, nil)
	mustStatus(t, rec, 400)
	badRule := testPreviewRulePayload()
	badRule["checks"] = []map[string]any{}
	rec = e.do("POST", "/api/v1/active-rule/preview", map[string]any{
		"source_id": "preview-explicit", "rule": badRule,
	}, nil)
	mustStatus(t, rec, 400)
	badRule2 := testPreviewRulePayload()
	badRule2["checks"] = []map[string]any{{"name": "9bad-name", "label": "坏", "type": "yesno", "enabled": true}}
	rec = e.do("POST", "/api/v1/active-rule/preview", map[string]any{
		"source_id": "preview-explicit", "rule": badRule2,
	}, nil)
	mustStatus(t, rec, 400)
	badThreshold := testPreviewRulePayload()
	badThreshold["reject_threshold"] = 90
	rec = e.do("POST", "/api/v1/active-rule/preview", map[string]any{
		"source_id": "preview-explicit", "rule": badThreshold,
	}, nil)
	mustStatus(t, rec, 400)
	rec = e.do("POST", "/api/v1/active-rule/preview", map[string]any{
		"source_id": "missing-source", "rule": testPreviewRulePayload(),
	}, nil)
	mustStatus(t, rec, 404)

	// Empty active source -> 400 "当前媒体源暂无可试跑的素材".
	if err := e.st.CreateSource(ctx, &protocol.Source{ID: "preview-empty", Name: "empty", Kind: protocol.SourceKindLocal, RootPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	rec = e.do("POST", "/api/v1/active-rule/preview", map[string]any{
		"source_id": "preview-empty", "rule": testPreviewRulePayload(),
	}, nil)
	mustStatus(t, rec, 400)
}
