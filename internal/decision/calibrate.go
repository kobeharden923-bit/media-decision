package decision

import (
	"fmt"
	"math"
	"media-decision/internal/protocol"
	"sort"
	"strings"
)

// CalibrationSampleChange describes one non-manual decision whose predicted
// status would change after applying a proposed calibration.
type CalibrationSampleChange struct {
	AssetID      int64  `json:"asset_id"`
	Filename     string `json:"filename,omitempty"`
	MediaType    string `json:"media_type,omitempty"`
	OldStatus    string `json:"old_status"`
	NewStatus    string `json:"new_status"`
	OldScore     int    `json:"old_score"`
	NewScore     int    `json:"new_score"`
	NewReasonTag string `json:"new_reason_tag"`
}

// CalibrationPreview is the complete recommendation returned by
// CalibrateFromDecisions.
type CalibrationPreview struct {
	Ready               bool                       `json:"ready"`
	ManualKeptCount     int                        `json:"manual_kept_count"`
	ManualFilteredCount int                        `json:"manual_filtered_count"`
	Summary             string                     `json:"summary,omitempty"`
	ChangedTotal        int                        `json:"changed_total"`
	Transitions         map[string]int             `json:"transitions"`
	SampleChanges       []CalibrationSampleChange  `json:"sample_changes"`
	ProposedCalibration *protocol.CalibrationModel `json:"proposed_calibration,omitempty"`
}

type calibrationTrainingSample struct {
	x      []float64
	y      float64
	weight float64
}

func emptyCalibrationPreview(manualKept, manualFiltered int) CalibrationPreview {
	return CalibrationPreview{
		Ready:               false,
		ManualKeptCount:     manualKept,
		ManualFilteredCount: manualFiltered,
		Transitions:         map[string]int{},
		SampleChanges:       []CalibrationSampleChange{},
	}
}

