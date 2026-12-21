package embed

import (
	"math"
	"media-decision/internal/vision"
	"sort"
)

// VectorItem is one candidate embedding vector for semantic text ranking.
type VectorItem struct {
	AssetID int64
	Vec     []float32
}

// SemanticMatch is one ranked semantic search result.
type SemanticMatch struct {
	AssetID    int64
	Similarity float64 // raw cosine similarity
	Score      float64 // 0..100 calibrated probability or fallback score
}

// SkippedCandidate is an indexed pending asset skipped by coarse recall.
type SkippedCandidate struct {
	AssetID    int64
	Similarity float64
}

func clamp01(v float64) float64 {
	if math.IsNaN(v) {
		return 0
	}
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// SigLIPProbability maps cosine similarity to a calibrated 0..1 probability
// using the model's logit scale/bias. If scale <= 0, falls back to (cos+1)/2.
func SigLIPProbability(cos, scale, bias float64) float64 {
	if scale > 0 {
		z := cos*scale + bias
		if z >= 0 {
			return clamp01(1 / (1 + math.Exp(-z)))
		}
		e := math.Exp(z)
		return clamp01(e / (1 + e))
	}
	return clamp01((cos + 1) / 2)
}

// RankByText ranks candidate embeddings against queryVec by cosine similarity
// descending (AssetID ascending for ties), returning the top limit matches.
func RankByText(queryVec []float32, items []VectorItem, scale, bias float64, limit int) []SemanticMatch {
	if len(queryVec) == 0 || len(items) == 0 {
		return []SemanticMatch{}
	}
	if limit <= 0 {
		limit = 40
	}
	out := make([]SemanticMatch, 0, len(items))
	for _, it := range items {
		if it.AssetID <= 0 || len(it.Vec) == 0 {
			continue
		}
		sim := vision.CosineSimilarity(queryVec, it.Vec)
		score := SigLIPProbability(sim, scale, bias) * 100
		if score < 0 {
			score = 0
		}
		if score > 100 {
			score = 100
		}
		out = append(out, SemanticMatch{AssetID: it.AssetID, Similarity: sim, Score: score})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Similarity != out[j].Similarity {
			return out[i].Similarity > out[j].Similarity
		}
		return out[i].AssetID < out[j].AssetID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// PartitionCoarseRecall orders pending assets for evaluation and selects
// low-similarity indexed assets that can be skipped without calling d1.
//
// Skipping only activates when len(pendingIDs) >= minActivate and
// recallPercent < 100. Once activated, indexed pending assets are ranked by
// cosine similarity to queryVec descending (then AssetID ascending); the top
// keepN = ceil(len(indexed)*recallPercent/100) (at least 1 when recallPercent > 0)
// are evaluated first, followed by all unindexed pending assets (never skipped).
func PartitionCoarseRecall(queryVec []float32, pendingIDs []int64, vecByAsset map[int64][]float32, recallPercent int, minActivate int) (orderedEvaluate []int64, skippedLowSim []SkippedCandidate) {
	if len(pendingIDs) == 0 {
		return []int64{}, []SkippedCandidate{}
	}
	if minActivate <= 0 {
		minActivate = 300
	}
	if recallPercent < 0 {
		recallPercent = 0
	}
	if recallPercent > 100 {
		recallPercent = 100
	}
	if len(pendingIDs) < minActivate || recallPercent >= 100 {
		return append([]int64(nil), pendingIDs...), []SkippedCandidate{}
	}
	type scored struct {
		id  int64
		sim float64
	}
	indexed := make([]scored, 0, len(pendingIDs))
	unindexed := make([]int64, 0, len(pendingIDs))
	seen := make(map[int64]bool, len(pendingIDs))
	for _, id := range pendingIDs {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		if vec, ok := vecByAsset[id]; ok && len(vec) > 0 && len(queryVec) > 0 {
			indexed = append(indexed, scored{id: id, sim: vision.CosineSimilarity(queryVec, vec)})
		} else {
			unindexed = append(unindexed, id)
		}
	}
	sort.SliceStable(indexed, func(i, j int) bool {
		if indexed[i].sim != indexed[j].sim {
			return indexed[i].sim > indexed[j].sim
		}
		return indexed[i].id < indexed[j].id
	})
	keepN := int(math.Ceil(float64(len(indexed)) * float64(recallPercent) / 100.0))
	if recallPercent > 0 && len(indexed) > 0 && keepN < 1 {
		keepN = 1
	}
	if keepN > len(indexed) {
		keepN = len(indexed)
	}
	orderedEvaluate = make([]int64, 0, keepN+len(unindexed))
	for i := 0; i < keepN; i++ {
		orderedEvaluate = append(orderedEvaluate, indexed[i].id)
	}
	orderedEvaluate = append(orderedEvaluate, unindexed...)
	skippedLowSim = make([]SkippedCandidate, 0, len(indexed)-keepN)
	for i := keepN; i < len(indexed); i++ {
		skippedLowSim = append(skippedLowSim, SkippedCandidate{AssetID: indexed[i].id, Similarity: indexed[i].sim})
	}
	return orderedEvaluate, skippedLowSim
}
