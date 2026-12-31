package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"media-decision/internal/protocol"
)

// Source kind validation.

// CreateSource inserts a new source.
func (s *Store) CreateSource(ctx context.Context, src *protocol.Source) error {
	if src.ID == "" {
		src.ID = protocol.NewID()
	}
	src.Name = strings.TrimSpace(src.Name)
	if src.Name == "" {
		return fmt.Errorf("%w: 来源名称不能为空", ErrInvalidArgument)
	}
	switch src.Kind {
	case protocol.SourceKindLocal, protocol.SourceKindMobile, protocol.SourceKindNASAgent:
	default:
		return fmt.Errorf("%w: 来源类型非法: %s", ErrInvalidArgument, src.Kind)
	}
	if src.ExcludeDirs == nil {
		src.ExcludeDirs = []string{}
	}
	now := protocol.NowISO()
	src.CreatedAt = now
	src.UpdatedAt = now
	exclJSON, err := json.Marshal(src.ExcludeDirs)
	if err != nil {
		return err
	}
	var deviceJSON *string
	if src.DeviceInfo != nil {
		b, err := json.Marshal(src.DeviceInfo)
		if err != nil {
			return err
		}
		str := string(b)
		deviceJSON = &str
	}
	_, err = s.writeDB.ExecContext(ctx, `INSERT INTO sources
		(id, name, kind, root_path, exclude_dirs, device_info, last_scanned_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		src.ID, src.Name, src.Kind, src.RootPath, string(exclJSON), deviceJSON, src.LastScannedAt, src.CreatedAt, src.UpdatedAt)
	if err != nil && isUniqueConstraint(err) {
		return fmt.Errorf("%w: source id exists", ErrConflict)
	}
	return err
}

type sourceScanner interface {
	Scan(dest ...any) error
}

const sourceColumns = `id, name, kind, COALESCE(root_path,''), COALESCE(exclude_dirs,'[]'), COALESCE(device_info,''), last_scanned_at, created_at, updated_at`

func scanSource(sc sourceScanner) (*protocol.Source, error) {
	var src protocol.Source
	var exclJSON, deviceJSON string
	var lastScanned, created, updated sql.NullString
	if err := sc.Scan(&src.ID, &src.Name, &src.Kind, &src.RootPath, &exclJSON, &deviceJSON,
		&lastScanned, &created, &updated); err != nil {
		return nil, err
	}
	src.ExcludeDirs = []string{}
	if exclJSON != "" {
		_ = json.Unmarshal([]byte(exclJSON), &src.ExcludeDirs)
	}
	if src.ExcludeDirs == nil {
		src.ExcludeDirs = []string{}
	}
	if deviceJSON != "" {
		_ = json.Unmarshal([]byte(deviceJSON), &src.DeviceInfo)
	}
	if lastScanned.Valid {
		v := lastScanned.String
		src.LastScannedAt = &v
	}
	src.CreatedAt = created.String
	src.UpdatedAt = updated.String
	return &src, nil
}

// GetSource loads a source by id.
func (s *Store) GetSource(ctx context.Context, id string) (*protocol.Source, error) {
	row := s.readDB.QueryRowContext(ctx, `SELECT `+sourceColumns+` FROM sources WHERE id = ?`, id)
	src, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return src, nil
}

// ListSources returns all sources ordered by creation time.
func (s *Store) ListSources(ctx context.Context) ([]protocol.Source, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+sourceColumns+` FROM sources ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]protocol.Source, 0)
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *src)
	}
	return out, rows.Err()
}

