package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"media-decision/internal/protocol"
)

func scanTask(sc interface{ Scan(...any) error }) (*protocol.ScreeningTask, error) {
	var t protocol.ScreeningTask
	var scope string
	var st, fin sql.NullString
	var scopeRaw []byte
	err := sc.Scan(&t.ID, &t.SourceID, &t.RuleSetID, &t.RuleSignature, &scope, &t.Status, &t.TotalCount, &t.DoneCount, &t.ErrorCount, &t.TotalOutputTokens, &t.AvgLatencyMs, &t.LastError, &t.CreatedAt, &st, &fin, &t.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if scope != "" {
		scopeRaw = []byte(scope)
		_ = json.Unmarshal(scopeRaw, &t.Scope)
	}
	if st.Valid {
		t.StartedAt = &st.String
	}
	if fin.Valid {
		t.FinishedAt = &fin.String
	}
	return &t, nil
}

const taskCols = `id,source_id,rule_set_id,rule_signature,scope_json,status,total_count,done_count,error_count,total_output_tokens,avg_latency_ms,COALESCE(last_error,''),created_at,started_at,finished_at,updated_at`

func (s *Store) CreateTask(ctx context.Context, t *protocol.ScreeningTask) error {
	if t.ID == "" {
		t.ID = protocol.NewID()
	}
	b, e := json.Marshal(t.Scope)
	if e != nil {
		return e
	}
	if t.Status == "" {
		t.Status = protocol.TaskStatusQueued
	}
	t.CreatedAt = protocol.NowISO()
	t.UpdatedAt = t.CreatedAt
	_, e = s.writeDB.ExecContext(ctx, `INSERT INTO screening_tasks(id,source_id,rule_set_id,rule_signature,scope_json,status,total_count,done_count,error_count,total_output_tokens,avg_latency_ms,last_error,created_at,started_at,finished_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, t.ID, t.SourceID, t.RuleSetID, t.RuleSignature, string(b), t.Status, t.TotalCount, t.DoneCount, t.ErrorCount, t.TotalOutputTokens, t.AvgLatencyMs, t.LastError, t.CreatedAt, t.StartedAt, t.FinishedAt, t.UpdatedAt)
	return e
}
func (s *Store) GetTask(ctx context.Context, id string) (*protocol.ScreeningTask, error) {
	t, e := scanTask(s.readDB.QueryRowContext(ctx, `SELECT `+taskCols+` FROM screening_tasks WHERE id=?`, id))
	if e == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	return t, e
}
func (s *Store) ListTasks(ctx context.Context, source string) ([]protocol.ScreeningTask, error) {
	q := `SELECT ` + taskCols + ` FROM screening_tasks`
	var args []any
	if source != "" {
		q += ` WHERE source_id=?`
		args = append(args, source)
	}
	q += ` ORDER BY created_at DESC`
	rows, e := s.readDB.QueryContext(ctx, q, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []protocol.ScreeningTask{}
	for rows.Next() {
		t, e := scanTask(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}
func (s *Store) UpdateTask(ctx context.Context, t *protocol.ScreeningTask) error {
	b, e := json.Marshal(t.Scope)
	if e != nil {
		return e
	}
	t.UpdatedAt = protocol.NowISO()
	r, e := s.writeDB.ExecContext(ctx, `UPDATE screening_tasks SET rule_set_id=?,rule_signature=?,status=?,scope_json=?,total_count=?,done_count=?,error_count=?,total_output_tokens=?,avg_latency_ms=?,last_error=?,started_at=?,finished_at=?,updated_at=? WHERE id=?`, t.RuleSetID, t.RuleSignature, t.Status, string(b), t.TotalCount, t.DoneCount, t.ErrorCount, t.TotalOutputTokens, t.AvgLatencyMs, t.LastError, t.StartedAt, t.FinishedAt, t.UpdatedAt, t.ID)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SyncActiveTaskRouting updates active/paused/queued tasks matching oldSig so
// their persisted rule signature and frozen rule snapshot point at next. This
// keeps resuming paused/queued tasks writing decisions directly to the new
// active signature even when no live runHandle exists for them.
func (s *Store) SyncActiveTaskRouting(ctx context.Context, oldSig string, next protocol.RuleSet) error {
	if oldSig == "" || oldSig == next.Signature {
		return nil
	}
	tx, e := s.writeDB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	rows, e := tx.QueryContext(ctx, `SELECT id, scope_json FROM screening_tasks WHERE rule_signature=? AND status IN ('running','paused','queued')`, oldSig)
	if e != nil {
		return e
	}
	type taskScopeRow struct {
		id    string
		scope protocol.TaskScope
	}
	rowsToUpdate := make([]taskScopeRow, 0)
	for rows.Next() {
		var id, scopeJSON string
		if e := rows.Scan(&id, &scopeJSON); e != nil {
			rows.Close()
			return e
		}
		var scope protocol.TaskScope
		if scopeJSON != "" {
			if e := json.Unmarshal([]byte(scopeJSON), &scope); e != nil {
				rows.Close()
				return e
			}
		}
		rowsToUpdate = append(rowsToUpdate, taskScopeRow{id: id, scope: scope})
	}
	if e := rows.Err(); e != nil {
		rows.Close()
		return e
	}
	rows.Close()
	now := protocol.NowISO()
	for _, item := range rowsToUpdate {
		snap := next
		snap.Checks = append([]protocol.Check(nil), next.Checks...)
		if next.Routing != nil {
			r := *next.Routing
			if next.Routing.Calibration != nil {
				cal := *next.Routing.Calibration
				if next.Routing.Calibration.Weights != nil {
					cal.Weights = make(map[string]float64, len(next.Routing.Calibration.Weights))
					for k, v := range next.Routing.Calibration.Weights {
						cal.Weights[k] = v
					}
				}
				if next.Routing.Calibration.RelaxedExcludes != nil {
					cal.RelaxedExcludes = append([]string(nil), next.Routing.Calibration.RelaxedExcludes...)
				}
				r.Calibration = &cal
			}
			snap.Routing = &r
		}
		item.scope.RuleSnapshot = &snap
		if item.scope.RuleSetID == "" {
			item.scope.RuleSetID = next.ID
		}
		scopeJSON, e := json.Marshal(item.scope)
		if e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `UPDATE screening_tasks SET rule_set_id=?,rule_signature=?,scope_json=?,updated_at=? WHERE id=?`, next.ID, next.Signature, string(scopeJSON), now, item.id); e != nil {
			return e
		}
	}
	return tx.Commit()
}

func (s *Store) RecoverRunningTasks(ctx context.Context) error {
	_, e := s.writeDB.ExecContext(ctx, `UPDATE screening_tasks SET status='paused',updated_at=? WHERE status IN ('running','queued')`, protocol.NowISO())
	return e
}
func (s *Store) UpdateTaskProgress(ctx context.Context, id, status string, done, errs, tokens int, latency float64, lastErr string) error {
	_, e := s.writeDB.ExecContext(ctx, `UPDATE screening_tasks SET status=?,done_count=?,error_count=?,total_output_tokens=?,avg_latency_ms=?,last_error=?,updated_at=? WHERE id=?`, status, done, errs, tokens, latency, lastErr, protocol.NowISO(), id)
	return e
}
