package store

import (
	"context"
	"database/sql"
	"fmt"

	"media-decision/internal/protocol"
)

const schemaVersion = 4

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
		routing_config_json TEXT NOT NULL DEFAULT '',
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
	`CREATE TABLE IF NOT EXISTS asset_vision_features (
		asset_id INTEGER PRIMARY KEY REFERENCES assets(id) ON DELETE CASCADE,
		source_id TEXT NOT NULL,
		asset_fingerprint TEXT NOT NULL,
		person_count INTEGER NOT NULL DEFAULT 0,
		face_count INTEGER NOT NULL DEFAULT 0,
		max_face_area REAL NOT NULL DEFAULT 0,
		sharpness REAL NOT NULL DEFAULT 0,
		brightness REAL NOT NULL DEFAULT 0,
		ocr_text TEXT NOT NULL DEFAULT '',
		feature_dim INTEGER NOT NULL DEFAULT 0,
		feature_vec BLOB,
		updated_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_vision_source_fp ON asset_vision_features(source_id, asset_fingerprint)`,
	`CREATE INDEX IF NOT EXISTS idx_vision_source_person ON asset_vision_features(source_id, person_count)`,
	`CREATE TABLE IF NOT EXISTS asset_embeddings (
		asset_id INTEGER NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
		source_id TEXT NOT NULL,
		model_id TEXT NOT NULL,
		asset_fingerprint TEXT NOT NULL,
		dim INTEGER NOT NULL DEFAULT 0,
		vector BLOB NOT NULL,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (asset_id, model_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_embed_source_model_fp ON asset_embeddings(source_id, model_id, asset_fingerprint)`,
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
	if err := ensureRoutingConfigColumnTx(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return err
	}
	if err := seedBuiltinRuleSetsTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ensureRoutingConfigColumnTx idempotently adds the v2 routing config column
// to an existing v1 rule_sets table without touching any existing rows.
func ensureRoutingConfigColumnTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(rule_sets)`)
	if err != nil {
		return err
	}
	hasColumn := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, colType string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == "routing_config_json" {
			hasColumn = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if hasColumn {
		return nil
	}
	_, err = tx.ExecContext(ctx, `ALTER TABLE rule_sets ADD COLUMN routing_config_json TEXT NOT NULL DEFAULT ''`)
	return err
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
	// Seed the current workspace rule from the single built-in template.
	for _, builtin := range builtins {
		if builtin.ID != "builtin-phone-screenshot" {
			continue
		}
		active := builtin
		active.ID = ActiveRuleSetID
		active.Name = "当前筛选规则"
		active.IsBuiltin = false
		active.CreatedAt = now
		active.UpdatedAt = now
		active.Checks = append([]protocol.Check(nil), builtin.Checks...)
		active.Routing = cloneRoutingConfig(builtin.Routing)
		active.Signature = ComputeRuleSetSignature(active)
		if err := insertRuleSetTx(ctx, tx, &active); err != nil {
			return fmt.Errorf("seed active rule set: %w", err)
		}
	}
	return nil
}

func builtinRuleSets() []protocol.RuleSet {
	return []protocol.RuleSet{
		{
			ID:               "builtin-phone-screenshot",
			Name:             "手机截屏",
			Brief:            "手机截屏",
			KeepThreshold:    75,
			RejectThreshold:  35,
			ExcludeThreshold: 65,
			IsBuiltin:        true,
			Routing:          &protocol.RoutingConfig{Mode: protocol.RoutingModeWeighted},
			Checks: []protocol.Check{
				{ID: "matches_brief", Name: "matches_brief", Label: "核心匹配", Type: protocol.CheckTypeYesNo, Enabled: true},
				{ID: "is_phone_screenshot", Name: "is_phone_screenshot", Label: "是否为手机系统截屏（含状态栏/界面元素）而非拍摄屏幕或普通照片", Type: protocol.CheckTypeYesNo, Enabled: true},
				{ID: "vertical_phone_ratio", Name: "vertical_phone_ratio", Label: "是否符合手机竖屏比例（约 9:16 及以上的窄长画幅）", Type: protocol.CheckTypeYesNo, Enabled: true},
				{ID: "has_status_bar", Name: "has_status_bar", Label: "顶部是否可见状态栏（时间、信号、电量等）", Type: protocol.CheckTypeYesNo, Enabled: true},
				{ID: "has_app_ui", Name: "has_app_ui", Label: "画面是否包含手机 App/系统界面元素（导航栏、按钮、图标、文字）", Type: protocol.CheckTypeYesNo, Enabled: true},
				{ID: "ui_legibility", Name: "ui_legibility", Label: "界面文字与图标的清晰可读程度", Type: protocol.CheckTypeScore, Enabled: true},
				{ID: "moire_or_reflection", Name: "moire_or_reflection", Label: "是否为翻拍屏幕（存在摩尔纹、反光、倾斜）需排除", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "MOIRE"},
				{ID: "watermark_or_crop", Name: "watermark_or_crop", Label: "存在水印、遮挡、被裁切截断或大面积空白需排除", Type: protocol.CheckTypeExclude, Enabled: true, Tag: "WATERMARK"},
			},
		},
	}
}
