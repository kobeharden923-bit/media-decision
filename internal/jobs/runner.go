package jobs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"media-decision/internal/decision"
	"media-decision/internal/embed"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"media-decision/internal/vision"
	"slices"
	"strings"
	"sync"
	"time"
)

// Previewer is the subset of media.Previewer used by the screening runner.
type Previewer interface {
	Frames(ctx context.Context, path string, w, n int) (string, []string, float64, error)
	ReadFrames(key string) ([]string, error)
}

// EngineFactory builds a decision engine from hub settings. Tests may inject a
// factory returning a mock engine.
type EngineFactory func(protocol.Settings) decision.Engine

// DefaultEngineFactory selects D1 or OpenAI protocol based on settings.
func DefaultEngineFactory(cfg protocol.Settings) decision.Engine {
	if cfg.Protocol == protocol.ProtocolOpenAIVision {
		return decision.OpenAI{Endpoint: cfg.Endpoint, Model: cfg.Model, APIKey: cfg.APIKey, Client: decision.SharedHTTPClient()}
	}
	return decision.D1{Endpoint: cfg.Endpoint, Model: cfg.Model, APIKey: cfg.APIKey, Client: decision.SharedHTTPClient()}
}

type runHandle struct {
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	stop   string // "paused" or "cancelled"

	ruleMu  sync.RWMutex
	rule    protocol.RuleSet
	oldSigs []string
	taskRef *protocol.ScreeningTask
}

func cloneRuleSet(rs protocol.RuleSet) protocol.RuleSet {
	out := rs
	out.Checks = append([]protocol.Check(nil), rs.Checks...)
	if rs.Routing != nil {
		routing := *rs.Routing
		if rs.Routing.Calibration != nil {
			cal := *rs.Routing.Calibration
			if rs.Routing.Calibration.Weights != nil {
				cal.Weights = make(map[string]float64, len(rs.Routing.Calibration.Weights))
				for k, v := range rs.Routing.Calibration.Weights {
					cal.Weights[k] = v
				}
			}
			if rs.Routing.Calibration.RelaxedExcludes != nil {
				cal.RelaxedExcludes = append([]string(nil), rs.Routing.Calibration.RelaxedExcludes...)
			}
			routing.Calibration = &cal
		}
		out.Routing = &routing
	}
	return out
}

func (h *runHandle) currentRule() protocol.RuleSet {
	h.ruleMu.RLock()
	defer h.ruleMu.RUnlock()
	return cloneRuleSet(h.rule)
}

func (h *runHandle) recordOldSigLocked(sig string) {
	if sig == "" {
		return
	}
	for _, existing := range h.oldSigs {
		if existing == sig {
			return
		}
	}
	h.oldSigs = append(h.oldSigs, sig)
}

func (h *runHandle) syncRouting(oldSig string, next protocol.RuleSet) {
	h.ruleMu.Lock()
	defer h.ruleMu.Unlock()
	if oldSig == "" || h.rule.Signature != oldSig {
		return
	}
	h.recordOldSigLocked(oldSig)
	h.rule = cloneRuleSet(next)
	if h.taskRef != nil {
		h.taskRef.RuleSetID = next.ID
		h.taskRef.RuleSignature = next.Signature
		snap := cloneRuleSet(next)
		h.taskRef.Scope.RuleSnapshot = &snap
	}
}

func (h *runHandle) drainOldSignatures() []string {
	h.ruleMu.Lock()
	defer h.ruleMu.Unlock()
	out := append([]string(nil), h.oldSigs...)
	h.oldSigs = nil
	return out
}

func (h *runHandle) requestStop(reason string) bool {
	h.mu.Lock()
	if h.stop != "" {
		h.mu.Unlock()
		return false
	}
	h.stop = reason
	h.mu.Unlock()
	h.cancel()
	return true
}
func (h *runHandle) stopReason() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stop
}

func (h *runHandle) sourceID() string {
	if h == nil || h.taskRef == nil {
		return ""
	}
	h.ruleMu.RLock()
	defer h.ruleMu.RUnlock()
	return h.taskRef.SourceID
}

type Runner struct {
	Store                 *store.Store
	Broker                *Broker
	Previewer             Previewer
	EngineFactory         EngineFactory
	Notify                Notifier
	OnTaskFinished        func(sourceID string)
	Embedder              embed.Embedder
	CoarseRecallMinAssets int

	mu               sync.Mutex
	runs             map[string]*runHandle
	scaledFrameCache *scaledFrameCache
}

func NewRunner(s *store.Store, b *Broker, previewers ...Previewer) *Runner {
	r := &Runner{
		Store:            s,
		Broker:           b,
		runs:             map[string]*runHandle{},
		scaledFrameCache: newScaledFrameCache(),
	}
	if len(previewers) > 0 {
		r.Previewer = previewers[0]
	}
	return r
}

func (r *Runner) publish(e protocol.SSEEvent) {
	if r.Broker == nil {
		return
	}
	if e.TS == "" {
		e.TS = protocol.NowISO()
	}
	r.Broker.Publish(e)
}

func (r *Runner) Recover(ctx context.Context) error {
	return r.Store.RecoverRunningTasks(ctx)
}

func (r *Runner) coarseRecallMinAssets() int {
	if r != nil && r.CoarseRecallMinAssets > 0 {
		return r.CoarseRecallMinAssets
	}
	return 300
}

