package store

import (
	"context"
	"database/sql"
	"errors"
	"media-decision/internal/protocol"
	"strings"
)

// AssetEmbedding is one stored image embedding vector for an asset/model.
type AssetEmbedding struct {
	AssetID          int64
	SourceID         string
	ModelID          string
	AssetFingerprint string
	Dim              int
	Vector           []byte
	UpdatedAt        string
}

// SourceEmbedding is the minimal embedding row used for in-memory ranking.
type SourceEmbedding struct {
	AssetID int64
	Dim     int
	Vector  []byte
	TakenAt int64
}

// UpsertAssetEmbeddings batch-upserts image embeddings in a single transaction.
func (s *Store) UpsertAssetEmbeddings(ctx context.Context, items []AssetEmbedding) error {
	if len(items) == 0 {
		return nil
	}
	for _, it := range items {
		if it.AssetID <= 0 || strings.TrimSpace(it.ModelID) == "" {
			return ErrInvalidArgument
		}
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := protocol.NowISO()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO asset_embeddings
		(asset_id, source_id, model_id, asset_fingerprint, dim, vector, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(asset_id, model_id) DO UPDATE SET
			source_id=excluded.source_id,
			asset_fingerprint=excluded.asset_fingerprint,
			dim=excluded.dim,
			vector=excluded.vector,
			updated_at=excluded.updated_at`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, it := range items {
		if strings.TrimSpace(it.ModelID) == "" || it.AssetID <= 0 {
			return ErrInvalidArgument
		}
		if it.SourceID == "" || it.AssetFingerprint == "" {
			var src, fp string
			err := tx.QueryRowContext(ctx, `SELECT source_id, fingerprint FROM assets WHERE id=?`, it.AssetID).Scan(&src, &fp)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if it.SourceID == "" {
				it.SourceID = src
			}
			if it.AssetFingerprint == "" {
				it.AssetFingerprint = fp
			}
		}
		dim := it.Dim
		if dim <= 0 && len(it.Vector) > 0 {
			dim = len(it.Vector) / 4
		}
		vec := it.Vector
		if vec == nil {
			vec = []byte{}
		}
		updated := it.UpdatedAt
		if updated == "" {
			updated = now
		}
		if _, err := stmt.ExecContext(ctx, it.AssetID, it.SourceID, it.ModelID, it.AssetFingerprint, dim, vec, updated); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListUnindexedEmbeddingAssets returns active assets with preview frames whose
// embedding row for modelID is missing or stale relative to asset fingerprint.
func (s *Store) ListUnindexedEmbeddingAssets(ctx context.Context, sourceID, modelID string, limit int) ([]protocol.Asset, error) {
	if limit <= 0 {
		limit = 32
	}
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+assetCols+` FROM assets a
		LEFT JOIN asset_embeddings ae ON ae.asset_id=a.id AND ae.model_id=? AND ae.asset_fingerprint=a.fingerprint
		WHERE a.source_id=? AND a.state='active' AND COALESCE(a.preview_key,'')<>''
		  AND ae.asset_id IS NULL
		ORDER BY a.taken_at ASC, a.id ASC LIMIT ?`, modelID, sourceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.Asset{}
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// GetEmbeddingStats counts active assets with previews and matching embeddings.
func (s *Store) GetEmbeddingStats(ctx context.Context, sourceID, modelID string) (protocol.EmbedStatus, error) {
	var st protocol.EmbedStatus
	st.ModelID = modelID
	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM assets
		WHERE source_id=? AND state='active' AND COALESCE(preview_key,'')<>''`, sourceID).Scan(&st.Total); err != nil {
		return st, err
	}
	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM assets a
		JOIN asset_embeddings ae ON ae.asset_id=a.id AND ae.asset_fingerprint=a.fingerprint AND ae.model_id=?
		WHERE a.source_id=? AND a.state='active' AND COALESCE(a.preview_key,'')<>''`, modelID, sourceID).Scan(&st.Indexed); err != nil {
		return st, err
	}
	return st, nil
}

// ListSourceEmbeddings returns active assets whose stored embedding matches the
// current asset fingerprint and model.
func (s *Store) ListSourceEmbeddings(ctx context.Context, sourceID, modelID string) ([]SourceEmbedding, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT a.id, ae.dim, ae.vector, a.taken_at
		FROM assets a
		JOIN asset_embeddings ae ON ae.asset_id=a.id AND ae.asset_fingerprint=a.fingerprint AND ae.model_id=?
		WHERE a.source_id=? AND a.state='active'
		ORDER BY a.taken_at ASC, a.id ASC`, modelID, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SourceEmbedding{}
	for rows.Next() {
		var e SourceEmbedding
		var vec []byte
		if err := rows.Scan(&e.AssetID, &e.Dim, &vec, &e.TakenAt); err != nil {
			return nil, err
		}
		e.Vector = append([]byte(nil), vec...)
		out = append(out, e)
	}
	return out, rows.Err()
}
