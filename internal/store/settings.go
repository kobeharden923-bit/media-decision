package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"

	"crypto/rand"

	"media-decision/internal/protocol"
)

// SettingAuthToken is the settings key holding the LAN auth token.
const SettingAuthToken = "auth_token"

// DefaultSettings returns the default hub configuration (mirrors the HTML).
func DefaultSettings() protocol.Settings {
	return protocol.Settings{
		Protocol:          protocol.ProtocolNativeDecision,
		Endpoint:          "http://127.0.0.1:11234/v1/decisions",
		Model:             "d1-decisions",
		APIKey:            "",
		GeneratorEndpoint: "http://127.0.0.1:8787/proxy/v1/chat/completions",
		GeneratorModel:    "opencode-go/deepseek-v4.1-flash",
		GeneratorAPIKey:   "",
		Concurrency:       2,
		FrameCount:        2,
		MaxWidth:          256,
		KeepThreshold:     75,
		RejectThreshold:   35,
		ExcludeThreshold:  65,
		PreviewCacheMaxMB:     2048,
		BurstSkipEnabled:      true,
		SemanticRecallEnabled: true,
		SemanticRecallPercent: 40,
	}
}

// GetSetting reads one setting value.
func (s *Store) GetSetting(ctx context.Context, key string) (string, bool, error) {
	var value string
	err := s.readDB.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// SetSetting upserts one setting value.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.writeDB.ExecContext(ctx, `INSERT INTO settings(key, value, updated_at) VALUES(?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, protocol.NowISO())
	return err
}

// GetAllSettings returns all key/value pairs.
func (s *Store) GetAllSettings(ctx context.Context) (map[string]string, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func atoiSetting(m map[string]string, key string, def int) int {
	if v, ok := m[key]; ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// GetSettings loads typed settings with defaults applied.
func (s *Store) GetSettings(ctx context.Context) (protocol.Settings, error) {
	cfg := DefaultSettings()
	raw, err := s.GetAllSettings(ctx)
	if err != nil {
		return cfg, err
	}
	if v, ok := raw["protocol"]; ok && v != "" {
		cfg.Protocol = v
	}
	if v, ok := raw["endpoint"]; ok {
		cfg.Endpoint = v
	}
	if v, ok := raw["model"]; ok {
		cfg.Model = v
	}
	if v, ok := raw["api_key"]; ok {
		cfg.APIKey = v
	}
	if v, ok := raw["generator_endpoint"]; ok {
		cfg.GeneratorEndpoint = v
	}
	if v, ok := raw["generator_model"]; ok {
		cfg.GeneratorModel = v
	}
	if v, ok := raw["generator_api_key"]; ok {
		cfg.GeneratorAPIKey = v
	}
	cfg.Concurrency = atoiSetting(raw, "concurrency", cfg.Concurrency)
	cfg.FrameCount = atoiSetting(raw, "frame_count", cfg.FrameCount)
	cfg.Concurrency = clampInt(cfg.Concurrency, 1, 16)
	cfg.FrameCount = clampInt(cfg.FrameCount, 1, 6)
	cfg.MaxWidth = atoiSetting(raw, "max_width", cfg.MaxWidth)
	if cfg.MaxWidth <= 0 {
		cfg.MaxWidth = 256
	}
	cfg.MaxWidth = clampInt(cfg.MaxWidth, 128, 1280)
	cfg.KeepThreshold = atoiSetting(raw, "keep_threshold", cfg.KeepThreshold)
	cfg.RejectThreshold = atoiSetting(raw, "reject_threshold", cfg.RejectThreshold)
	cfg.ExcludeThreshold = atoiSetting(raw, "exclude_threshold", cfg.ExcludeThreshold)
	cfg.PreviewCacheMaxMB = atoiSetting(raw, "preview_cache_max_mb", cfg.PreviewCacheMaxMB)
	if v, ok := raw["burst_skip_enabled"]; ok && strings.TrimSpace(v) != "" {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "0", "false", "off", "no":
			cfg.BurstSkipEnabled = false
		default:
			cfg.BurstSkipEnabled = true
		}
	}
	if v, ok := raw["semantic_recall_enabled"]; ok && strings.TrimSpace(v) != "" {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "0", "false", "off", "no":
			cfg.SemanticRecallEnabled = false
		default:
			cfg.SemanticRecallEnabled = true
		}
	}
	cfg.SemanticRecallPercent = atoiSetting(raw, "semantic_recall_percent", cfg.SemanticRecallPercent)
	if cfg.SemanticRecallPercent <= 0 {
		cfg.SemanticRecallPercent = 40
	}
	cfg.SemanticRecallPercent = clampInt(cfg.SemanticRecallPercent, 15, 100)
	if v, ok := raw[SettingAuthToken]; ok {
		cfg.AuthToken = v
	}
	return cfg, nil
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// SaveSettings persists all typed settings.
func (s *Store) SaveSettings(ctx context.Context, cfg protocol.Settings) error {
	cfg.Concurrency = clampInt(cfg.Concurrency, 1, 16)
	cfg.FrameCount = clampInt(cfg.FrameCount, 1, 6)
	if cfg.MaxWidth <= 0 {
		cfg.MaxWidth = 256
	}
	cfg.MaxWidth = clampInt(cfg.MaxWidth, 128, 1280)
	if cfg.SemanticRecallPercent <= 0 {
		cfg.SemanticRecallPercent = 40
	}
	cfg.SemanticRecallPercent = clampInt(cfg.SemanticRecallPercent, 15, 100)
	pairs := []struct{ k, v string }{
		{"protocol", cfg.Protocol},
		{"endpoint", cfg.Endpoint},
		{"model", cfg.Model},
		{"api_key", cfg.APIKey},
		{"generator_endpoint", cfg.GeneratorEndpoint},
		{"generator_model", cfg.GeneratorModel},
		{"generator_api_key", cfg.GeneratorAPIKey},
		{"concurrency", strconv.Itoa(cfg.Concurrency)},
		{"frame_count", strconv.Itoa(cfg.FrameCount)},
		{"max_width", strconv.Itoa(cfg.MaxWidth)},
		{"keep_threshold", strconv.Itoa(cfg.KeepThreshold)},
		{"reject_threshold", strconv.Itoa(cfg.RejectThreshold)},
		{"exclude_threshold", strconv.Itoa(cfg.ExcludeThreshold)},
		{"preview_cache_max_mb", strconv.Itoa(cfg.PreviewCacheMaxMB)},
		{"burst_skip_enabled", strconv.FormatBool(cfg.BurstSkipEnabled)},
		{"semantic_recall_enabled", strconv.FormatBool(cfg.SemanticRecallEnabled)},
		{"semantic_recall_percent", strconv.Itoa(cfg.SemanticRecallPercent)},
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := protocol.NowISO()
	for _, p := range pairs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings(key, value, updated_at) VALUES(?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, p.k, p.v, now); err != nil {
			return err
		}
	}
	if cfg.AuthToken != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings(key, value, updated_at) VALUES(?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, SettingAuthToken, cfg.AuthToken, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// EnsureAuthToken generates and persists an auth token if none exists, or if
// override is non-empty overwrites the stored token.
func (s *Store) EnsureAuthToken(ctx context.Context, override string) (string, error) {
	if override == "" {
		if v, ok, err := s.GetSetting(ctx, SettingAuthToken); err != nil {
			return "", err
		} else if ok && v != "" {
			return v, nil
		}
		var b [32]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		override = hex.EncodeToString(b[:])
	}
	if err := s.SetSetting(ctx, SettingAuthToken, override); err != nil {
		return "", err
	}
	return override, nil
}
