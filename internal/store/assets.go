package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"media-decision/internal/protocol"
	"regexp"
	"strings"
	"time"
)

var validCheckName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,63}$`)

func (s *Store) UpsertAsset(ctx context.Context, source string, in protocol.AssetInput) (int64, error) {
	if source == "" || in.AssetKey == "" || in.RelPath == "" {
		return 0, fmt.Errorf("%w: source and asset_key/rel_path required", ErrInvalidArgument)
	}
	now := protocol.NowISO()
	fp := in.Fingerprint
	if fp == "" {
		fp = protocol.Fingerprint(in.Size, in.Mtime)
	}
	folder := in.Folder
	if folder == "" {
		folder = protocol.FolderOf(in.RelPath)
	}
	_, e := s.writeDB.ExecContext(ctx, `INSERT INTO assets(source_id,asset_key,abs_path,rel_path,filename,folder,media_type,size,mtime,taken_at,width,height,duration,fingerprint,quick_hash,sha1_hash,preview_key,preview_frame_count,state,seen_generation,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(source_id,asset_key) DO UPDATE SET abs_path=excluded.abs_path,rel_path=excluded.rel_path,filename=excluded.filename,folder=excluded.folder,media_type=excluded.media_type,size=excluded.size,mtime=excluded.mtime,taken_at=excluded.taken_at,width=excluded.width,height=excluded.height,duration=excluded.duration,fingerprint=excluded.fingerprint,state=excluded.state,seen_generation=excluded.seen_generation,updated_at=excluded.updated_at`, source, in.AssetKey, in.AbsPath, in.RelPath, in.Filename, folder, in.MediaType, in.Size, in.Mtime, in.TakenAt, in.Width, in.Height, in.Duration, fp, in.QuickHash, in.SHA1Hash, in.PreviewKey, in.PreviewFrameCount, protocol.AssetStateActive, in.SeenGeneration, now, now)
	if e != nil {
		return 0, e
	}
	var id int64
	e = s.writeDB.QueryRowContext(ctx, `SELECT id FROM assets WHERE source_id=? AND asset_key=?`, source, in.AssetKey).Scan(&id)
	return id, e
}

// UpsertedAssetMeta is the lightweight row identity/preview metadata returned
// by UpsertAssetsBatch.
type UpsertedAssetMeta struct {
	ID                int64
	PreviewKey        string
	PreviewFrameCount int
}

// UpsertAssetsBatch upserts many assets for one source in a single SQLite
// write transaction. On conflict, preview_key/preview_frame_count are left
// untouched and the existing stored values are returned, matching UpsertAsset.
func (s *Store) UpsertAssetsBatch(ctx context.Context, source string, inputs []protocol.AssetInput) ([]UpsertedAssetMeta, error) {
	out := make([]UpsertedAssetMeta, 0, len(inputs))
	if len(inputs) == 0 {
		return out, nil
	}
	for _, in := range inputs {
		if source == "" || in.AssetKey == "" || in.RelPath == "" {
			return nil, fmt.Errorf("%w: source and asset_key/rel_path required", ErrInvalidArgument)
		}
	}
	tx, e := s.writeDB.BeginTx(ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	stmt, e := tx.PrepareContext(ctx, `INSERT INTO assets(source_id,asset_key,abs_path,rel_path,filename,folder,media_type,size,mtime,taken_at,width,height,duration,fingerprint,quick_hash,sha1_hash,preview_key,preview_frame_count,state,seen_generation,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(source_id,asset_key) DO UPDATE SET abs_path=excluded.abs_path,rel_path=excluded.rel_path,filename=excluded.filename,folder=excluded.folder,media_type=excluded.media_type,size=excluded.size,mtime=excluded.mtime,taken_at=excluded.taken_at,width=excluded.width,height=excluded.height,duration=excluded.duration,fingerprint=excluded.fingerprint,state=excluded.state,seen_generation=excluded.seen_generation,updated_at=excluded.updated_at RETURNING id, COALESCE(preview_key,''), COALESCE(preview_frame_count,0)`)
	if e != nil {
		return nil, e
	}
	defer stmt.Close()
	now := protocol.NowISO()
	for _, in := range inputs {
		fp := in.Fingerprint
		if fp == "" {
			fp = protocol.Fingerprint(in.Size, in.Mtime)
		}
		folder := in.Folder
		if folder == "" {
			folder = protocol.FolderOf(in.RelPath)
		}
		var meta UpsertedAssetMeta
		if e := stmt.QueryRowContext(ctx, source, in.AssetKey, in.AbsPath, in.RelPath, in.Filename, folder, in.MediaType, in.Size, in.Mtime, in.TakenAt, in.Width, in.Height, in.Duration, fp, in.QuickHash, in.SHA1Hash, in.PreviewKey, in.PreviewFrameCount, protocol.AssetStateActive, in.SeenGeneration, now, now).Scan(&meta.ID, &meta.PreviewKey, &meta.PreviewFrameCount); e != nil {
			return nil, e
		}
		out = append(out, meta)
	}
	if e := tx.Commit(); e != nil {
		return nil, e
	}
	return out, nil
}

const assetCols = `a.id,a.source_id,a.asset_key,COALESCE(a.abs_path,''),a.rel_path,a.filename,a.folder,a.media_type,a.size,a.mtime,a.taken_at,COALESCE(a.width,0),COALESCE(a.height,0),COALESCE(a.duration,0),a.fingerprint,COALESCE(a.quick_hash,''),COALESCE(a.sha1_hash,''),COALESCE(a.preview_key,''),COALESCE(a.preview_frame_count,0),a.state,a.seen_generation,COALESCE(a.created_at,''),COALESCE(a.updated_at,'')`

func scanAsset(sc interface{ Scan(...any) error }) (*protocol.Asset, error) {
	var a protocol.Asset
	var st, cr, up sql.NullString
	e := sc.Scan(&a.ID, &a.SourceID, &a.AssetKey, &a.AbsPath, &a.RelPath, &a.Filename, &a.Folder, &a.MediaType, &a.Size, &a.Mtime, &a.TakenAt, &a.Width, &a.Height, &a.Duration, &a.Fingerprint, &a.QuickHash, &a.SHA1Hash, &a.PreviewKey, &a.PreviewFrameCount, &st, &a.SeenGeneration, &cr, &up)
	a.State = st.String
	a.CreatedAt = cr.String
	a.UpdatedAt = up.String
	return &a, e
}
func (s *Store) GetAsset(ctx context.Context, id int64) (*protocol.Asset, error) {
	a, e := scanAsset(s.readDB.QueryRowContext(ctx, `SELECT `+assetCols+` FROM assets a WHERE a.id=?`, id))
	if e == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	return a, e
}

// assetOrderBy returns the shared ORDER BY clause used by both the gallery
// ListAssets query and task pending ordering so screening follows the visible
// gallery order.
func assetOrderBy(sort string) string {
	switch sort {
	case "score_desc":
		return "COALESCE(d.match_score,-1) DESC,a.id DESC"
	case "score_asc":
		return "COALESCE(d.match_score,-1) ASC,a.id ASC"
	case "taken_asc":
		return "a.taken_at ASC,a.id ASC"
	case "size_desc", "size":
		return "a.size DESC,a.id DESC"
	case "name_asc", "filename":
		return "a.filename ASC,a.id ASC"
	case "status":
		return "COALESCE(d.status,'pending') ASC,a.id DESC"
	default:
		return "a.taken_at DESC,a.id DESC"
	}
}
func (s *Store) ListAssets(ctx context.Context, q protocol.AssetQuery) (protocol.AssetPage, error) {
	if q.Page < 1 {
		q.Page = 1
	}
	if q.PageSize < 1 {
		q.PageSize = 50
	}
	if q.PageSize > 500 {
		q.PageSize = 500
	}
	where := []string{"a.source_id=?", "a.state=?"}
	baseArgs := []any{q.SourceID, protocol.AssetStateActive}
	if q.State != "" && q.State != "all" {
		where[1] = "a.state=?"
		baseArgs[1] = q.State
	}
	if q.Folder != "" {
		where = append(where, "a.folder=?")
		baseArgs = append(baseArgs, q.Folder)
	}
	if q.MediaType != "" {
		where = append(where, "a.media_type=?")
		baseArgs = append(baseArgs, q.MediaType)
	}
	if q.TakenAfter > 0 {
		where = append(where, "a.taken_at>=?")
		baseArgs = append(baseArgs, q.TakenAfter)
	}
	if q.TakenBefore > 0 {
		where = append(where, "a.taken_at<=?")
		baseArgs = append(baseArgs, q.TakenBefore)
	}
	if q.SinceDays > 0 {
		where = append(where, "a.taken_at>=?")
		baseArgs = append(baseArgs, time.Now().Add(-time.Duration(q.SinceDays)*24*time.Hour).Unix())
	}
	if q.Query != "" {
		where = append(where, "(a.filename LIKE ? OR a.rel_path LIKE ? OR COALESCE(d.reason_tag,'') LIKE ? OR COALESCE(vf.ocr_text,'') LIKE ?)")
		x := "%" + q.Query + "%"
		baseArgs = append(baseArgs, x, x, x, x)
	}
	switch strings.ToLower(strings.TrimSpace(q.VisionFilter)) {
	case "has_people":
		where = append(where, "(COALESCE(vf.person_count,0)>=1 OR COALESCE(vf.face_count,0)>=1)")
	case "multi_people":
		where = append(where, "(COALESCE(vf.person_count,0)>=2 OR COALESCE(vf.face_count,0)>=2)")
	case "no_people":
		where = append(where, "(vf.asset_id IS NOT NULL AND COALESCE(vf.person_count,0)=0 AND COALESCE(vf.face_count,0)=0)")
	case "has_text":
		where = append(where, "LENGTH(TRIM(COALESCE(vf.ocr_text,'')))>0")
	}
	if q.CheckName != "" && !validCheckName.MatchString(q.CheckName) {
		return protocol.AssetPage{}, ErrInvalidCheckName
	}
	if q.CheckMin != nil {
		where = append(where, "CAST(json_extract(d.scores_json, ?) AS REAL)>=?")
		baseArgs = append(baseArgs, "$."+q.CheckName, *q.CheckMin)
	}
	if q.CheckMax != nil {
		where = append(where, "CAST(json_extract(d.scores_json, ?) AS REAL)<=?")
		baseArgs = append(baseArgs, "$."+q.CheckName, *q.CheckMax)
	}
	join := " LEFT JOIN decisions d ON d.asset_id=a.id AND d.rule_signature=?"
	visionJoin := " LEFT JOIN asset_vision_features vf ON vf.asset_id=a.id AND vf.asset_fingerprint=a.fingerprint"
	args := append([]any{q.RuleSignature}, baseArgs...)
	if q.RuleSignature == "" {
		join = ""
		args = baseArgs
	}
	statusWhere := append([]string{}, where...)
	if q.Status != "" && q.Status != "all" {
		statusWhere = append(statusWhere, "COALESCE(d.status,'pending')=?")
		args = append(args, q.Status)
	}
	from := " FROM assets a" + join + visionJoin + " WHERE " + strings.Join(statusWhere, " AND ")
	var total int
	if e := s.readDB.QueryRowContext(ctx, "SELECT COUNT(*)"+from, args...).Scan(&total); e != nil {
		return protocol.AssetPage{}, e
	}
	order := assetOrderBy(q.Sort)
	off := (q.Page - 1) * q.PageSize
	sel := "SELECT " + assetCols + ",COALESCE(d.status,'pending'),d.match_score,COALESCE(d.reason_tag,''),COALESCE(d.scores_json,'{}'),COALESCE(d.manual_override,0),COALESCE(d.latency_ms,0),COALESCE(d.output_tokens,0),COALESCE(d.error_msg,''),COALESCE(d.id,0)" + from + " ORDER BY " + order + " LIMIT ? OFFSET ?"
	rows, e := s.readDB.QueryContext(ctx, sel, append(args, q.PageSize, off)...)
	if e != nil {
		return protocol.AssetPage{}, e
	}
	defer rows.Close()
	out := protocol.AssetPage{Items: []protocol.Asset{}, Total: total, Page: q.Page, PageSize: q.PageSize}
	for rows.Next() {
		var a protocol.Asset
		var e error
		var st, reason, scores, errm string
		var mo, lat, tok, did int
		var ms sql.NullInt64
		if e = rows.Scan(&a.ID, &a.SourceID, &a.AssetKey, &a.AbsPath, &a.RelPath, &a.Filename, &a.Folder, &a.MediaType, &a.Size, &a.Mtime, &a.TakenAt, &a.Width, &a.Height, &a.Duration, &a.Fingerprint, &a.QuickHash, &a.SHA1Hash, &a.PreviewKey, &a.PreviewFrameCount, &a.State, &a.SeenGeneration, &a.CreatedAt, &a.UpdatedAt, &st, &ms, &reason, &scores, &mo, &lat, &tok, &errm, &did); e != nil {
			return out, e
		}
		a.Status = st
		a.ReasonTag = reason
		a.ManualOverride = mo != 0
		a.LatencyMs = lat
		a.OutputTokens = tok
		a.ErrorMsg = errm
		a.DecisionID = int64(did)
		_ = json.Unmarshal([]byte(scores), &a.Scores)
		if ms.Valid {
			x := int(ms.Int64)
			a.MatchScore = &x
		}
		out.Items = append(out.Items, a)
	}
	/* joined fields are loaded in the same query */
	for i := range out.Items { /* no-op retained for compatibility */
		_ = i
	}
	for i := range out.Items {
		if out.Items[i].Status != "" {
			continue
		}
		var st, reason, scores, errm string
		var mo, id, lat, tok int
		var ms sql.NullInt64
		e = s.readDB.QueryRowContext(ctx, `SELECT COALESCE(status,'pending'),match_score,COALESCE(reason_tag,''),COALESCE(scores_json,'{}'),COALESCE(manual_override,0),COALESCE(latency_ms,0),COALESCE(output_tokens,0),COALESCE(error_msg,''),id FROM decisions WHERE asset_id=? AND rule_signature=?`, out.Items[i].ID, q.RuleSignature).Scan(&st, &ms, &reason, &scores, &mo, &lat, &tok, &errm, &id)
		if e == nil {
			out.Items[i].Status = st
			out.Items[i].ReasonTag = reason
			out.Items[i].ManualOverride = mo != 0
			out.Items[i].LatencyMs = lat
			out.Items[i].OutputTokens = tok
			out.Items[i].ErrorMsg = errm
			out.Items[i].DecisionID = int64(id)
			_ = json.Unmarshal([]byte(scores), &out.Items[i].Scores)
			if ms.Valid {
				x := int(ms.Int64)
				out.Items[i].MatchScore = &x
			}
		} else {
			out.Items[i].Status = protocol.StatusPending
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if counts, err := s.AssetCounts(ctx, q.SourceID, q.RuleSignature); err == nil {
		out.Counts = counts
	}
	return out, nil
}
func (s *Store) MarkMissing(ctx context.Context, source string, generation int64) (int64, error) {
	r, e := s.writeDB.ExecContext(ctx, `UPDATE assets SET state='missing',updated_at=? WHERE source_id=? AND state='active' AND seen_generation<?`, protocol.NowISO(), source, generation)
	if e != nil {
		return 0, e
	}
	n, _ := r.RowsAffected()
	return n, nil
}
func (s *Store) UpdatePreview(ctx context.Context, id int64, key string, count int) error {
	_, e := s.writeDB.ExecContext(ctx, `UPDATE assets SET preview_key=?,preview_frame_count=?,updated_at=? WHERE id=?`, key, count, protocol.NowISO(), id)
	return e
}
func (s *Store) UpdateHashes(ctx context.Context, id int64, q, h string) error {
	_, e := s.writeDB.ExecContext(ctx, `UPDATE assets SET quick_hash=CASE WHEN ?='' THEN quick_hash ELSE ? END,sha1_hash=CASE WHEN ?='' THEN sha1_hash ELSE ? END,updated_at=? WHERE id=?`, q, q, h, h, protocol.NowISO(), id)
	return e
}
func (s *Store) AssetCounts(ctx context.Context, source, sig string) (protocol.AssetCounts, error) {
	var c protocol.AssetCounts
	if e := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM assets WHERE source_id=? AND state='active'`, source).Scan(&c.All); e != nil {
		return protocol.AssetCounts{}, e
	}
	e := error(nil)
	rows, e := s.readDB.QueryContext(ctx, `SELECT COALESCE(d.status,'pending'),COUNT(*) FROM assets a LEFT JOIN decisions d ON d.asset_id=a.id AND d.rule_signature=? WHERE a.source_id=? AND a.state='active' GROUP BY COALESCE(d.status,'pending')`, sig, source)
	if e != nil {
		return c, e
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var n int
		rows.Scan(&st, &n)
		switch st {
		case "kept":
			c.Kept = n
		case "review":
			c.Review = n
		case "filtered":
			c.Filtered = n
		case "error":
			c.Error = n
		default:
			c.Pending += n
		}
	}
	return c, rows.Err()
}
func (s *Store) ListFolders(ctx context.Context, source string) ([]string, error) {
	rows, e := s.readDB.QueryContext(ctx, `SELECT DISTINCT folder FROM assets WHERE source_id=? AND state='active' ORDER BY folder`, source)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	o := []string{}
	for rows.Next() {
		var x string
		rows.Scan(&x)
		o = append(o, x)
	}
	return o, rows.Err()
}
func (s *Store) UpdateAssetState(ctx context.Context, id int64, state string) error {
	_, e := s.writeDB.ExecContext(ctx, `UPDATE assets SET state=?,updated_at=? WHERE id=?`, state, protocol.NowISO(), id)
	return e
}
func (s *Store) UpdateAssetDuration(ctx context.Context, id int64, d float64) error {
	_, e := s.writeDB.ExecContext(ctx, `UPDATE assets SET duration=?,updated_at=? WHERE id=?`, d, protocol.NowISO(), id)
	return e
}
func pendingAssetsFrom(source, sig string, scope protocol.TaskScope) (string, string, []any) {
	from := ` FROM assets a LEFT JOIN decisions d ON d.asset_id=a.id AND d.rule_signature=?
		LEFT JOIN asset_vision_features vf ON vf.asset_id=a.id AND vf.asset_fingerprint=a.fingerprint`
	args := []any{sig}
	where := []string{`a.source_id=?`, `a.state='active'`}
	args = append(args, source)
	if scope.Folder != "" {
		where = append(where, `a.folder=?`)
		args = append(args, scope.Folder)
	}
	if scope.MediaType != "" {
		where = append(where, `a.media_type=?`)
		args = append(args, scope.MediaType)
	}
	if scope.TakenAfter > 0 {
		where = append(where, `a.taken_at>=?`)
		args = append(args, scope.TakenAfter)
	}
	if scope.TakenBefore > 0 {
		where = append(where, `a.taken_at<=?`)
		args = append(args, scope.TakenBefore)
	}
	if scope.SinceDays > 0 {
		where = append(where, `a.taken_at>=?`)
		args = append(args, time.Now().Add(-time.Duration(scope.SinceDays)*24*time.Hour).Unix())
	}
	if scope.Query != "" {
		where = append(where, `(a.filename LIKE ? OR a.rel_path LIKE ? OR COALESCE(vf.ocr_text,'') LIKE ?)`)
		x := "%" + scope.Query + "%"
		args = append(args, x, x, x)
	}
	switch strings.ToLower(strings.TrimSpace(scope.VisionFilter)) {
	case "has_people":
		where = append(where, `(COALESCE(vf.person_count,0)>=1 OR COALESCE(vf.face_count,0)>=1)`)
	case "multi_people":
		where = append(where, `(COALESCE(vf.person_count,0)>=2 OR COALESCE(vf.face_count,0)>=2)`)
	case "no_people":
		where = append(where, `(vf.asset_id IS NOT NULL AND COALESCE(vf.person_count,0)=0 AND COALESCE(vf.face_count,0)=0)`)
	case "has_text":
		where = append(where, `LENGTH(TRIM(COALESCE(vf.ocr_text,'')))>0`)
	}
	if len(scope.AssetIDs) > 0 {
		ph := make([]string, len(scope.AssetIDs))
		for i, id := range scope.AssetIDs {
			ph[i] = "?"
			args = append(args, id)
		}
		where = append(where, `a.id IN (`+strings.Join(ph, ",")+`)`)
	}
	if !scope.Force {
		where = append(where, `(d.id IS NULL OR d.asset_fingerprint<>a.fingerprint OR d.status='error')`)
	}
	return from, strings.Join(where, " AND "), args
}

