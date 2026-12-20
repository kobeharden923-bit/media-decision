package vision

import (
	"encoding/binary"
	"math"
	"sort"
)

// BurstCandidate is one asset considered for time+embedding burst clustering.
type BurstCandidate struct {
	AssetID   int64
	TakenAt   int64
	Sharpness float64
	Vec       []float32
}

// BurstGroup is one cluster of near-identical burst items with its chosen
// sharpest representative.
type BurstGroup struct {
	RepresentativeID int64
	Members          []int64
	AssetIDs         []int64
}

// EmbeddingCandidate is one candidate embedding for visual rescue ranking.
type EmbeddingCandidate struct {
	AssetID int64
	Vec     []float32
}

// SimilarMatch is one ranked candidate returned by RankSimilarAssets.
type SimilarMatch struct {
	AssetID    int64
	Similarity float64
}

func normalizeFloat32s(v []float32) []float32 {
	out := append([]float32(nil), v...)
	var norm float64
	for _, x := range out {
		norm += float64(x) * float64(x)
	}
	if norm <= 0 {
		return out
	}
	norm = math.Sqrt(norm)
	for i := range out {
		out[i] = float32(float64(out[i]) / norm)
	}
	return out
}

// EncodeFloat32s L2-normalizes v and encodes it as little-endian float32 bytes.
func EncodeFloat32s(v []float32) []byte {
	if len(v) == 0 {
		return []byte{}
	}
	normed := normalizeFloat32s(v)
	out := make([]byte, len(normed)*4)
	for i, x := range normed {
		binary.LittleEndian.PutUint32(out[i*4:], math.Float32bits(x))
	}
	return out
}

// DecodeFloat32s decodes little-endian float32 bytes and L2-normalizes them.
func DecodeFloat32s(b []byte) []float32 {
	n := len(b) / 4
	if n <= 0 {
		return []float32{}
	}
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return normalizeFloat32s(out)
}

// CosineSimilarity returns 0 for empty or mismatched dimensions.
func CosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		dot += x * y
		na += x * x
		nb += y * y
	}
	if na <= 0 || nb <= 0 {
		return 0
	}
	sim := dot / (math.Sqrt(na) * math.Sqrt(nb))
	if sim > 1 {
		return 1
	}
	if sim < -1 {
		return -1
	}
	return sim
}

// ClusterBurstAssets greedily groups items sorted by TakenAt/AssetID when the
// time gap is <= maxGapSec and cosine similarity to the group representative is
// >= minSim. Every input item belongs to exactly one group.
func ClusterBurstAssets(items []BurstCandidate, maxGapSec int64, minSim float64) []BurstGroup {
	if maxGapSec <= 0 {
		maxGapSec = 8
	}
	if minSim <= 0 {
		minSim = 0.94
	}
	if len(items) == 0 {
		return []BurstGroup{}
	}
	sorted := append([]BurstCandidate(nil), items...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].TakenAt != sorted[j].TakenAt {
			return sorted[i].TakenAt < sorted[j].TakenAt
		}
		return sorted[i].AssetID < sorted[j].AssetID
	})
	groups := make([]BurstGroup, 0)
	var current []BurstCandidate
	var rep BurstCandidate
	lastAt := int64(0)
	finalize := func() {
		if len(current) == 0 {
			return
		}
		repID := rep.AssetID
		members := make([]int64, 0, len(current))
		for _, c := range current {
			if c.Sharpness > rep.Sharpness || (c.Sharpness == rep.Sharpness && c.AssetID < rep.AssetID) {
				rep = c
				repID = c.AssetID
			}
		}
		// Recompute representative and members in one deterministic pass.
		best := current[0]
		for _, c := range current[1:] {
			if c.Sharpness > best.Sharpness || (c.Sharpness == best.Sharpness && c.AssetID < best.AssetID) {
				best = c
			}
		}
		repID = best.AssetID
		for _, c := range current {
			members = append(members, c.AssetID)
		}
		ids := append([]int64(nil), members...)
		groups = append(groups, BurstGroup{RepresentativeID: repID, Members: members, AssetIDs: ids})
		current = nil
	}
	for _, c := range sorted {
		if len(current) == 0 {
			current = append(current, c)
			rep = c
			lastAt = c.TakenAt
			continue
		}
		sim := CosineSimilarity(rep.Vec, c.Vec)
		gap := c.TakenAt - lastAt
		if gap <= maxGapSec && sim >= minSim {
			current = append(current, c)
			if c.Sharpness > rep.Sharpness || (c.Sharpness == rep.Sharpness && c.AssetID < rep.AssetID) {
				rep = c
			}
			lastAt = c.TakenAt
		} else {
			finalize()
			current = append(current, c)
			rep = c
			lastAt = c.TakenAt
		}
	}
	finalize()
	return groups
}

// RankSimilarAssets computes max cosine similarity to any seed vector, filters
// >= minSim, and returns the top limit sorted by similarity DESC, AssetID ASC.
func RankSimilarAssets(seedVecs [][]float32, candidates []EmbeddingCandidate, excludeIDs map[int64]bool, minSim float64, limit int) []SimilarMatch {
	if minSim <= 0 {
		minSim = 0.78
	}
	if limit <= 0 {
		limit = 40
	}
	if len(seedVecs) == 0 || len(candidates) == 0 {
		return []SimilarMatch{}
	}
	out := make([]SimilarMatch, 0)
	for _, cand := range candidates {
		if cand.AssetID <= 0 || excludeIDs[cand.AssetID] || len(cand.Vec) == 0 {
			continue
		}
		best := 0.0
		for _, seed := range seedVecs {
			sim := CosineSimilarity(seed, cand.Vec)
			if sim > best {
				best = sim
			}
		}
		if best >= minSim {
			out = append(out, SimilarMatch{AssetID: cand.AssetID, Similarity: best})
		}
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
