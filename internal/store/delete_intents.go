package store

import (
	"context"
	"database/sql"
	"errors"
	"media-decision/internal/protocol"
)

func scanIntent(sc interface{ Scan(...any) error }) (*protocol.DeleteIntent, error) {
	var d protocol.DeleteIntent
	var ms sql.NullInt64
	var resolved sql.NullString
	err := sc.Scan(&d.ID, &d.SourceID, &d.AssetID, &d.AssetKey, &d.Reason, &ms, &d.State, &d.ErrorMsg, &d.CreatedAt, &resolved, &d.Filename, &d.RelPath, &d.AbsPath, &d.Folder, &d.MediaType, &d.Size, &d.TakenAt, &d.Mtime, &d.Duration, &d.PreviewKey, &d.PreviewFrameCount)
	if err != nil {
		return nil, err
	}
	if ms.Valid {
		x := int(ms.Int64)
		d.MatchScore = &x
	}
	if resolved.Valid {
		d.ResolvedAt = &resolved.String
	}
	return &d, nil
}

const intentCols = `i.id,i.source_id,i.asset_id,i.asset_key,COALESCE(i.reason,''),i.match_score,i.state,COALESCE(i.error_msg,''),i.created_at,i.resolved_at,a.filename,a.rel_path,COALESCE(a.abs_path,''),a.folder,a.media_type,a.size,a.taken_at,a.mtime,a.duration,COALESCE(a.preview_key,''),COALESCE(a.preview_frame_count,0)`

func (s *Store) CreateDeleteIntent(ctx context.Context, d *protocol.DeleteIntent) error {
	_, e := s.writeDB.ExecContext(ctx, `INSERT INTO delete_intents(source_id,asset_id,asset_key,reason,match_score,state,error_msg,created_at) VALUES(?,?,?,?,?,'pending','',?) ON CONFLICT(source_id,asset_id) WHERE state='pending' DO UPDATE SET reason=excluded.reason,match_score=excluded.match_score`, d.SourceID, d.AssetID, d.AssetKey, d.Reason, d.MatchScore, protocol.NowISO())
	return e
}
func (s *Store) ListDeleteIntents(ctx context.Context, source, state string) ([]protocol.DeleteIntent, error) {
	if state == "" {
		state = protocol.IntentStatePending
	}
	rows, e := s.readDB.QueryContext(ctx, `SELECT `+intentCols+` FROM delete_intents i JOIN assets a ON a.id=i.asset_id WHERE i.source_id=? AND i.state=? ORDER BY i.created_at DESC`, source, state)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []protocol.DeleteIntent{}
	for rows.Next() {
		d, e := scanIntent(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}
func (s *Store) ResolveDeleteIntent(ctx context.Context, id int64, state, errMsg string) error {
	_, e := s.writeDB.ExecContext(ctx, `UPDATE delete_intents SET state=?,error_msg=?,resolved_at=? WHERE id=?`, state, errMsg, protocol.NowISO(), id)
	return e
}
func (s *Store) DeleteIntent(ctx context.Context, id int64) error {
	_, e := s.writeDB.ExecContext(ctx, `DELETE FROM delete_intents WHERE id=?`, id)
	return e
}
func (s *Store) AckDeleteIntents(ctx context.Context, source string, acks []protocol.DeleteIntentAck) error {
	tx, e := s.writeDB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	for _, a := range acks {
		state := a.Status
		if state != "confirmed_deleted" && state != "failed" {
			state = protocol.IntentStateFailed
		}
		var id int64
		if a.IntentID > 0 {
			id = a.IntentID
		} else {
			e = tx.QueryRowContext(ctx, `SELECT id FROM delete_intents WHERE source_id=? AND asset_key=? AND state='pending'`, source, a.AssetKey).Scan(&id)
			if e != nil {
				continue
			}
		}
		_, e = tx.ExecContext(ctx, `UPDATE delete_intents SET state=?,error_msg=?,resolved_at=? WHERE id=? AND source_id=?`, state, a.Error, stateNow(), id, source)
		if e != nil {
			return e
		}
		if state == protocol.IntentStateConfirmedDeleted {
			_, e = tx.ExecContext(ctx, `UPDATE assets SET state='deleted',updated_at=? WHERE id=(SELECT asset_id FROM delete_intents WHERE id=?)`, stateNow(), id)
			if e != nil {
				return e
			}
		}
	}
	return tx.Commit()
}
func stateNow() string { return protocol.NowISO() }

// CancelDeleteIntentAndResetDecision removes one pending delete intent and, when
// activeRuleSignature is non-empty, deletes only that asset's decision for the
// currently active rule signature so the asset returns to pending. Historical
// decisions under other rule signatures are preserved. Both changes happen in
// one write transaction.
func (s *Store) CancelDeleteIntentAndResetDecision(ctx context.Context, sourceID string, intentID int64, activeRuleSignature string) (int64, string, error) {
	tx, e := s.writeDB.BeginTx(ctx, nil)
	if e != nil {
		return 0, "", e
	}
	defer tx.Rollback()
	var assetID int64
	var assetKey, state string
	e = tx.QueryRowContext(ctx, `SELECT asset_id, asset_key, state FROM delete_intents WHERE id=? AND source_id=?`, intentID, sourceID).Scan(&assetID, &assetKey, &state)
	if errors.Is(e, sql.ErrNoRows) {
		return 0, "", ErrNotFound
	}
	if e != nil {
		return 0, "", e
	}
	if state != protocol.IntentStatePending {
		return 0, "", ErrConflict
	}
	if _, e = tx.ExecContext(ctx, `DELETE FROM delete_intents WHERE id=? AND source_id=?`, intentID, sourceID); e != nil {
		return 0, "", e
	}
	if activeRuleSignature != "" {
		if _, e = tx.ExecContext(ctx, `DELETE FROM decisions WHERE asset_id=? AND rule_signature=?`, assetID, activeRuleSignature); e != nil {
			return 0, "", e
		}
	}
	if e = tx.Commit(); e != nil {
		return 0, "", e
	}
	return assetID, assetKey, nil
}