// CalibrateFromDecisions fits a pure-Go L2-regularized logistic calibration
// from manual overrides and weak non-manual anchors. It is deterministic and
// entirely synthetic-pure: it only reads the supplied decisions and rule.
func CalibrateFromDecisions(rs protocol.RuleSet, decisions []protocol.Decision) CalibrationPreview {
	sorted := append([]protocol.Decision(nil), decisions...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].AssetID != sorted[j].AssetID {
			return sorted[i].AssetID < sorted[j].AssetID
		}
		return sorted[i].ID < sorted[j].ID
	})

	evaluated := make([]protocol.Decision, 0, len(sorted))
	manualKept := make([]protocol.Decision, 0)
	manualFiltered := make([]protocol.Decision, 0)
	manual := make([]protocol.Decision, 0)
	for _, d := range sorted {
		if len(d.Scores) == 0 || d.Status == protocol.StatusError || d.Status == protocol.StatusPending {
			continue
		}
		evaluated = append(evaluated, d)
		if d.ManualOverride && (d.Status == protocol.StatusKept || d.Status == protocol.StatusFiltered) {
			manual = append(manual, d)
			if d.Status == protocol.StatusKept {
				manualKept = append(manualKept, d)
			} else {
				manualFiltered = append(manualFiltered, d)
			}
		}
	}
	preview := emptyCalibrationPreview(len(manualKept), len(manualFiltered))
	if len(manual) < 3 {
		return preview
	}
	if rs.Routing != nil && rs.Routing.Calibration != nil &&
		rs.Routing.Calibration.ManualKeptCount == len(manualKept) &&
		rs.Routing.Calibration.ManualFilteredCount == len(manualFiltered) {
		return preview
	}

	// Auto-relax exclude checks that are systematically triggered on items the
	// user manually kept.
	relaxed := make([]string, 0)
	for _, c := range rs.Checks {
		if !c.Enabled || c.Type != protocol.CheckTypeExclude {
			continue
		}
		triggered := 0
		cutoff := float64(rs.ExcludeThreshold - 5)
		for _, d := range manualKept {
			if d.Scores[c.Name] >= cutoff {
				triggered++
			}
		}
		if triggered >= 2 || (len(manualKept) >= 2 && triggered*2 >= len(manualKept)) {
			relaxed = append(relaxed, c.Name)
		}
	}
	sort.Strings(relaxed)
	relaxedSet := make(map[string]bool, len(relaxed))
	for _, name := range relaxed {
		relaxedSet[name] = true
	}

	checkByName := make(map[string]protocol.Check, len(rs.Checks))
	featureSet := map[string]bool{}
	for _, c := range rs.Checks {
		if !c.Enabled {
			continue
		}
		checkByName[c.Name] = c
		featureSet[c.Name] = true
	}
	names := make([]string, 0, len(featureSet))
	for name := range featureSet {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return preview
	}
	featureIndex := make(map[string]int, len(names))
	for i, name := range names {
		featureIndex[name] = i
	}

	featureVector := func(scores map[string]float64) []float64 {
		x := make([]float64, len(names))
		for i, name := range names {
			c := checkByName[name]
			x[i] = normalizeCheckScore(c, scores[name]) / 100.0
		}
		return x
	}

	prior := make([]float64, len(names))
	for i, name := range names {
		if checkByName[name].Type == protocol.CheckTypeExclude {
			prior[i] = -0.5
		} else {
			prior[i] = 0.5
		}
	}

	samples := make([]calibrationTrainingSample, 0, len(manual)+48)
	for _, d := range manual {
		y := 0.0
		if d.Status == protocol.StatusKept {
			y = 1.0
		}
		samples = append(samples, calibrationTrainingSample{x: featureVector(d.Scores), y: y, weight: 4.0})
	}

	anchorKeptWeight := 0.15
	anchorFilteredWeight := 0.15
	if len(manualKept) == 0 {
		anchorKeptWeight = 0.35
	}
	if len(manualFiltered) == 0 {
		anchorFilteredWeight = 0.35
	}
	addedKept, addedFiltered := 0, 0
	for _, d := range evaluated {
		if d.ManualOverride {
			continue
		}
		switch d.Status {
		case protocol.StatusKept:
			if addedKept >= 24 {
				continue
			}
			addedKept++
			samples = append(samples, calibrationTrainingSample{x: featureVector(d.Scores), y: 1.0, weight: anchorKeptWeight})
		case protocol.StatusFiltered:
			if addedFiltered >= 24 {
				continue
			}
			if filteredOnlyByRelaxedExcludes(rs, d, relaxedSet) {
				continue
			}
			addedFiltered++
			samples = append(samples, calibrationTrainingSample{x: featureVector(d.Scores), y: 0.0, weight: anchorFilteredWeight})
		}
	}
	if len(samples) == 0 {
		return preview
	}

	bias, fitted, ok := fitLogisticCalibration(samples, prior)
	if !ok {
		return preview
	}
	weights := make(map[string]float64, len(names))
	for i, name := range names {
		if math.IsNaN(fitted[i]) || math.IsInf(fitted[i], 0) {
			return preview
		}
		weights[name] = fitted[i]
	}
	if math.IsNaN(bias) || math.IsInf(bias, 0) {
		return preview
	}

	cal := &protocol.CalibrationModel{
		Weights:             weights,
		Bias:                bias,
		RelaxedExcludes:     relaxed,
		ManualKeptCount:     len(manualKept),
		ManualFilteredCount: len(manualFiltered),
	}
	calibratedRule := rs
	if rs.Routing != nil {
		copyRouting := *rs.Routing
		calibratedRule.Routing = &copyRouting
	}
	if calibratedRule.Routing == nil {
		calibratedRule.Routing = &protocol.RoutingConfig{}
	}
	calibratedRule.Routing.Calibration = cal

	beforeCorrect := 0
	for _, d := range manual {
		if st, _, _ := ApplyRoutingRule(rs, d.Scores); st == d.Status {
			beforeCorrect++
		}
	}
	afterCorrect := 0
	for _, d := range manual {
		if st, _, _ := ApplyRoutingRule(calibratedRule, d.Scores); st == d.Status {
			afterCorrect++
		}
	}
	if afterCorrect <= 0 || afterCorrect < beforeCorrect {
		preview.Summary = "校准未通过人工样本一致性校验，未生成建议"
		return preview
	}

	transitions := map[string]int{}
	type pendingSample struct {
		priority int
		key      string
		change   CalibrationSampleChange
	}
	allChanges := make([]pendingSample, 0)
	for _, d := range sorted {
		if d.ManualOverride || len(d.Scores) == 0 || d.Status == protocol.StatusError {
			continue
		}
		newStatus, newScore, newReason := ApplyRoutingRule(calibratedRule, d.Scores)
		if newStatus == d.Status {
			continue
		}
		key := d.Status + "->" + newStatus
		transitions[key]++
		oldScore := 0
		if d.MatchScore != nil {
			oldScore = *d.MatchScore
		}
		priority := 9
		if key == "review->kept" {
			priority = 0
		} else if key == "filtered->kept" {
			priority = 1
		}
		allChanges = append(allChanges, pendingSample{
			priority: priority,
			key:      key,
			change: CalibrationSampleChange{
				AssetID:      d.AssetID,
				OldStatus:    d.Status,
				NewStatus:    newStatus,
				OldScore:     oldScore,
				NewScore:     newScore,
				NewReasonTag: newReason,
			},
		})
	}
	changedTotal := len(allChanges)
	sort.SliceStable(allChanges, func(i, j int) bool {
		if allChanges[i].priority != allChanges[j].priority {
			return allChanges[i].priority < allChanges[j].priority
		}
		if allChanges[i].key != allChanges[j].key {
			return allChanges[i].key < allChanges[j].key
		}
		return allChanges[i].change.AssetID < allChanges[j].change.AssetID
	})
	sampleChanges := make([]CalibrationSampleChange, 0, minInt(12, len(allChanges)))
	for _, it := range allChanges {
		if len(sampleChanges) >= 12 {
			break
		}
		sampleChanges = append(sampleChanges, it.change)
	}

	cal.Summary = buildCalibrationSummary(rs, cal)
	preview.Ready = changedTotal > 0 && afterCorrect >= beforeCorrect
	preview.Summary = cal.Summary
	preview.ChangedTotal = changedTotal
	preview.Transitions = transitions
	preview.SampleChanges = sampleChanges
	preview.ProposedCalibration = cal
	return preview
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func filteredOnlyByRelaxedExcludes(rs protocol.RuleSet, d protocol.Decision, relaxed map[string]bool) bool {
	if len(relaxed) == 0 || len(d.Scores) == 0 {
		return false
	}
	score := computeRoutingScore(rs, d.Scores)
	if score <= float64(rs.RejectThreshold) {
		return false
	}
	allTop, _ := excludeVeto(rs, d.Scores, nil)
	if allTop < float64(rs.ExcludeThreshold) {
		return false
	}
	nonRelaxedTop, _ := excludeVeto(rs, d.Scores, relaxed)
	return nonRelaxedTop < float64(rs.ExcludeThreshold)
}

