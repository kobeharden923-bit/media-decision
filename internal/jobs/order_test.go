package jobs

import (
	"context"
	"fmt"
	"media-decision/internal/decision"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"media-decision/internal/vision"
	"testing"
)

type galleryOrderAsset struct {
	name  string
	taken int64
	size  int64
}

func TestRunnerExecutesPendingInGalleryOrder(t *testing.T) {
	ctx := context.Background()
	defs := []galleryOrderAsset{
		{name: "delta.jpg", taken: 200, size: 50},
		{name: "alpha.jpg", taken: 100, size: 90},
		{name: "charlie.jpg", taken: 300, size: 20},
		{name: "bravo.jpg", taken: 150, size: 70},
		{name: "echo.jpg", taken: 300, size: 10},
	}
	for _, sortMode := range []string{"", "taken_asc", "name_asc"} {
		t.Run("sort_"+sortMode, func(t *testing.T) {
			st := newTestStore(t)
			addLocalSource(t, ctx, st, "order-src")
			for i, d := range defs {
				if _, err := st.UpsertAsset(ctx, "order-src", protocol.AssetInput{
					AssetKey: d.name, RelPath: d.name, Filename: d.name,
					MediaType: protocol.MediaTypeImage, Size: d.size, Fingerprint: fmt.Sprintf("ofp-%d", i+1),
					TakenAt: d.taken,
				}); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := st.GetSettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Concurrency = 1
			cfg.FrameCount = 1
			cfg.MaxWidth = 256
			cfg.BurstSkipEnabled = false
			cfg.SemanticRecallEnabled = false
			if err := st.SaveSettings(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			eng := newSemanticOrderEngine()
			r := NewRunner(st, NewBroker(), &mockPreviewer{})
			r.EngineFactory = func(protocol.Settings) decision.Engine { return eng }
			tk, rs := createTask(t, ctx, st, "order-src", protocol.TaskStatusQueued, protocol.TaskScope{
				Sort: sortMode, Concurrency: 1, FrameCount: 1, MaxWidth: 256, Force: true,
			})
			if err := r.Start(ctx, tk.ID); err != nil {
				t.Fatal(err)
			}
			done := waitTaskStatus(t, ctx, st, tk.ID, protocol.TaskStatusDone)
			if done.DoneCount != len(defs) || done.TotalCount != len(defs) || done.ErrorCount != 0 {
				t.Fatalf("sort %q task stats wrong: %+v", sortMode, done)
			}
			// Expected order is exactly the ListAssets gallery order.
			page, err := st.ListAssets(ctx, protocol.AssetQuery{
				SourceID: "order-src", RuleSignature: rs.Signature, Sort: sortMode, PageSize: 100,
			})
			if err != nil {
				t.Fatal(err)
			}
			want := make([]int64, 0, len(page.Items))
			for _, a := range page.Items {
				want = append(want, a.ID)
			}
			order, calls := eng.snapshot()
			if len(order) != len(want) || len(calls) != len(want) {
				t.Fatalf("sort %q executed=%v want gallery order=%v", sortMode, order, want)
			}
			for i := range want {
				if order[i] != want[i] {
					t.Fatalf("sort %q executed=%v want gallery ListAssets order=%v", sortMode, order, want)
				}
			}
			if len(want) < 2 {
				t.Fatalf("need multiple assets to compare order")
			}
		})
	}
}

func TestBurstUnitsPreserveBatchOrder(t *testing.T) {
	// Batch order (gallery order): N1, A2, A1, N2.
	// ClusterBurstAssets clusters A2/A1 (taken 102/100) with sharpest A1 as
	// representative, while N1/N2 are separate singles. The burst group must not
	// jump ahead of N1 (earlier in batch), members must keep batch order [A2,A1],
	// and repID must still point at A1 for representative-first evaluation.
	batch := []protocol.Asset{
		{ID: 1, AssetKey: "N1.jpg", Filename: "N1.jpg", TakenAt: 200},
		{ID: 2, AssetKey: "A2.jpg", Filename: "A2.jpg", TakenAt: 102},
		{ID: 3, AssetKey: "A1.jpg", Filename: "A1.jpg", TakenAt: 100},
		{ID: 4, AssetKey: "N2.jpg", Filename: "N2.jpg", TakenAt: 400},
	}
	embeddings := map[int64]store.VisionEmbedding{
		1: {AssetID: 1, FeatureVec: vision.EncodeFloat32s([]float32{0, 1, 0}), Sharpness: 0.5},
		2: {AssetID: 2, FeatureVec: vision.EncodeFloat32s([]float32{1, 0, 0}), Sharpness: 0.4},
		3: {AssetID: 3, FeatureVec: vision.EncodeFloat32s([]float32{1, 0, 0}), Sharpness: 0.9},
		4: {AssetID: 4, FeatureVec: vision.EncodeFloat32s([]float32{0, 1, 0}), Sharpness: 0.6},
	}
	units := burstUnitsForBatch(batch, embeddings)
	if len(units) != 3 {
		t.Fatalf("units=%d want 3: %+v", len(units), units)
	}
	// Unit 0: single N1 remains first.
	if len(units[0].members) != 1 || units[0].members[0].ID != 1 || units[0].burst {
		t.Fatalf("unit0 should be single N1: %+v", units[0])
	}
	// Unit 1: burst group at min batch index of its members, members in batch order.
	if !units[1].burst || len(units[1].members) != 2 || units[1].members[0].ID != 2 || units[1].members[1].ID != 3 {
		t.Fatalf("unit1 should be burst [A2(2), A1(3)]: %+v", units[1])
	}
	if units[1].repID != 3 {
		t.Fatalf("unit1 repID=%d want sharpest A1(3)", units[1].repID)
	}
	// Unit 2: single N2 remains after the burst group.
	if len(units[2].members) != 1 || units[2].members[0].ID != 4 || units[2].burst {
		t.Fatalf("unit2 should be single N2: %+v", units[2])
	}
}