func (r *Runner) factory() EngineFactory {
	if r.EngineFactory != nil {
		return r.EngineFactory
	}
	return DefaultEngineFactory
}

// Start launches a screening task in the background. Starting an already
// running task returns an error.
func (r *Runner) Start(ctx context.Context, taskID string) error {
	task, err := r.Store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if task.Status == protocol.TaskStatusRunning {
		return fmt.Errorf("task %s already running", taskID)
	}
	source, err := r.Store.GetSource(ctx, task.SourceID)
	if err != nil {
		return err
	}
	var rs *protocol.RuleSet
	if task.Scope.RuleSnapshot != nil && task.Scope.RuleSnapshot.Signature == task.RuleSignature {
		snap := cloneRuleSet(*task.Scope.RuleSnapshot)
		rs = &snap
	} else {
		rs, err = r.Store.GetRuleSetBySignature(ctx, task.RuleSignature)
		if err != nil {
			rs, err = r.Store.GetRuleSet(ctx, task.RuleSetID)
			if err != nil {
				return err
			}
		}
	}
	cfg, err := r.Store.GetSettings(ctx)
	if err != nil {
		return err
	}

	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	h := &runHandle{
		cancel:  cancel,
		done:    make(chan struct{}),
		rule:    cloneRuleSet(*rs),
		taskRef: task,
	}
	r.mu.Lock()
	if r.runs == nil {
		r.runs = map[string]*runHandle{}
	}
	if _, ok := r.runs[taskID]; ok {
		r.mu.Unlock()
		cancel()
		return fmt.Errorf("task %s already running", taskID)
	}
	r.runs[taskID] = h
	h.ruleMu.Lock()
	now := protocol.NowISO()
	task.Status = protocol.TaskStatusRunning
	if task.StartedAt == nil {
		task.StartedAt = &now
	}
	task.FinishedAt = nil
	if err := r.Store.UpdateTask(ctx, task); err != nil {
		h.ruleMu.Unlock()
		delete(r.runs, taskID)
		r.mu.Unlock()
		cancel()
		close(h.done)
		return err
	}
	cp := *task
	h.ruleMu.Unlock()
	r.mu.Unlock()
	r.publish(protocol.SSEEvent{Type: "task.status", TaskID: task.ID, SourceID: task.SourceID, Task: &cp})

	go r.run(runCtx, h, task, source, cfg)
	return nil
}

func (r *Runner) release(taskID string, h *runHandle) {
	r.mu.Lock()
	if r.runs[taskID] == h {
		delete(r.runs, taskID)
	}
	r.mu.Unlock()
}

