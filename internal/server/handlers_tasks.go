package server

import (
	"context"
	"fmt"
	"media-decision/internal/jobs"
	"media-decision/internal/protocol"
	"media-decision/internal/store"
	"net/http"
	"strings"
	"time"
)

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	source := strings.TrimSpace(r.URL.Query().Get("source_id"))
	list, err := s.Store.ListTasks(r.Context(), source)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if list == nil {
		list = []protocol.ScreeningTask{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SourceID      string             `json:"source_id"`
		RuleSetID     string             `json:"rule_set_id"`
		RuleSignature string             `json:"rule_signature"`
		Scope         protocol.TaskScope `json:"scope"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_json")
		return
	}
	if req.SourceID == "" {
		req.SourceID = req.Scope.SourceID
	}
	if req.SourceID == "" {
		writeError(w, http.StatusBadRequest, "source_id is required", "invalid_argument")
		return
	}
	if req.Scope.SourceID == "" {
		req.Scope.SourceID = req.SourceID
	}
	if _, err := s.Store.GetSource(r.Context(), req.SourceID); err != nil {
		writeStoreError(w, err)
		return
	}
	var rs *protocol.RuleSet
	var err error
	if req.RuleSetID == "" || req.RuleSetID == store.ActiveRuleSetID {
		rs, err = s.Store.GetActiveRule(r.Context())
	} else {
		rs, err = s.Store.GetRuleSet(r.Context(), req.RuleSetID)
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if req.RuleSignature != "" && req.RuleSignature != rs.Signature {
		writeError(w, http.StatusConflict, "规则签名与当前规则不一致，请重新应用当前筛选规则后重试", "rule_signature_mismatch")
		return
	}
	if cfg, err := s.Store.GetSettings(r.Context()); err == nil {
		if req.Scope.Concurrency <= 0 {
			req.Scope.Concurrency = cfg.Concurrency
		}
		if req.Scope.FrameCount <= 0 {
			req.Scope.FrameCount = cfg.FrameCount
		}
		if req.Scope.MaxWidth <= 0 {
			req.Scope.MaxWidth = cfg.MaxWidth
		}
	}
	if req.Scope.Concurrency < 1 {
		req.Scope.Concurrency = 1
	}
	if req.Scope.Concurrency > 16 {
		req.Scope.Concurrency = 16
	}
	if req.Scope.FrameCount < 1 {
		req.Scope.FrameCount = 1
	}
	if req.Scope.FrameCount > 6 {
		req.Scope.FrameCount = 6
	}
	if req.Scope.MaxWidth <= 0 {
		req.Scope.MaxWidth = 256
	}
	if req.Scope.MaxWidth < 128 {
		req.Scope.MaxWidth = 128
	}
	if req.Scope.MaxWidth > 1280 {
		req.Scope.MaxWidth = 1280
	}
	snap := *rs
	snap.Checks = append([]protocol.Check(nil), rs.Checks...)
	req.Scope.RuleSnapshot = &snap
	tk := &protocol.ScreeningTask{
		SourceID: req.SourceID, RuleSetID: rs.ID, RuleSignature: rs.Signature,
		Scope: req.Scope, Status: protocol.TaskStatusQueued,
	}
	if err := s.Store.CreateTask(r.Context(), tk); err != nil {
		writeStoreError(w, err)
		return
	}
	if s.Runner != nil {
		if err := s.Runner.Start(r.Context(), tk.ID); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error(), "task_start_failed")
			return
		}
	}
	if fresh, err := s.Store.GetTask(r.Context(), tk.ID); err == nil {
		tk = fresh
	}
	writeJSON(w, http.StatusCreated, tk)
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	tk, err := s.Store.GetTask(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tk)
}

func (s *Server) taskAction(w http.ResponseWriter, r *http.Request, action func(context.Context, string) error) {
	id := r.PathValue("id")
	if _, err := s.Store.GetTask(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	if s.Runner == nil {
		writeError(w, http.StatusInternalServerError, "runner unavailable", "internal_error")
		return
	}
	if err := action(r.Context(), id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), "task_action_failed")
		return
	}
	tk, err := s.Store.GetTask(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tk)
}

func (s *Server) handlePauseTask(w http.ResponseWriter, r *http.Request) {
	s.taskAction(w, r, s.Runner.Pause)
}
func (s *Server) handleResumeTask(w http.ResponseWriter, r *http.Request) {
	s.taskAction(w, r, s.Runner.Resume)
}
func (s *Server) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	s.taskAction(w, r, s.Runner.Cancel)
}

func writeSSE(w http.ResponseWriter, e protocol.SSEEvent) error {
	if e.TS == "" {
		e.TS = protocol.NowISO()
	}
	_, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Type, jobs.Encode(e))
	return err
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported", "internal_error")
		return
	}
	if s.Broker == nil {
		writeError(w, http.StatusInternalServerError, "broker unavailable", "internal_error")
		return
	}
	client := r.URL.Query().Get("client")
	sourceID := strings.TrimSpace(r.URL.Query().Get("source_id"))
	if client == "mobile" && sourceID != "" {
		s.registerMobileConn(sourceID)
		defer s.unregisterMobileConn(sourceID)
	}
	ch, unsubscribe := s.Broker.Subscribe()
	defer unsubscribe()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = writeSSE(w, protocol.SSEEvent{Type: "connected", TS: protocol.NowISO()})
	flusher.Flush()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e, ok := <-ch:
			if !ok {
				return
			}
			if writeSSE(w, e) != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			if writeSSE(w, protocol.SSEEvent{Type: "heartbeat", TS: protocol.NowISO()}) != nil {
				return
			}
			flusher.Flush()
		}
	}
}