func buildCalibrationSummary(rs protocol.RuleSet, cal *protocol.CalibrationModel) string {
	labels := map[string]string{}
	types := map[string]string{}
	for _, c := range rs.Checks {
		label := strings.TrimSpace(c.Label)
		if label == "" {
			label = c.Name
		}
		labels[c.Name] = label
		types[c.Name] = c.Type
	}
	names := make([]string, 0, len(cal.Weights))
	for name := range cal.Weights {
		names = append(names, name)
	}
	sort.Strings(names)
	bestUpName, bestDownName := "", ""
	bestUp, bestDown := 0.0, 0.0
	for _, name := range names {
		prior := 0.5
		if types[name] == protocol.CheckTypeExclude {
			prior = -0.5
		}
		delta := cal.Weights[name] - prior
		if delta > bestUp {
			bestUp, bestUpName = delta, name
		}
		if delta < bestDown {
			bestDown, bestDownName = delta, name
		}
	}
	parts := make([]string, 0, 3)
	if bestUpName != "" && bestUp > 0.02 {
		parts = append(parts, fmt.Sprintf("提升「%s」权重", labels[bestUpName]))
	}
	if bestDownName != "" && bestDown < -0.02 {
		parts = append(parts, fmt.Sprintf("降低「%s」权重", labels[bestDownName]))
	}
	for _, name := range cal.RelaxedExcludes {
		label := labels[name]
		if label == "" {
			label = name
		}
		parts = append(parts, fmt.Sprintf("放宽「%s」一票否决", label))
	}
	if len(parts) == 0 {
		return "微调检测项权重"
	}
	return strings.Join(parts, "，")
}