// SyncActiveRouting atomically switches every live run whose rule matches
// oldSig onto next, and updates running/paused/queued tasks in SQLite so a
// resumed task also writes directly to next.Signature.
func (r *Runner) SyncActiveRouting(ctx context.Context, oldSig string, next protocol.RuleSet) error {
	if r == nil || oldSig == "" || oldSig == next.Signature {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	for _, h := range r.runs {
		h.syncRouting(oldSig, next)
	}
	r.mu.Unlock()
	if r.Store != nil {
		return r.Store.SyncActiveTaskRouting(ctx, oldSig, next)
	}
	return nil
}

func (r *Runner) Pause(ctx context.Context, taskID string) error {
	r.mu.Lock()
	h := r.runs[taskID]
	r.mu.Unlock()
	if h != nil {
		h.requestStop(protocol.TaskStatusPaused)
		select {
		case <-h.done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// Not currently running (e.g. queued): persist paused directly.
	t, err := r.Store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	t.Status = protocol.TaskStatusPaused
	if err := r.Store.UpdateTask(ctx, t); err != nil {
		return err
	}
	cp := *t
	r.publish(protocol.SSEEvent{Type: "task.status", TaskID: t.ID, SourceID: t.SourceID, Task: &cp})
	return nil
}

func (r *Runner) Resume(ctx context.Context, taskID string) error {
	r.mu.Lock()
	_, active := r.runs[taskID]
	r.mu.Unlock()
	if active {
		return fmt.Errorf("task %s already running", taskID)
	}
	t, err := r.Store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	t.Status = protocol.TaskStatusQueued
	if err := r.Store.UpdateTask(ctx, t); err != nil {
		return err
	}
	cp := *t
	r.publish(protocol.SSEEvent{Type: "task.status", TaskID: t.ID, SourceID: t.SourceID, Task: &cp})
	return r.Start(ctx, taskID)
}

func (r *Runner) Cancel(ctx context.Context, taskID string) error {
	r.mu.Lock()
	h := r.runs[taskID]
	r.mu.Unlock()
	if h != nil {
		h.requestStop(protocol.TaskStatusCancelled)
		select {
		case <-h.done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	t, err := r.Store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	now := protocol.NowISO()
	t.Status = protocol.TaskStatusCancelled
	t.FinishedAt = &now
	if err := r.Store.UpdateTask(ctx, t); err != nil {
		return err
	}
	cp := *t
	r.publish(protocol.SSEEvent{Type: "task.status", TaskID: t.ID, SourceID: t.SourceID, Task: &cp})
	return nil
}

// CancelBySource cancels all live screening runs for a source and waits until
// their goroutines have stopped writing to SQLite. Remaining persisted
// running/paused/queued tasks for the source are then marked cancelled so no
// stale task can be resumed after the source is deleted.
func (r *Runner) CancelBySource(sourceID string) {
	if r == nil || strings.TrimSpace(sourceID) == "" {
		return
	}
	r.mu.Lock()
	handles := make([]*runHandle, 0)
	for _, h := range r.runs {
		if h != nil && h.sourceID() == sourceID {
			handles = append(handles, h)
		}
	}
	r.mu.Unlock()
	for _, h := range handles {
		h.requestStop(protocol.TaskStatusCancelled)
	}
	for _, h := range handles {
		<-h.done
	}
	if r.Store == nil {
		return
	}
	tasks, err := r.Store.ListTasks(context.Background(), sourceID)
	if err != nil {
		return
	}
	now := protocol.NowISO()
	for i := range tasks {
		t := tasks[i]
		if t.Status != protocol.TaskStatusRunning && t.Status != protocol.TaskStatusPaused && t.Status != protocol.TaskStatusQueued {
			continue
		}
		t.Status = protocol.TaskStatusCancelled
		t.FinishedAt = &now
		if err := r.Store.UpdateTask(context.Background(), &t); err != nil {
			continue
		}
		cp := t
		r.publish(protocol.SSEEvent{Type: "task.status", TaskID: t.ID, SourceID: t.SourceID, Task: &cp})
	}
}

type evalOutcome struct {
	decision *protocol.Decision
	latency  int
	tokens   int
	isError  bool
	errMsg   string
	canceled bool
}

type burstWorkUnit struct {
	repID   int64
	members []protocol.Asset
	burst   bool
}

func burstUnitsForBatch(batch []protocol.Asset, embeddings map[int64]store.VisionEmbedding) []burstWorkUnit {
	if len(batch) == 0 {
		return []burstWorkUnit{}
	}
	if len(embeddings) == 0 {
		units := make([]burstWorkUnit, 0, len(batch))
		for _, a := range batch {
			units = append(units, burstWorkUnit{members: []protocol.Asset{a}})
		}
		return units
	}
	assetByID := make(map[int64]protocol.Asset, len(batch))
	batchIndex := make(map[int64]int, len(batch))
	candidates := make([]vision.BurstCandidate, 0, len(batch))
	for idx, a := range batch {
		assetByID[a.ID] = a
		batchIndex[a.ID] = idx
		emb, ok := embeddings[a.ID]
		if !ok {
			continue
		}
		vec := vision.DecodeFloat32s(emb.FeatureVec)
		if len(vec) == 0 {
			continue
		}
		candidates = append(candidates, vision.BurstCandidate{
			AssetID: a.ID, TakenAt: a.TakenAt, Sharpness: emb.Sharpness, Vec: vec,
		})
	}
	if len(candidates) == 0 {
		units := make([]burstWorkUnit, 0, len(batch))
		for _, a := range batch {
			units = append(units, burstWorkUnit{members: []protocol.Asset{a}})
		}
		return units
	}
	groups := vision.ClusterBurstAssets(candidates, 8, 0.94)
	type indexedUnit struct {
		index int
		unit  burstWorkUnit
	}
	indexedUnits := make([]indexedUnit, 0, len(batch))
	grouped := map[int64]bool{}
	for _, g := range groups {
		members := make([]protocol.Asset, 0, len(g.Members))
		for _, id := range g.Members {
			if a, ok := assetByID[id]; ok {
				members = append(members, a)
				grouped[id] = true
			}
		}
		if len(members) == 0 {
			continue
		}
		// Preserve the original gallery batch order inside each burst group.
		slices.SortStableFunc(members, func(a, b protocol.Asset) int {
			return cmp.Compare(batchIndex[a.ID], batchIndex[b.ID])
		})
		repID := g.RepresentativeID
		foundRep := false
		for _, a := range members {
			if a.ID == repID {
				foundRep = true
				break
			}
		}
		if !foundRep {
			repID = members[0].ID
		}
		indexedUnits = append(indexedUnits, indexedUnit{
			index: batchIndex[members[0].ID],
			unit:  burstWorkUnit{repID: repID, members: members, burst: len(members) > 1},
		})
	}
	for idx, a := range batch {
		if grouped[a.ID] {
			continue
		}
		indexedUnits = append(indexedUnits, indexedUnit{
			index: idx,
			unit:  burstWorkUnit{members: []protocol.Asset{a}},
		})
	}
	slices.SortStableFunc(indexedUnits, func(a, b indexedUnit) int {
		return cmp.Compare(a.index, b.index)
	})
	units := make([]burstWorkUnit, 0, len(indexedUnits))
	for _, iu := range indexedUnits {
		units = append(units, iu.unit)
	}
	return units
}

func (r *Runner) propagateBurstSkip(ctx context.Context, h *runHandle, task *protocol.ScreeningTask, asset protocol.Asset, rep *protocol.Decision) evalOutcome {
	dbCtx := context.WithoutCancel(ctx)
	saveRS := h.currentRule()
	score := 0
	if rep.MatchScore != nil {
		score = *rep.MatchScore
	}
	scores := make(map[string]float64, len(rep.Scores))
	for k, v := range rep.Scores {
		scores[k] = v
	}
	d := &protocol.Decision{
		AssetID: asset.ID, SourceID: task.SourceID, RuleSetID: saveRS.ID,
		RuleSignature: saveRS.Signature, AssetFingerprint: asset.Fingerprint,
		Status: protocol.StatusFiltered, MatchScore: &score, ReasonTag: "BURST-SKIP",
		Scores: scores, LatencyMs: 0, OutputTokens: 0,
	}
	saved, skipped, err := r.saveEvalDecision(dbCtx, asset, saveRS, d)
	if err != nil {
		return evalOutcome{isError: true, errMsg: err.Error()}
	}
	if skipped {
		return evalOutcome{decision: saved}
	}
	return evalOutcome{decision: saved}
}

func (r *Runner) processBurstUnit(ctx context.Context, h *runHandle, task *protocol.ScreeningTask, source *protocol.Source, engine decision.Engine, cfg protocol.Settings, unit burstWorkUnit, width, frameCount int, record func(evalOutcome, protocol.Asset)) {
	if len(unit.members) == 0 {
		return
	}
	rep := unit.members[0]
	var siblings []protocol.Asset
	if unit.burst {
		for _, a := range unit.members {
			if a.ID == unit.repID {
				rep = a
				continue
			}
			siblings = append(siblings, a)
		}
		var ordered []protocol.Asset
		ordered = append(ordered, rep)
		ordered = append(ordered, siblings...)
		siblings = ordered[1:]
	}
	o := r.evalOne(ctx, h, task, source, engine, cfg, rep, width, frameCount)
	record(o, rep)
	if ctx.Err() != nil || !unit.burst {
		return
	}
	rule := h.currentRule()
	threshold := rule.RejectThreshold - 10
	if threshold < 0 {
		threshold = 0
	}
	highConfidenceReject := o.decision != nil && !o.isError &&
		o.decision.Status == protocol.StatusFiltered && o.decision.MatchScore != nil &&
		*o.decision.MatchScore <= threshold
	if highConfidenceReject {
		for _, a := range siblings {
			if ctx.Err() != nil {
				return
			}
			record(r.propagateBurstSkip(ctx, h, task, a, o.decision), a)
		}
		return
	}
	for _, a := range siblings {
		if ctx.Err() != nil {
			return
		}
		record(r.evalOne(ctx, h, task, source, engine, cfg, a, width, frameCount), a)
	}
}

func (r *Runner) run(ctx context.Context, h *runHandle, task *protocol.ScreeningTask, source *protocol.Source, cfg protocol.Settings) {
	var stateMu sync.Mutex
	engine := r.factory()(cfg)
	h.ruleMu.RLock()
	scope := task.Scope
	h.ruleMu.RUnlock()
	// Resuming a partially completed task must not recompute completed assets,
	// even if the original scope requested a forced re-evaluation.
	if task.DoneCount > 0 {
		scope.Force = false
	}
	concurrency := scope.Concurrency
	if concurrency <= 0 {
		concurrency = cfg.Concurrency
	}
	if concurrency <= 0 {
		concurrency = 2
	}
	if concurrency > 16 {
		concurrency = 16
	}
	width := scope.MaxWidth
	if width <= 0 {
		width = cfg.MaxWidth
	}
	if width <= 0 {
		width = 256
	}
	if width < 128 {
		width = 128
	}
	if width > 1280 {
		width = 1280
	}
	frameCount := scope.FrameCount
	if frameCount <= 0 {
		frameCount = cfg.FrameCount
	}
	if frameCount <= 0 {
		frameCount = 2
	}
	if frameCount < 1 {
		frameCount = 1
	}
	if frameCount > 6 {
		frameCount = 6
	}

	initialRS := h.currentRule()
	var pendingIDs []int64
	var pendingCount int
	var runErr error
	pendingIDs, pendingErr := r.Store.ListPendingAssetIDsForTask(context.Background(), task.SourceID, initialRS.Signature, scope)
	if pendingErr != nil {
		runErr = pendingErr
	} else {
		pendingCount = len(pendingIDs)
		stateMu.Lock()
		task.TotalCount = task.DoneCount + pendingCount
		stateMu.Unlock()
	}
	var visionEmbeddings map[int64]store.VisionEmbedding
	if cfg.BurstSkipEnabled {
		if embs, err := r.Store.ListVisionEmbeddings(context.Background(), task.SourceID); err == nil && len(embs) > 0 {
			visionEmbeddings = make(map[int64]store.VisionEmbedding, len(embs))
			for _, e := range embs {
				visionEmbeddings[e.AssetID] = e
			}
		}
	}

	record := func(o evalOutcome, a protocol.Asset) {
		if o.canceled {
			return
		}
		stateMu.Lock()
		task.DoneCount++
		if o.isError {
			task.ErrorCount++
			if o.errMsg != "" {
				task.LastError = o.errMsg
			}
		}
		task.TotalOutputTokens = 0
		// Incremental average over all processed items.
		totalLat := task.AvgLatencyMs*float64(task.DoneCount-1) + float64(o.latency)
		if task.DoneCount > 0 {
			task.AvgLatencyMs = totalLat / float64(task.DoneCount)
		}
		if task.TotalCount < task.DoneCount {
			task.TotalCount = task.DoneCount
		}
		_ = r.Store.UpdateTaskProgress(context.Background(), task.ID, protocol.TaskStatusRunning, task.DoneCount, task.ErrorCount, task.TotalOutputTokens, task.AvgLatencyMs, task.LastError)
		h.ruleMu.RLock()
		cp := *task
		h.ruleMu.RUnlock()
		stateMu.Unlock()
		r.publish(protocol.SSEEvent{Type: "task.progress", TaskID: task.ID, SourceID: task.SourceID, AssetID: a.ID, Task: &cp})
		if o.decision != nil {
			r.publish(protocol.SSEEvent{Type: "decision.updated", TaskID: task.ID, SourceID: task.SourceID, AssetID: o.decision.AssetID, Decision: o.decision})
		}
	}

	// Optional SigLIP 2 semantic coarse recall: rank pending assets by cosine
	// similarity to Brief, skip clearly irrelevant indexed assets as
	// SEMANTIC-SKIP, and evaluate the remaining candidates. Both skipped and
	// evaluated lists are restored to the original gallery order before any
	// decision or D1 call so live SSE/review progress sweeps top-to-bottom.
	evalIDs := append([]int64(nil), pendingIDs...)
	semanticEnabled := cfg.SemanticRecallEnabled
	if scope.SemanticRecall != nil {
		semanticEnabled = *scope.SemanticRecall
	}
	minRecallAssets := r.coarseRecallMinAssets()
	planRS := h.currentRule()
	if runErr == nil && semanticEnabled && r.Embedder != nil && r.Embedder.Available() &&
		strings.TrimSpace(planRS.Brief) != "" && len(scope.AssetIDs) == 0 &&
		pendingCount >= minRecallAssets && ctx.Err() == nil {
		if briefVecs, info, err := r.Embedder.EmbedTexts(ctx, []string{planRS.Brief}); err == nil && len(briefVecs) > 0 && len(briefVecs[0]) > 0 {
			modelID := strings.TrimSpace(info.ModelID)
			if modelID == "" {
				modelID = r.Embedder.ModelID()
			}
			if modelID == "" {
				modelID = embed.DefaultModelID
			}
			if embeddings, err := r.Store.ListSourceEmbeddings(ctx, task.SourceID, modelID); err == nil {
				vecByAsset := make(map[int64][]float32, len(embeddings))
				for _, e := range embeddings {
					vec := vision.DecodeFloat32s(e.Vector)
					if len(vec) > 0 {
						vecByAsset[e.AssetID] = vec
					}
				}
				orderedEvaluate, skippedLowSim := embed.PartitionCoarseRecall(
					briefVecs[0], pendingIDs, vecByAsset, cfg.SemanticRecallPercent, minRecallAssets,
				)
				skippedByID := make(map[int64]embed.SkippedCandidate, len(skippedLowSim))
				for _, sk := range skippedLowSim {
					skippedByID[sk.AssetID] = sk
				}
				orderedSet := make(map[int64]bool, len(orderedEvaluate))
				for _, id := range orderedEvaluate {
					orderedSet[id] = true
				}
				// Restore both result lists to the original pendingIDs order
				// (which follows the gallery sort).
				skippedInOrder := make([]embed.SkippedCandidate, 0, len(skippedLowSim))
				evalInOrder := make([]int64, 0, len(orderedEvaluate))
				for _, id := range pendingIDs {
					if sk, ok := skippedByID[id]; ok {
						skippedInOrder = append(skippedInOrder, sk)
						continue
					}
					if orderedSet[id] {
						evalInOrder = append(evalInOrder, id)
					}
				}
				for start := 0; start < len(skippedInOrder); start += 100 {
					if ctx.Err() != nil {
						break
					}
					end := start + 100
					if end > len(skippedInOrder) {
						end = len(skippedInOrder)
					}
					chunk := skippedInOrder[start:end]
					skippedIDs := make([]int64, 0, len(chunk))
					for _, sk := range chunk {
						skippedIDs = append(skippedIDs, sk.AssetID)
					}
					assetsMap, mapErr := r.Store.GetAssetsByIDs(ctx, skippedIDs)
					if mapErr != nil {
						if ctx.Err() == nil {
							runErr = mapErr
						}
						break
					}
					for _, sk := range chunk {
						if ctx.Err() != nil {
							break
						}
						asset, ok := assetsMap[sk.AssetID]
						if !ok {
							continue
						}
						prob := embed.SigLIPProbability(sk.Similarity, info.LogitScale, info.LogitBias)
						probPct := prob * 100
						// round to 1 decimal for scores.semantic_prob
						roundedProb := math.Round(probPct*10) / 10
						saveRS := h.currentRule()
						rejectCap := saveRS.RejectThreshold - 1
						if rejectCap < 0 {
							rejectCap = 0
						}
						score := int(math.Round(probPct))
						if score > rejectCap {
							score = rejectCap
						}
						if score < 0 {
							score = 0
						}
						d := &protocol.Decision{
							AssetID: sk.AssetID, SourceID: task.SourceID, RuleSetID: saveRS.ID,
							RuleSignature: saveRS.Signature, AssetFingerprint: asset.Fingerprint,
							Status: protocol.StatusFiltered, MatchScore: &score, ReasonTag: "SEMANTIC-SKIP",
							Scores: map[string]float64{"semantic_prob": roundedProb}, LatencyMs: 0, OutputTokens: 0,
						}
						saved, _, err := r.saveEvalDecision(context.WithoutCancel(ctx), asset, saveRS, d)
						if err != nil {
							record(evalOutcome{isError: true, errMsg: err.Error()}, asset)
						} else {
							record(evalOutcome{decision: saved}, asset)
						}
					}
				}
				if ctx.Err() == nil && runErr == nil {
					evalIDs = evalInOrder
				}
			}
		}
	}

	processUnits := func(units []burstWorkUnit, batchLen int) {
		wc := concurrency
		if wc > len(units) {
			wc = len(units)
		}
		if wc <= 0 {
			return
		}
		ch := make(chan burstWorkUnit)
		var wg sync.WaitGroup
		for i := 0; i < wc; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for unit := range ch {
					if ctx.Err() != nil {
						continue
					}
					r.processBurstUnit(ctx, h, task, source, engine, cfg, unit, width, frameCount, record)
				}
			}()
		}
	feed:
		for _, unit := range units {
			select {
			case <-ctx.Done():
				break feed
			case ch <- unit:
			}
		}
		close(ch)
		wg.Wait()
		_ = batchLen
	}

	if runErr == nil {
		for start := 0; start < len(evalIDs); start += 100 {
			if ctx.Err() != nil {
				break
			}
			end := start + 100
			if end > len(evalIDs) {
				end = len(evalIDs)
			}
			chunkIDs := evalIDs[start:end]
			assetsMap, err := r.Store.GetAssetsByIDs(ctx, chunkIDs)
			if err != nil {
				if ctx.Err() == nil {
					runErr = err
				}
				break
			}
			batch := make([]protocol.Asset, 0, len(chunkIDs))
			for _, id := range chunkIDs {
				if a, ok := assetsMap[id]; ok {
					batch = append(batch, a)
				}
			}
			if len(batch) == 0 {
				continue
			}
			units := burstUnitsForBatch(batch, visionEmbeddings)
			processUnits(units, len(batch))
			if ctx.Err() != nil {
				break
			}
		}
	}

	stateMu.Lock()
	stop := h.stopReason()
	now := protocol.NowISO()
	var status string
	switch {
	case stop == protocol.TaskStatusCancelled:
		status = protocol.TaskStatusCancelled
		task.FinishedAt = &now
	case stop == protocol.TaskStatusPaused || ctx.Err() != nil:
		status = protocol.TaskStatusPaused
		task.FinishedAt = nil
	case runErr != nil:
		status = protocol.TaskStatusFailed
		task.LastError = runErr.Error()
		task.FinishedAt = &now
	default:
		if task.TotalCount < task.DoneCount {
			task.TotalCount = task.DoneCount
		}
		status = protocol.TaskStatusDone
		task.FinishedAt = &now
	}
	task.Status = status

	h.ruleMu.Lock()
	finalRS := cloneRuleSet(h.rule)
	oldSigs := append([]string(nil), h.oldSigs...)
	h.oldSigs = nil
	task.RuleSetID = finalRS.ID
	task.RuleSignature = finalRS.Signature
	snap := cloneRuleSet(finalRS)
	task.Scope.RuleSnapshot = &snap
	for _, oldSig := range oldSigs {
		if oldSig != "" && oldSig != finalRS.Signature {
			_ = r.Store.RerouteByRuleSet(context.Background(), oldSig, finalRS)
		}
	}
	_ = r.Store.UpdateTask(context.Background(), task)
	cp := *task
	h.ruleMu.Unlock()
	stateMu.Unlock()

	r.publish(protocol.SSEEvent{Type: "task.status", TaskID: task.ID, SourceID: task.SourceID, Task: &cp})
	r.notifyTaskFinished(cp)
	if r.OnTaskFinished != nil && task.SourceID != "" {
		r.OnTaskFinished(task.SourceID)
	}
	r.release(task.ID, h)
	h.cancel()
	close(h.done)
}

func (r *Runner) notifyTaskFinished(task protocol.ScreeningTask) {
	if r.Notify == nil {
		return
	}
	if task.Status != protocol.TaskStatusDone && task.Status != protocol.TaskStatusFailed {
		return
	}
	notifyFn := r.Notify
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		n, ok := BuildTaskNotification(ctx, r.Store, task)
		if !ok {
			return
		}
		_ = notifyFn(ctx, n)
	}()
}

func downsampleFrames(frames []string, n int) []string {
	if n <= 0 || len(frames) <= n {
		return frames
	}
	if n == 1 {
		return []string{frames[len(frames)/2]}
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		idx := int(math.Round(float64(i) * float64(len(frames)-1) / float64(n-1)))
		if idx < 0 {
			idx = 0
		}
		if idx >= len(frames) {
			idx = len(frames) - 1
		}
		out = append(out, frames[idx])
	}
	return out
}

func (r *Runner) saveEvalDecision(ctx context.Context, asset protocol.Asset, saveRS protocol.RuleSet, d *protocol.Decision) (*protocol.Decision, bool, error) {
	existing, err := r.Store.GetDecision(ctx, asset.ID, saveRS.Signature)
	if err == nil && existing != nil && existing.ManualOverride {
		return existing, true, nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, false, err
	}
	if err := r.Store.UpsertDecision(ctx, d); err != nil {
		return nil, false, err
	}
	return d, false, nil
}

// DryRunItemResult is one ephemeral rule-preview evaluation result. Dry-run
// results are never written to decisions or broadcast over SSE.
type DryRunItemResult struct {
	AssetID          int64              `json:"asset_id"`
	Filename         string             `json:"filename"`
	MediaType        string             `json:"media_type"`
	PreviewKey       string             `json:"preview_key,omitempty"`
	PreviewStatus    string             `json:"preview_status"`
	PreviewScore     *int               `json:"preview_score"`
	PreviewReasonTag string             `json:"preview_reason_tag"`
	Scores           map[string]float64 `json:"scores"`
	LatencyMs        int                `json:"latency_ms"`
	ErrorMsg         string             `json:"error_msg,omitempty"`
}

// prepareFrames loads and downsamples preview frames for evaluation without
// touching the database or emitting SSE events. It is shared by evalOne and
// EvaluateDryRun.
func (r *Runner) prepareFrames(ctx context.Context, source *protocol.Source, asset protocol.Asset, width, frameCount int) (key string, frames []string, rawCount int, dur float64, err error) {
	if source == nil {
		return "", nil, 0, 0, errors.New("source unavailable")
	}
	if r.Previewer == nil {
		return "", nil, 0, 0, errors.New("previewer unavailable")
	}
	if source.Kind == protocol.SourceKindLocal {
		diskWidth := width
		if diskWidth < 512 {
			diskWidth = 512
		}
		key, fs, dur, err := r.Previewer.Frames(ctx, asset.AbsPath, diskWidth, frameCount)
		if err != nil {
			return key, nil, 0, dur, err
		}
		if len(fs) == 0 {
			return key, nil, 0, dur, errors.New("no preview frames")
		}
		return key, r.downscaleFramesForModel(fs, width), len(fs), dur, nil
	}
	if strings.TrimSpace(asset.PreviewKey) == "" {
		return "", nil, 0, 0, errors.New("preview key missing")
	}
	fs, err := r.Previewer.ReadFrames(asset.PreviewKey)
	if err != nil {
		return "", nil, 0, 0, err
	}
	if len(fs) == 0 {
		return "", nil, 0, 0, errors.New("no preview frames")
	}
	rawCount = len(fs)
	if len(fs) > frameCount {
		fs = downsampleFrames(fs, frameCount)
	}
	return "", r.downscaleFramesForModel(fs, width), rawCount, 0, nil
}

func resolveDryRunFrames(cfg protocol.Settings) (int, int) {
	width := cfg.MaxWidth
	if width <= 0 {
		width = 256
	}
	if width < 128 {
		width = 128
	}
	if width > 1280 {
		width = 1280
	}
	frameCount := cfg.FrameCount
	if frameCount <= 0 {
		frameCount = 2
	}
	if frameCount < 1 {
		frameCount = 1
	}
	if frameCount > 6 {
		frameCount = 6
	}
	return width, frameCount
}

func (r *Runner) dryRunOne(ctx context.Context, source *protocol.Source, rs protocol.RuleSet, engine decision.Engine, asset protocol.Asset, width, frameCount int) DryRunItemResult {
	res := DryRunItemResult{
		AssetID: asset.ID, Filename: asset.Filename, MediaType: asset.MediaType,
		PreviewKey: asset.PreviewKey, PreviewStatus: protocol.StatusPending,
		Scores: map[string]float64{},
	}
	if ctx.Err() != nil {
		res.PreviewStatus = protocol.StatusError
		res.ErrorMsg = "试跑已取消"
		return res
	}
	start := time.Now()
	_, frames, _, _, frameErr := r.prepareFrames(ctx, source, asset, width, frameCount)
	if frameErr != nil {
		res.LatencyMs = int(time.Since(start) / time.Millisecond)
		if ctx.Err() != nil {
			res.ErrorMsg = "试跑已取消"
		} else {
			res.ErrorMsg = frameErr.Error()
		}
		res.PreviewStatus = protocol.StatusError
		return res
	}
	scores, _, _, lat, err := engine.Evaluate(ctx, asset, rs, frames)
	if err != nil {
		if lat == 0 {
			lat = int(time.Since(start) / time.Millisecond)
		}
		res.LatencyMs = lat
		res.PreviewStatus = protocol.StatusError
		if ctx.Err() != nil {
			res.ErrorMsg = "试跑已取消"
		} else {
			res.ErrorMsg = err.Error()
		}
		return res
	}
	if lat == 0 {
		lat = int(time.Since(start) / time.Millisecond)
	}
	status, score, reason := decision.ApplyRoutingRule(rs, scores)
	res.PreviewStatus = status
	sc := score
	res.PreviewScore = &sc
	res.PreviewReasonTag = reason
	res.Scores = scores
	res.LatencyMs = lat
	if ctx.Err() != nil {
		res.PreviewStatus = protocol.StatusError
		res.PreviewScore = nil
		res.PreviewReasonTag = ""
		res.ErrorMsg = "试跑已取消"
	}
	return res
}

// EvaluateDryRun evaluates the given assets against a candidate rule without
// any persistent side effects: no decisions are written, no task or rule is
// modified and no SSE events are published. Results keep the input order.
func (r *Runner) EvaluateDryRun(ctx context.Context, source *protocol.Source, rs protocol.RuleSet, assets []protocol.Asset, cfg protocol.Settings) []DryRunItemResult {
	results := make([]DryRunItemResult, len(assets))
	for i, a := range assets {
		results[i] = DryRunItemResult{
			AssetID: a.ID, Filename: a.Filename, MediaType: a.MediaType,
			PreviewKey: a.PreviewKey, PreviewStatus: protocol.StatusPending,
			Scores: map[string]float64{},
		}
	}
	if len(assets) == 0 {
		return results
	}
	if ctx == nil {
		ctx = context.Background()
	}
	width, frameCount := resolveDryRunFrames(cfg)
	engine := r.factory()(cfg)
	concurrency := cfg.Concurrency
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > 2 {
		concurrency = 2
	}
	if concurrency > len(assets) {
		concurrency = len(assets)
	}
	workCh := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range workCh {
				results[idx] = r.dryRunOne(ctx, source, rs, engine, assets[idx], width, frameCount)
			}
		}()
	}
feed:
	for i := range assets {
		if ctx.Err() != nil {
			break feed
		}
		select {
		case <-ctx.Done():
			break feed
		case workCh <- i:
		}
	}
	close(workCh)
	wg.Wait()
	if ctx.Err() != nil {
		for i := range results {
			if results[i].PreviewStatus == protocol.StatusPending {
				results[i].PreviewStatus = protocol.StatusError
				results[i].ErrorMsg = "试跑已取消"
				results[i].PreviewScore = nil
				results[i].PreviewReasonTag = ""
			}
		}
	}
	return results
}