// UpdateSource persists mutable source fields.
func (s *Store) UpdateSource(ctx context.Context, src *protocol.Source) error {
	if src.ExcludeDirs == nil {
		src.ExcludeDirs = []string{}
	}
	exclJSON, err := json.Marshal(src.ExcludeDirs)
	if err != nil {
		return err
	}
	var deviceJSON *string
	if src.DeviceInfo != nil {
		b, err := json.Marshal(src.DeviceInfo)
		if err != nil {
			return err
		}
		str := string(b)
		deviceJSON = &str
	}
	src.UpdatedAt = protocol.NowISO()
	res, err := s.writeDB.ExecContext(ctx, `UPDATE sources SET
		name = ?, kind = ?, root_path = ?, exclude_dirs = ?, device_info = ?, last_scanned_at = ?, updated_at = ?
		WHERE id = ?`,
		src.Name, src.Kind, src.RootPath, string(exclJSON), deviceJSON, src.LastScannedAt, src.UpdatedAt, src.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteSource removes a source and all source-scoped rows. It keeps the
// historical signature; callers that need the exclusive preview keys for
// disk-cache cleanup should use DeleteSourceReturningPreviewKeys.
func (s *Store) DeleteSource(ctx context.Context, id string) error {
	_, err := s.DeleteSourceReturningPreviewKeys(ctx, id)
	return err
}

// DeleteSourceReturningPreviewKeys removes a source together with its assets,
// decisions, delete intents, screening tasks, Vision features and embeddings
// in one write transaction. It returns preview keys that were referenced only
// by this source (not shared with any other source) so the caller can delete
// those preview cache entries after the transaction commits.
func (s *Store) DeleteSourceReturningPreviewKeys(ctx context.Context, id string) ([]string, error) {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sources WHERE id = ?`, id).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	keys := make([]string, 0)
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT preview_key FROM assets
		WHERE source_id = ? AND preview_key IS NOT NULL AND preview_key != ''
		  AND preview_key NOT IN (
			SELECT DISTINCT preview_key FROM assets
			WHERE source_id != ? AND preview_key IS NOT NULL AND preview_key != ''
		  )
		ORDER BY preview_key`, id, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	// Delete explicitly by source_id instead of relying solely on legacy
	// foreign-key cascades, so old databases never keep orphaned rows.
	statements := []struct {
		query string
		args  []any
	}{
		{`DELETE FROM delete_intents WHERE source_id = ?`, []any{id}},
		{`DELETE FROM decisions WHERE source_id = ? OR asset_id IN (SELECT id FROM assets WHERE source_id = ?)`, []any{id, id}},
		{`DELETE FROM asset_vision_features WHERE source_id = ? OR asset_id IN (SELECT id FROM assets WHERE source_id = ?)`, []any{id, id}},
		{`DELETE FROM asset_embeddings WHERE source_id = ? OR asset_id IN (SELECT id FROM assets WHERE source_id = ?)`, []any{id, id}},
		{`DELETE FROM screening_tasks WHERE source_id = ?`, []any{id}},
		{`DELETE FROM assets WHERE source_id = ?`, []any{id}},
		{`DELETE FROM sources WHERE id = ?`, []any{id}},
	}
	for _, stmt := range statements {
		if _, err := tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return keys, nil
}

// TouchSourceScan records the last scan time.
func (s *Store) TouchSourceScan(ctx context.Context, id string) error {
	now := protocol.NowISO()
	_, err := s.writeDB.ExecContext(ctx, `UPDATE sources SET last_scanned_at = ?, updated_at = ? WHERE id = ?`, now, now, id)
	return err
}

// NormalizeLocalRoot expands ~ and resolves an existing directory to an
// absolute canonical path.
func NormalizeLocalRoot(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("%w: 目录路径不能为空", ErrInvalidArgument)
	}
	if strings.HasPrefix(raw, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if raw == "~" {
			raw = home
		} else if strings.HasPrefix(raw, "~/") {
			raw = filepath.Join(home, raw[2:])
		}
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: 目录不存在: %s", ErrNotFound, abs)
		}
		return "", err
	}
	st, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%w: 不是目录: %s", ErrInvalidArgument, resolved)
	}
	return resolved, nil
}

// ParseExcludeDirs accepts either a JSON string array or a comma/newline
// separated string (compatible with serve.py).
func ParseExcludeDirs(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return []string{}, nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return CleanExcludeDirs(list), nil
	}
	var str string
	if err := json.Unmarshal(raw, &str); err != nil {
		return nil, fmt.Errorf("%w: exclude_dirs 格式非法", ErrInvalidArgument)
	}
	return CleanExcludeDirs(splitExcludeString(str)), nil
}

func splitExcludeString(s string) []string {
	f := func(r rune) bool {
		return r == ',' || r == '，' || r == '\n' || r == '\r'
	}
	return strings.FieldsFunc(s, f)
}

// CleanExcludeDirs trims, drops empties, normalizes slashes and dedupes.
func CleanExcludeDirs(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, v := range in {
		v = strings.TrimSpace(strings.ReplaceAll(v, "\\", "/"))
		v = strings.Trim(v, "/")
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}