// fitLogisticCalibration solves weighted L2-regularized logistic regression
// using damped Newton/IRLS steps. It returns the intercept and feature weights.
func fitLogisticCalibration(samples []calibrationTrainingSample, prior []float64) (float64, []float64, bool) {
	n := len(prior)
	theta := make([]float64, n+1)
	for i := range prior {
		theta[i+1] = prior[i]
	}
	const (
		lambda    = 0.35
		maxIter   = 160
		tolerance = 1e-8
	)
	loss := func(th []float64) float64 {
		total := 0.0
		for _, s := range samples {
			z := th[0]
			for j := 0; j < n; j++ {
				z += th[j+1] * s.x[j]
			}
			var l float64
			if z > 0 {
				l = z + math.Log1p(math.Exp(-z))
			} else {
				l = math.Log1p(math.Exp(z))
			}
			total += s.weight * (l - s.y*z)
		}
		for j := 0; j < n; j++ {
			total += 0.5 * lambda * th[j+1] * th[j+1]
		}
		return total
	}
	for iter := 0; iter < maxIter; iter++ {
		grad := make([]float64, n+1)
		hess := make([][]float64, n+1)
		for i := range hess {
			hess[i] = make([]float64, n+1)
		}
		for _, s := range samples {
			z := theta[0]
			for j := 0; j < n; j++ {
				z += theta[j+1] * s.x[j]
			}
			p := sigmoid(z)
			diff := (p - s.y) * s.weight
			h := s.weight * p * (1 - p)
			if h < 0 {
				h = 0
			}
			grad[0] += diff
			hess[0][0] += h
			for j := 0; j < n; j++ {
				xj := s.x[j]
				grad[j+1] += diff * xj
				hess[0][j+1] += h * xj
				hess[j+1][0] += h * xj
				hess[j+1][j+1] += h * xj * xj
				for k := 0; k < j; k++ {
					hess[j+1][k+1] += h * xj * s.x[k]
					hess[k+1][j+1] += h * xj * s.x[k]
				}
			}
		}
		for j := 0; j < n; j++ {
			grad[j+1] += lambda * theta[j+1]
			hess[j+1][j+1] += lambda
		}
		for i := range hess {
			hess[i][i] += 1e-6
		}
		step, ok := solveLinearSystem(hess, grad)
		if !ok {
			return 0, nil, false
		}
		baseLoss := loss(theta)
		alpha := 1.0
		accepted := false
		for trial := 0; trial < 16; trial++ {
			cand := make([]float64, n+1)
			bad := false
			for i := range theta {
				cand[i] = theta[i] - alpha*step[i]
				if math.IsNaN(cand[i]) || math.IsInf(cand[i], 0) {
					bad = true
					break
				}
			}
			if !bad && loss(cand) <= baseLoss+1e-12 {
				theta = cand
				accepted = true
				break
			}
			alpha *= 0.5
		}
		if !accepted {
			break
		}
		maxDelta := 0.0
		for i := range theta {
			d := math.Abs(alpha * step[i])
			if d > maxDelta {
				maxDelta = d
			}
		}
		if maxDelta < tolerance {
			break
		}
	}
	for _, v := range theta {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, nil, false
		}
	}
	return theta[0], append([]float64(nil), theta[1:]...), true
}

func solveLinearSystem(a [][]float64, b []float64) ([]float64, bool) {
	n := len(b)
	m := make([][]float64, n)
	for i := 0; i < n; i++ {
		m[i] = make([]float64, n+1)
		copy(m[i], a[i])
		m[i][n] = b[i]
	}
	for col := 0; col < n; col++ {
		pivot := col
		maxAbs := math.Abs(m[col][col])
		for row := col + 1; row < n; row++ {
			if v := math.Abs(m[row][col]); v > maxAbs {
				maxAbs = v
				pivot = row
			}
		}
		if maxAbs < 1e-12 {
			return nil, false
		}
		if pivot != col {
			m[col], m[pivot] = m[pivot], m[col]
		}
		p := m[col][col]
		for j := col; j <= n; j++ {
			m[col][j] /= p
		}
		for row := 0; row < n; row++ {
			if row == col {
				continue
			}
			f := m[row][col]
			if f == 0 {
				continue
			}
			for j := col; j <= n; j++ {
				m[row][j] -= f * m[col][j]
			}
		}
	}
	x := make([]float64, n)
	for i := 0; i < n; i++ {
		x[i] = m[i][n]
	}
	return x, true
}