func (s *Store) ListPendingAssetsForTask(ctx context.Context, source, sig string, scope protocol.TaskScope, limit int, after int64) ([]protocol.Asset, error) {
	if limit < 1 {
		limit = 100
	}
	from, where, args := pendingAssetsFrom(source, sig, scope)
	q := `SELECT ` + assetCols + from + ` WHERE ` + where + ` AND a.id>? ORDER BY a.id LIMIT ?`
	rows, e := s.readDB.QueryContext(ctx, q, append(args, after, limit)...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	o := []protocol.Asset{}
	for rows.Next() {
		a, e := scanAsset(rows)
		if e != nil {
			return nil, e
		}
		o = append(o, *a)
	}
	return o, rows.Err()
}

// ListPendingAssetIDsForTask returns all pending asset IDs ordered by the
// shared gallery sort rule. It snapshots pending IDs once so streaming
// evaluations (Force=false) cannot shift OFFSET pages or skip items.
func (s *Store) ListPendingAssetIDsForTask(ctx context.Context, source, sig string, scope protocol.TaskScope) ([]int64, error) {
	from, where, args := pendingAssetsFrom(source, sig, scope)
	q := `SELECT a.id` + from + ` WHERE ` + where + ` ORDER BY ` + assetOrderBy(scope.Sort)
	rows, e := s.readDB.QueryContext(ctx, q, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if e := rows.Scan(&id); e != nil {
			return nil, e
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// CountPendingAssetsForTask counts assets matching the task scope that would be
// returned by ListPendingAssetsForTask (without pagination).
func (s *Store) CountPendingAssetsForTask(ctx context.Context, source, sig string, scope protocol.TaskScope) (int, error) {
	from, where, args := pendingAssetsFrom(source, sig, scope)
	var n int
	e := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*)`+from+` WHERE `+where, args...).Scan(&n)
	return n, e
}

// GetAssetsByIDs batch-loads asset metadata for the given ids.
func (s *Store) GetAssetsByIDs(ctx context.Context, ids []int64) (map[int64]protocol.Asset, error) {
	out := map[int64]protocol.Asset{}
	if len(ids) == 0 {
		return out, nil
	}
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
	}
	rows, e := s.readDB.QueryContext(ctx, `SELECT `+assetCols+` FROM assets a WHERE a.id IN (`+strings.Join(ph, ",")+`)`, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		a, e := scanAsset(rows)
		if e != nil {
			return nil, e
		}
		out[a.ID] = *a
	}
	return out, rows.Err()
}
