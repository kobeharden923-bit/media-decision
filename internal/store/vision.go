package store

import (
	"context"
	"database/sql"
	"errors"
	"media-decision/internal/protocol"
	"strings"
)

// UpsertAssetVision inserts or replaces Vision-derived metadata for an asset.
// rawFeatureVec is the raw little-endian float32 embedding bytes (may be nil).
func (s *Store) UpsertAssetVision(ctx context.Context, feat protocol.AssetVision, rawFeatureVec []byte) error {
	if feat.AssetID <= 0 {
		return ErrInvalidArgument
	}
	if feat.SourceID == "" || feat.AssetFingerprint == "" {
		asset, err := s.GetAsset(ctx, feat.AssetID)
		if err != nil {
			return err
		}
		if feat.SourceID == "" {
			feat.SourceID = asset.SourceID
		}
		if feat.AssetFingerprint == "" {
			feat.AssetFingerprint = asset.Fingerprint
		}
	}
	if feat.UpdatedAt == "" {
		feat.UpdatedAt = protocol.NowISO()
	}
	_, err := s.writeDB.ExecContext(ctx, `INSERT INTO asset_vision_features
		(asset_id,source_id,asset_fingerprint,person_count,face_count,max_face_area,sharpness,brightness,ocr_text,feature_dim,feature_vec,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(asset_id) DO UPDATE SET
			source_id=excluded.source_id, asset_fingerprint=excluded.asset_fingerprint,
			person_count=excluded.person_count, face_count=excluded.face_count,
			max_face_area=excluded.max_face_area, sharpness=excluded.sharpness,
			brightness=excluded.brightness, ocr_text=excluded.ocr_text,
			feature_dim=excluded.feature_dim, feature_vec=excluded.feature_vec,
			updated_at=excluded.updated_at`,
		feat.AssetID, feat.SourceID, feat.AssetFingerprint, feat.PersonCount, feat.FaceCount,
		feat.MaxFaceArea, feat.Sharpness, feat.Brightness, feat.OCRText, feat.FeatureDim,
		rawFeatureVec, feat.UpdatedAt)
	return err
}

// GetAssetVision returns stored Vision metadata for one asset.
func (s *Store) GetAssetVision(ctx context.Context, assetID int64) (*protocol.AssetVision, error) {
	var v protocol.AssetVision
	var dim int
	var vec []byte
	err := s.readDB.QueryRowContext(ctx, `SELECT asset_id, source_id, asset_fingerprint,
		person_count, face_count, max_face_area, sharpness, brightness, ocr_text,
		feature_dim, COALESCE(feature_vec, X''), updated_at
		FROM asset_vision_features WHERE asset_id=?`, assetID).Scan(
		&v.AssetID, &v.SourceID, &v.AssetFingerprint, &v.PersonCount, &v.FaceCount,
		&v.MaxFaceArea, &v.Sharpness, &v.Brightness, &v.OCRText, &dim, &vec, &v.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	v.FeatureDim = dim
	v.HasEmbedding = dim > 0 && len(vec) > 0
	return &v, nil
}

// ListUnindexedVisionAssets returns active assets with a preview whose Vision
// feature row is missing or stale relative to the current asset fingerprint.
func (s *Store) ListUnindexedVisionAssets(ctx context.Context, sourceID string, limit int) ([]protocol.Asset, error) {
	if limit <= 0 {
		limit = 32
	}
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+assetCols+` FROM assets a
		LEFT JOIN asset_vision_features vf ON vf.asset_id=a.id AND vf.asset_fingerprint=a.fingerprint
		WHERE a.source_id=? AND a.state='active' AND COALESCE(a.preview_key,'')<>''
		  AND (vf.asset_id IS NULL OR vf.asset_fingerprint<>a.fingerprint)
		ORDER BY a.taken_at ASC, a.id ASC LIMIT ?`, sourceID, limit)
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

// GetVisionStats returns aggregate local Vision index counts for a source.
func (s *Store) GetVisionStats(ctx context.Context, sourceID string) (protocol.VisionStatus, error) {
	var st protocol.VisionStatus
	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM assets WHERE source_id=? AND state='active'`, sourceID).Scan(&st.Total); err != nil {
		return st, err
	}
	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM assets a
		JOIN asset_vision_features vf ON vf.asset_id=a.id AND vf.asset_fingerprint=a.fingerprint
		WHERE a.source_id=? AND a.state='active'`, sourceID).Scan(&st.Indexed); err != nil {
		return st, err
	}
	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM assets a
		JOIN asset_vision_features vf ON vf.asset_id=a.id AND vf.asset_fingerprint=a.fingerprint
		WHERE a.source_id=? AND a.state='active' AND (vf.person_count>=1 OR vf.face_count>=1)`, sourceID).Scan(&st.WithPeople); err != nil {
		return st, err
	}
	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM assets a
		JOIN asset_vision_features vf ON vf.asset_id=a.id AND vf.asset_fingerprint=a.fingerprint
		WHERE a.source_id=? AND a.state='active' AND LENGTH(TRIM(COALESCE(vf.ocr_text,'')))>0`, sourceID).Scan(&st.WithText); err != nil {
		return st, err
	}
	return st, nil
}

// VisionEmbedding is the minimal Vision feature row used by similarity rescue
// and burst clustering.
type VisionEmbedding struct {
	AssetID     int64
	TakenAt     int64
	FeatureDim  int
	FeatureVec  []byte
	PersonCount int
	OCRText     string
	Sharpness   float64
	FaceCount   int
	MaxFaceArea float64
}

// ListVisionEmbeddings returns active assets with a matching stored embedding.
func (s *Store) ListVisionEmbeddings(ctx context.Context, sourceID string) ([]VisionEmbedding, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT a.id, a.taken_at, vf.feature_dim, vf.feature_vec,
		vf.person_count, vf.ocr_text, vf.sharpness, vf.face_count, vf.max_face_area
		FROM assets a JOIN asset_vision_features vf ON vf.asset_id=a.id AND vf.asset_fingerprint=a.fingerprint
		WHERE a.source_id=? AND a.state='active' AND vf.feature_dim>0 AND LENGTH(COALESCE(vf.feature_vec,X''))>0
		ORDER BY a.taken_at ASC, a.id ASC`, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []VisionEmbedding{}
	for rows.Next() {
		var e VisionEmbedding
		var vec []byte
		if err := rows.Scan(&e.AssetID, &e.TakenAt, &e.FeatureDim, &vec, &e.PersonCount, &e.OCRText, &e.Sharpness, &e.FaceCount, &e.MaxFaceArea); err != nil {
			return nil, err
		}
		e.FeatureVec = append([]byte(nil), vec...)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListManualKeptAssetIDs returns active assets manually marked kept under sig.
func (s *Store) ListManualKeptAssetIDs(ctx context.Context, sourceID, sig string) ([]int64, error) {
	if strings.TrimSpace(sourceID) == "" || strings.TrimSpace(sig) == "" {
		return []int64{}, nil
	}
	rows, err := s.readDB.QueryContext(ctx, `SELECT a.id FROM assets a
		JOIN decisions d ON d.asset_id=a.id AND d.rule_signature=?
		WHERE a.source_id=? AND a.state='active' AND d.manual_override=1 AND d.status='kept'
		ORDER BY a.id ASC`, sig, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
