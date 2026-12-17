package store

import (
	"context"
	"database/sql"
	"fmt"

	"media-decision/internal/protocol"
)

const schemaVersion = 1

var migrationStatements = []string{
	`CREATE TABLE IF NOT EXISTS settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL,
		updated_at TEXT
	)`,
	`CREATE TABLE IF NOT EXISTS sources (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		kind TEXT NOT NULL,
		root_path TEXT,
		exclude_dirs TEXT,
		device_info TEXT,
		last_scanned_at TEXT,
		created_at TEXT,
		updated_at TEXT
	)`,
	`CREATE TABLE IF NOT EXISTS assets (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		source_id TEXT NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
		asset_key TEXT NOT NULL,
		abs_path TEXT,
		rel_path TEXT NOT NULL,
		filename TEXT NOT NULL,
		folder TEXT NOT NULL,
		media_type TEXT NOT NULL,
		size INTEGER NOT NULL DEFAULT 0,
		mtime REAL NOT NULL DEFAULT 0,
		taken_at INTEGER NOT NULL DEFAULT 0,
		width INTEGER DEFAULT 0,
		height INTEGER DEFAULT 0,
		duration REAL DEFAULT 0,
		fingerprint TEXT NOT NULL,
		quick_hash TEXT DEFAULT '',
		sha1_hash TEXT DEFAULT '',
		preview_key TEXT DEFAULT '',
		preview_frame_count INTEGER DEFAULT 0,
		state TEXT NOT NULL DEFAULT 'active',
		seen_generation INTEGER NOT NULL DEFAULT 0,
		created_at TEXT,
		updated_at TEXT
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_assets_source_key ON assets(source_id, asset_key)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_source_state_taken ON assets(source_id, state, taken_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_source_state_folder ON assets(source_id, state, folder)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_source_state_size ON assets(source_id, state, size)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_source_state_quick ON assets(source_id, state, quick_hash)`,
	`CREATE TABLE IF NOT EXISTS rule_sets (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		brief TEXT NOT NULL,
		checks_json TEXT NOT NULL,
		keep_threshold INTEGER NOT NULL DEFAULT 75,
		reject_threshold INTEGER NOT NULL DEFAULT 35,
		exclude_threshold INTEGER NOT NULL DEFAULT 65,
		signature TEXT NOT NULL,
		is_builtin INTEGER NOT NULL DEFAULT 0,
		created_at TEXT,
		updated_at TEXT
	)`,
	`CREATE TABLE IF NOT EXISTS screening_tasks (
		id TEXT PRIMARY KEY,
		source_id TEXT NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
		rule_set_id TEXT NOT NULL REFERENCES rule_sets(id),
		rule_signature TEXT NOT NULL,
		scope_json TEXT NOT NULL,
		status TEXT NOT NULL,
		total_count INTEGER DEFAULT 0,
		done_count INTEGER DEFAULT 0,
		error_count INTEGER DEFAULT 0,
		total_output_tokens INTEGER DEFAULT 0,
		avg_latency_ms REAL DEFAULT 0,
		last_error TEXT DEFAULT '',
		created_at TEXT,
		started_at TEXT,
		finished_at TEXT,
		updated_at TEXT
	)`,
	`CREATE INDEX IF NOT EXISTS idx_tasks_source_created ON screening_tasks(source_id, created_at DESC)`,
	`CREATE TABLE IF NOT EXISTS decisions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		asset_id INTEGER NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
		source_id TEXT NOT NULL,
		rule_set_id TEXT NOT NULL,
		rule_signature TEXT NOT NULL,
		asset_fingerprint TEXT NOT NULL,
		status TEXT NOT NULL,
		match_score INTEGER,
		reason_tag TEXT DEFAULT '',
		scores_json TEXT NOT NULL,
		raw_response_json TEXT,
		latency_ms INTEGER DEFAULT 0,
		output_tokens INTEGER DEFAULT 0,
		manual_override INTEGER NOT NULL DEFAULT 0,
		error_msg TEXT DEFAULT '',
		updated_at TEXT
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_decisions_asset_sig ON decisions(asset_id, rule_signature)`,
	`CREATE INDEX IF NOT EXISTS idx_decisions_source_sig_status ON decisions(source_id, rule_signature, status, match_score DESC)`,
	`CREATE TABLE IF NOT EXISTS delete_intents (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		source_id TEXT NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
		asset_id INTEGER NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
		asset_key TEXT NOT NULL,
		reason TEXT DEFAULT '',
		match_score INTEGER,
		state TEXT NOT NULL DEFAULT 'pending',
		error_msg TEXT DEFAULT '',
		created_at TEXT,
		resolved_at TEXT
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_delete_intents_pending ON delete_intents(source_id, asset_id) WHERE state = 'pending'`,
	`CREATE INDEX IF NOT EXISTS idx_delete_intents_source_state ON delete_intents(source_id, state, created_at DESC)`,
}

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.writeDB.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if version >= schemaVersion {
		// Still ensure builtin templates exist if the table is empty (e.g.
		// database restored from a partial state).
		return s.seedBuiltinRuleSets(ctx)
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, stmt := range migrationStatements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migration failed: %w\n%s", err, stmt)
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return err
	}
	if err := seedBuiltinRuleSetsTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// seedBuiltinRuleSets ensures the two built-in templates exist when the
