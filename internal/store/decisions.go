package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"media-decision/internal/decision"
	"media-decision/internal/protocol"
)

func scanDecision(sc interface{ Scan(...any) error }) (*protocol.Decision, error) {
	var d protocol.Decision
	var scores, raw string
	var mo int
	var ms sql.NullInt64
	err := sc.Scan(&d.ID, &d.AssetID, &d.SourceID, &d.RuleSetID, &d.RuleSignature, &d.AssetFingerprint, &d.Status, &ms, &d.ReasonTag, &scores, &raw, &d.LatencyMs, &d.OutputTokens, &mo, &d.ErrorMsg, &d.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if ms.Valid {
		x := int(ms.Int64)
		d.MatchScore = &x
	}
	_ = json.Unmarshal([]byte(scores), &d.Scores)
	if raw != "" {
		d.RawResponse = json.RawMessage(raw)
	}
	d.ManualOverride = mo != 0
	return &d, nil
}

const decisionCols = `id,asset_id,source_id,rule_set_id,rule_signature,asset_fingerprint,status,match_score,COALESCE(reason_tag,''),scores_json,COALESCE(raw_response_json,''),latency_ms,output_tokens,manual_override,COALESCE(error_msg,''),updated_at`

func (s *Store) UpsertDecision(ctx context.Context, d *protocol.Decision) error {
	if d.Scores == nil {
		d.Scores = map[string]float64{}
	}
	scores, _ := json.Marshal(d.Scores)
	d.UpdatedAt = protocol.NowISO()
	raw := string(d.RawResponse)
	_, e := s.writeDB.ExecContext(ctx, `INSERT INTO decisions(asset_id,source_id,rule_set_id,rule_signature,asset_fingerprint,status,match_score,reason_tag,scores_json,raw_response_json,latency_ms,output_tokens,manual_override,error_msg,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(asset_id,rule_signature) DO UPDATE SET asset_fingerprint=excluded.asset_fingerprint,status=excluded.status,match_score=excluded.match_score,reason_tag=excluded.reason_tag,scores_json=excluded.scores_json,raw_response_json=excluded.raw_response_json,latency_ms=excluded.latency_ms,output_tokens=excluded.output_tokens,manual_override=excluded.manual_override,error_msg=excluded.error_msg,updated_at=excluded.updated_at`, d.AssetID, d.SourceID, d.RuleSetID, d.RuleSignature, d.AssetFingerprint, d.Status, d.MatchScore, d.ReasonTag, string(scores), raw, d.LatencyMs, d.OutputTokens, boolInt(d.ManualOverride), d.ErrorMsg, d.UpdatedAt)
	return e
}
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
func (s *Store) GetDecision(ctx context.Context, assetID int64, sig string) (*protocol.Decision, error) {
	d, e := scanDecision(s.readDB.QueryRowContext(ctx, `SELECT `+decisionCols+` FROM decisions WHERE asset_id=? AND rule_signature=?`, assetID, sig))
	if e == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	return d, e
}
func (s *Store) OverrideDecision(ctx context.Context, assetID int64, sourceID, ruleSetID, sig, fingerprint, status, reason string) error {
	now := protocol.NowISO()
	_, e := s.writeDB.ExecContext(ctx, `INSERT INTO decisions(asset_id,source_id,rule_set_id,rule_signature,asset_fingerprint,status,reason_tag,scores_json,manual_override,updated_at) VALUES(?,?,?,?,?,?,?,'{}',1,?) ON CONFLICT(asset_id,rule_signature) DO UPDATE SET status=excluded.status,reason_tag=excluded.reason_tag,manual_override=1,asset_fingerprint=excluded.asset_fingerprint,updated_at=excluded.updated_at`, assetID, sourceID, ruleSetID, sig, fingerprint, status, reason, now)
	return e
}

// BatchOverrideDecisions applies a manual override to multiple assets in one
// write transaction. Duplicate/non-positive IDs are ignored; missing assets are
// skipped. Existing AI scores/match_score/raw_response_json are preserved on
// conflict by the UPSERT update clause. It returns the updated asset IDs and the
// common source ID when all updated assets belong to the same source.
func (s *Store) BatchOverrideDecisions(ctx context.Context, assetIDs []int64, ruleSetID, sig, status, reason string) ([]int64, string, error) {
	seen := make(map[int64]bool, len(assetIDs))
	ids := make([]int64, 0, len(assetIDs))
	for _, id := range assetIDs {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	updated := make([]int64, 0, len(ids))
	if len(ids) == 0 {
		return updated, "", nil
	}
	tx, e := s.writeDB.BeginTx(ctx, nil)
	if e != nil {
		return nil, "", e
	}
	defer tx.Rollback()
	stmt, e := tx.PrepareContext(ctx, `INSERT INTO decisions(asset_id,source_id,rule_set_id,rule_signature,asset_fingerprint,status,reason_tag,scores_json,manual_override,updated_at) VALUES(?,?,?,?,?,?,?,'{}',1,?) ON CONFLICT(asset_id,rule_signature) DO UPDATE SET status=excluded.status,reason_tag=excluded.reason_tag,manual_override=1,asset_fingerprint=excluded.asset_fingerprint,updated_at=excluded.updated_at`)
	if e != nil {
		return nil, "", e
	}
	defer stmt.Close()
	now := protocol.NowISO()
	commonSource := ""
	for _, id := range ids {
		var sourceID, fingerprint string
		e = tx.QueryRowContext(ctx, `SELECT source_id, fingerprint FROM assets WHERE id=?`, id).Scan(&sourceID, &fingerprint)
		if e == sql.ErrNoRows {
			continue
		}
		if e != nil {
			return nil, "", e
		}
		if _, e = stmt.ExecContext(ctx, id, sourceID, ruleSetID, sig, fingerprint, status, reason, now); e != nil {
			return nil, "", e
		}
		if len(updated) == 0 {
			commonSource = sourceID
		} else if sourceID != commonSource {
			commonSource = ""
		}
		updated = append(updated, id)
	}
	if e = tx.Commit(); e != nil {
		return nil, "", e
	}
	return updated, commonSource, nil
}
func (s *Store) RerouteByRuleSet(ctx context.Context, oldSig string, rs protocol.RuleSet) error {
	if oldSig == "" {
		oldSig = rs.Signature
	}
	rows, e := s.readDB.QueryContext(ctx, `SELECT `+decisionCols+` FROM decisions WHERE rule_signature=?`, oldSig)
	if e != nil {
		return e
	}
	defer rows.Close()
	all := []*protocol.Decision{}
	for rows.Next() {
		d, e := scanDecision(rows)
		if e != nil {
			return e
		}
		all = append(all, d)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	rows.Close()
	tx, e := s.writeDB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	now := protocol.NowISO()
	for _, d := range all {
		if oldSig != rs.Signature {
			// If the target signature already has a manual override for this
			// asset, preserve it untouched and drop the redundant old row.
			var targetManualID int64
			findErr := tx.QueryRowContext(ctx, `SELECT id FROM decisions WHERE asset_id=? AND rule_signature=? AND manual_override=1 AND id<>? LIMIT 1`, d.AssetID, rs.Signature, d.ID).Scan(&targetManualID)
			if findErr == nil {
				if _, e = tx.ExecContext(ctx, `DELETE FROM decisions WHERE id=?`, d.ID); e != nil {
					return e
				}
				continue
			}
			if !errors.Is(findErr, sql.ErrNoRows) {
				return findErr
			}
			// Drop any stale non-manual row already holding the target
			// signature so the UPDATE below cannot hit UNIQUE(asset_id, rule_signature).
			if _, e = tx.ExecContext(ctx, `DELETE FROM decisions WHERE asset_id=? AND rule_signature=? AND id<>?`, d.AssetID, rs.Signature, d.ID); e != nil {
				return e
			}
		}
		if d.ManualOverride {
			// Preserve the manual status but move the decision onto the new
			// rule signature so queries against the updated rule set see it.
			_, e = tx.ExecContext(ctx, `UPDATE decisions SET rule_set_id=?,rule_signature=?,updated_at=? WHERE id=?`, rs.ID, rs.Signature, now, d.ID)
			if e != nil {
				return e
			}
			continue
		}
		if d.Status == protocol.StatusError || len(d.Scores) == 0 {
			// Preserve error decisions as errors instead of routing empty
			// scores into a misleading filtered status.
			_, e = tx.ExecContext(ctx, `UPDATE decisions SET status='error',rule_set_id=?,rule_signature=?,updated_at=? WHERE id=?`, rs.ID, rs.Signature, now, d.ID)
			if e != nil {
				return e
			}
			continue
		}
		status, score, reason := decision.ApplyRoutingRule(rs, d.Scores)
		_, e = tx.ExecContext(ctx, `UPDATE decisions SET status=?,match_score=?,reason_tag=?,rule_set_id=?,rule_signature=?,updated_at=? WHERE id=?`, status, score, reason, rs.ID, rs.Signature, now, d.ID)
		if e != nil {
			return e
		}
	}
	return tx.Commit()
}

// ListDecisionsBySourceAndSignature returns all decisions for one source and
// rule signature, ordered deterministically by asset id.
func (s *Store) ListDecisionsBySourceAndSignature(ctx context.Context, sourceID, sig string) ([]protocol.Decision, error) {
	rows, e := s.readDB.QueryContext(ctx, `SELECT `+decisionCols+` FROM decisions WHERE source_id=? AND rule_signature=? ORDER BY asset_id ASC, id ASC`, sourceID, sig)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []protocol.Decision{}
	for rows.Next() {
		d, e := scanDecision(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}