func (r *Runner) evalOne(ctx context.Context, h *runHandle, task *protocol.ScreeningTask, source *protocol.Source, engine decision.Engine, cfg protocol.Settings, asset protocol.Asset, width, frameCount int) evalOutcome {
	if ctx.Err() != nil {
		return evalOutcome{canceled: true}
	}
	r.publish(protocol.SSEEvent{
		Type:     "asset.evaluating",
		TaskID:   task.ID,
		SourceID: task.SourceID,
		AssetID:  asset.ID,
	})
	start := time.Now()
	dbCtx := context.WithoutCancel(ctx)
	evalRS := h.currentRule()
	var frames []string
	var frameErr error
	if source.Kind == protocol.SourceKindLocal {
		key, fs, rawCount, dur, err := r.prepareFrames(ctx, source, asset, width, frameCount)
		if err != nil {
			frameErr = err
		} else {
			frames = fs
			if r.Store != nil {
				_ = r.Store.UpdatePreview(dbCtx, asset.ID, key, rawCount)
				if dur > 0 {
					_ = r.Store.UpdateAssetDuration(dbCtx, asset.ID, dur)
				}
			}
		}
	} else {
		_, fs, _, _, err := r.prepareFrames(ctx, source, asset, width, frameCount)
		if err != nil {
			frameErr = err
		} else {
			frames = fs
		}
	}
	if frameErr != nil {
		if ctx.Err() != nil {
			return evalOutcome{canceled: true}
		}
		lat := int(time.Since(start) / time.Millisecond)
		saveRS := h.currentRule()
		d := &protocol.Decision{
			AssetID: asset.ID, SourceID: task.SourceID, RuleSetID: saveRS.ID,
			RuleSignature: saveRS.Signature, AssetFingerprint: asset.Fingerprint,
			Status: protocol.StatusError, ErrorMsg: frameErr.Error(), Scores: map[string]float64{}, LatencyMs: lat,
		}
		saved, skipped, err := r.saveEvalDecision(dbCtx, asset, saveRS, d)
		if err != nil {
			return evalOutcome{latency: lat, isError: true, errMsg: err.Error()}
		}
		if skipped {
			return evalOutcome{decision: saved, latency: lat}
		}
		return evalOutcome{decision: saved, latency: lat, isError: true, errMsg: frameErr.Error()}
	}

	scores, raw, _, lat, err := engine.Evaluate(ctx, asset, evalRS, frames)
	if err != nil {
		if ctx.Err() != nil {
			return evalOutcome{canceled: true}
		}
		if lat == 0 {
			lat = int(time.Since(start) / time.Millisecond)
		}
		saveRS := h.currentRule()
		d := &protocol.Decision{
			AssetID: asset.ID, SourceID: task.SourceID, RuleSetID: saveRS.ID,
			RuleSignature: saveRS.Signature, AssetFingerprint: asset.Fingerprint,
			Status: protocol.StatusError, ErrorMsg: err.Error(), Scores: map[string]float64{}, RawResponse: raw, LatencyMs: lat, OutputTokens: 0,
		}
		saved, skipped, saveErr := r.saveEvalDecision(dbCtx, asset, saveRS, d)
		if saveErr != nil {
			return evalOutcome{latency: lat, isError: true, errMsg: saveErr.Error()}
		}
		if skipped {
			return evalOutcome{decision: saved, latency: lat, tokens: 0}
		}
		return evalOutcome{decision: saved, latency: lat, tokens: 0, isError: true, errMsg: err.Error()}
	}
	saveRS := h.currentRule()
	status, score, reason := decision.ApplyRoutingRule(saveRS, scores)
	d := &protocol.Decision{
		AssetID: asset.ID, SourceID: task.SourceID, RuleSetID: saveRS.ID,
		RuleSignature: saveRS.Signature, AssetFingerprint: asset.Fingerprint,
		Status: status, MatchScore: &score, ReasonTag: reason, Scores: scores,
		RawResponse: raw, LatencyMs: lat, OutputTokens: 0,
	}
	saved, skipped, e := r.saveEvalDecision(dbCtx, asset, saveRS, d)
	if e != nil {
		return evalOutcome{latency: lat, tokens: 0, isError: true, errMsg: e.Error()}
	}
	if skipped {
		return evalOutcome{decision: saved, latency: lat, tokens: 0}
	}
	return evalOutcome{decision: saved, latency: lat, tokens: 0}
}