// rule_sets table is empty.
func (s *Store) seedBuiltinRuleSets(ctx context.Context) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := seedBuiltinRuleSetsTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func seedBuiltinRuleSetsTx(ctx context.Context, tx *sql.Tx) error {
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM rule_sets`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	now := protocol.NowISO()
	builtins := builtinRuleSets()
	for i := range builtins {
		rs := builtins[i]
		if rs.ID == "" {
			rs.ID = protocol.NewID()
		}
		rs.IsBuiltin = true
		if rs.KeepThreshold == 0 {
			rs.KeepThreshold = 75
		}
		if rs.RejectThreshold == 0 {
			rs.RejectThreshold = 35
		}
		if rs.ExcludeThreshold == 0 {
			rs.ExcludeThreshold = 65
		}
		rs.CreatedAt = now
		rs.UpdatedAt = now
		rs.Signature = ComputeRuleSetSignature(rs)
		if err := insertRuleSetTx(ctx, tx, &rs); err != nil {
			return fmt.Errorf("seed rule set %q: %w", rs.Name, err)
		}
	}
	return nil
}

func builtinRuleSets() []protocol.RuleSet {
	return []protocol.RuleSet{
		{
			ID:    "builtin-general-cleanup",
			Name:  "备份前通用清垃圾",
			Brief: "手机和群晖备份前清理垃圾文件：保留有纪念意义、画面清晰的高质量照片和视频；排除截屏、模糊照片、误拍画面、聊天表情/截图。",
			Checks: []protocol.Check{
				{ID: "c_matches_brief", Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true},
				{ID: "c_is_screenshot", Name: "is_screenshot", Label: "截屏", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "SCREENSHOT"},
				{ID: "c_is_blurry", Name: "is_blurry", Label: "模糊", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "BLUR"},
				{ID: "c_is_accidental", Name: "is_accidental", Label: "误拍", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "ACCIDENTAL"},
				{ID: "c_is_chat_meme", Name: "is_chat_meme", Label: "聊天表情/截图", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "MEME"},
				{ID: "c_visual_quality", Name: "visual_quality", Label: "画面质量", Type: protocol.CheckTypeScore, Enabled: true},
			},
		},
		{
			ID:    "builtin-screenshot-receipt",
			Name:  "截屏与票据清理",
			Brief: "清理手机里的截屏、票据和文档类图片：保留值得留下回忆或重要参考的截图；排除普通截屏和票据/文档。",
			Checks: []protocol.Check{
				{ID: "c_matches_brief", Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true},
				{ID: "c_is_screenshot", Name: "is_screenshot", Label: "截屏", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "SCREENSHOT"},
				{ID: "c_is_receipt_doc", Name: "is_receipt_doc", Label: "票据/文档", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "DOC"},
				{ID: "c_keep_worth", Name: "keep_worth", Label: "值得保留", Type: protocol.CheckTypeScore, Enabled: true},
			},
		},
	}
}
