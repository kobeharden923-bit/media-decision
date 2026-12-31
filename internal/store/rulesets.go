package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"media-decision/internal/protocol"
)

var checkNamePattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,63}$`)

// ActiveRuleSetID is the special rule set row holding the current workspace
// screening rule. It is hidden from template listings.
const ActiveRuleSetID = "__workspace__"

// ComputeRuleSetSignature produces a deterministic SHA-256 signature over the
// rule set content that affects screening results.
func ComputeRuleSetSignature(rs protocol.RuleSet) string {
	type sigCheck struct {
		Name    string `json:"name"`
		Label   string `json:"label"`
		Type    string `json:"type"`
		Tag     string `json:"tag"`
		Enabled bool   `json:"enabled"`
	}
	type sigCalibration struct {
		Weights         map[string]float64 `json:"weights,omitempty"`
		Bias            float64            `json:"bias"`
		RelaxedExcludes []string           `json:"relaxed_excludes,omitempty"`
	}
	type sigRouting struct {
		Mode        string          `json:"mode,omitempty"`
		Calibration *sigCalibration `json:"calibration,omitempty"`
	}
	type payload struct {
		Brief            string      `json:"brief"`
		Checks           []sigCheck  `json:"checks"`
		KeepThreshold    int         `json:"keep_threshold"`
		RejectThreshold  int         `json:"reject_threshold"`
		ExcludeThreshold int         `json:"exclude_threshold"`
		Routing          *sigRouting `json:"routing,omitempty"`
	}
	p := payload{
		Brief:            rs.Brief,
		KeepThreshold:    rs.KeepThreshold,
		RejectThreshold:  rs.RejectThreshold,
		ExcludeThreshold: rs.ExcludeThreshold,
	}
	if rs.Routing != nil {
		mode := strings.TrimSpace(strings.ToLower(rs.Routing.Mode))
		if mode == protocol.RoutingModeAuto {
			mode = protocol.RoutingModeWeighted
		}
		sr := &sigRouting{Mode: mode}
		if rs.Routing.Calibration != nil {
			cal := rs.Routing.Calibration
			sc := &sigCalibration{Bias: cal.Bias}
			if len(cal.Weights) > 0 {
				sc.Weights = make(map[string]float64, len(cal.Weights))
				for k, v := range cal.Weights {
					sc.Weights[k] = v
				}
			}
			if len(cal.RelaxedExcludes) > 0 {
				sc.RelaxedExcludes = canonicalRelaxedExcludes(cal.RelaxedExcludes)
			}
			sr.Calibration = sc
		}
		if sr.Mode != "" || sr.Calibration != nil {
			p.Routing = sr
		}
	}
	for _, c := range rs.Checks {
		p.Checks = append(p.Checks, sigCheck{
			Name:    c.Name,
			Label:   c.Label,
			Type:    c.Type,
			Tag:     c.Tag,
			Enabled: c.Enabled,
		})
	}
	raw, _ := json.Marshal(p)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// NormalizeRuleSet validates and fills defaults in place.
func NormalizeRuleSet(rs *protocol.RuleSet) error {
	rs.Name = strings.TrimSpace(rs.Name)
	if rs.Name == "" {
		return fmt.Errorf("%w: 规则集名称不能为空", ErrInvalidArgument)
	}
	rs.Brief = strings.TrimSpace(rs.Brief)
	if len(rs.Checks) == 0 {
		return fmt.Errorf("%w: 至少需要 1 个检测项", ErrInvalidArgument)
	}
	if len(rs.Checks) > 32 {
		return fmt.Errorf("%w: 检测项数量过多", ErrInvalidArgument)
	}
	seen := make(map[string]bool, len(rs.Checks))
	enabledCount := 0
	for i := range rs.Checks {
		c := &rs.Checks[i]
		if c.Enabled {
			enabledCount++
		}
		c.Name = strings.TrimSpace(c.Name)
		if !checkNamePattern.MatchString(c.Name) {
			return fmt.Errorf("%w: 检测项标识 %q 非法（需字母开头，仅字母数字下划线，最长 64）", ErrInvalidArgument, c.Name)
		}
		lower := strings.ToLower(c.Name)
		if seen[lower] {
			return fmt.Errorf("%w: 检测项标识 %q 重复", ErrInvalidArgument, c.Name)
		}
		seen[lower] = true
		c.Label = strings.TrimSpace(c.Label)
		if c.Label == "" {
			c.Label = c.Name
		}
		switch c.Type {
		case protocol.CheckTypeYesNo, protocol.CheckTypeScore, protocol.CheckTypeExclude:
		default:
			return fmt.Errorf("%w: 检测项 %q 类型非法: %s", ErrInvalidArgument, c.Name, c.Type)
		}
		c.Tag = strings.ToUpper(strings.TrimSpace(c.Tag))
		if c.Type == protocol.CheckTypeExclude {
			if c.Tag == "" {
				c.Tag = defaultExcludeTag(c.Name)
			}
		} else {
			c.Tag = ""
		}
		if c.ID == "" {
			c.ID = c.Name
		}
	}
	if enabledCount == 0 {
		return fmt.Errorf("%w: 至少需要启用 1 个检测项", ErrInvalidArgument)
	}
	if rs.KeepThreshold == 0 {
		rs.KeepThreshold = 75
	}
	if rs.RejectThreshold == 0 {
		rs.RejectThreshold = 35
	}
	if rs.ExcludeThreshold == 0 {
		rs.ExcludeThreshold = 65
	}
	if rs.KeepThreshold < 1 || rs.KeepThreshold > 100 {
		return fmt.Errorf("%w: keep_threshold 需在 1-100 之间", ErrInvalidArgument)
	}
	if rs.RejectThreshold < 0 || rs.RejectThreshold >= rs.KeepThreshold {
		return fmt.Errorf("%w: reject_threshold 需在 0 到 keep_threshold 之间", ErrInvalidArgument)
	}
	if rs.ExcludeThreshold < 1 || rs.ExcludeThreshold > 100 {
		return fmt.Errorf("%w: exclude_threshold 需在 1-100 之间", ErrInvalidArgument)
	}
	if err := normalizeRoutingConfig(rs); err != nil {
		return err
	}
	rs.Signature = ComputeRuleSetSignature(*rs)
	return nil
}

func canonicalRelaxedExcludes(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		s := strings.TrimSpace(raw)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	slices.Sort(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeRoutingConfig(rs *protocol.RuleSet) error {
	if rs.Routing == nil {
		return nil
	}
	mode := strings.TrimSpace(strings.ToLower(rs.Routing.Mode))
	switch mode {
	case "", protocol.RoutingModeAuto, protocol.RoutingModeWeighted, protocol.RoutingModeOr, protocol.RoutingModeAnd, protocol.RoutingModePrimary:
	default:
		return fmt.Errorf("%w: routing.mode 非法: %s", ErrInvalidArgument, rs.Routing.Mode)
	}
	if mode == protocol.RoutingModeAuto {
		mode = protocol.RoutingModeWeighted
	}
	rs.Routing.Mode = mode
	if rs.Routing.Calibration != nil {
		rs.Routing.Calibration.RelaxedExcludes = canonicalRelaxedExcludes(rs.Routing.Calibration.RelaxedExcludes)
	}
	return nil
}

func cloneRoutingConfig(in *protocol.RoutingConfig) *protocol.RoutingConfig {
	if in == nil {
		return nil
	}
	out := &protocol.RoutingConfig{Mode: in.Mode}
	if in.Calibration != nil {
		cal := *in.Calibration
		if in.Calibration.Weights != nil {
			cal.Weights = make(map[string]float64, len(in.Calibration.Weights))
			for k, v := range in.Calibration.Weights {
				cal.Weights[k] = v
			}
		}
		if in.Calibration.RelaxedExcludes != nil {
			cal.RelaxedExcludes = append([]string(nil), in.Calibration.RelaxedExcludes...)
		}
		out.Calibration = &cal
	}
	return out
}

func marshalRoutingConfig(rc *protocol.RoutingConfig) (string, error) {
	if rc == nil {
		return "", nil
	}
	b, err := json.Marshal(rc)
	return string(b), err
}

func defaultExcludeTag(name string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(name) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 8 {
			break
		}
	}
	tag := strings.Trim(b.String(), "_")
	if tag == "" {
		return "EXCLUDE"
	}
	return tag
}

type ruleSetScanner interface {
	Scan(dest ...any) error
}

const ruleSetColumns = `id, name, brief, checks_json, keep_threshold, reject_threshold, exclude_threshold, signature, is_builtin, COALESCE(routing_config_json,''), created_at, updated_at`

func scanRuleSet(sc ruleSetScanner) (*protocol.RuleSet, error) {
	var rs protocol.RuleSet
	var checksJSON, routingJSON string
	var builtin int
	var created, updated sql.NullString
	if err := sc.Scan(&rs.ID, &rs.Name, &rs.Brief, &checksJSON, &rs.KeepThreshold, &rs.RejectThreshold,
		&rs.ExcludeThreshold, &rs.Signature, &builtin, &routingJSON, &created, &updated); err != nil {
		return nil, err
	}
	rs.IsBuiltin = builtin != 0
	rs.CreatedAt = created.String
	rs.UpdatedAt = updated.String
	if checksJSON == "" {
		checksJSON = "[]"
	}
	if err := json.Unmarshal([]byte(checksJSON), &rs.Checks); err != nil {
		return nil, fmt.Errorf("decode checks_json: %w", err)
	}
	if rs.Checks == nil {
		rs.Checks = []protocol.Check{}
	}
	if strings.TrimSpace(routingJSON) != "" {
		if err := json.Unmarshal([]byte(routingJSON), &rs.Routing); err != nil {
			return nil, fmt.Errorf("decode routing_config_json: %w", err)
		}
	}
	return &rs, nil
}

func insertRuleSetTx(ctx context.Context, tx *sql.Tx, rs *protocol.RuleSet) error {
	checksJSON, err := json.Marshal(rs.Checks)
	if err != nil {
		return err
	}
	routingJSON, err := marshalRoutingConfig(rs.Routing)
	if err != nil {
		return err
	}
	builtin := 0
	if rs.IsBuiltin {
		builtin = 1
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO rule_sets
		(id, name, brief, checks_json, keep_threshold, reject_threshold, exclude_threshold, signature, is_builtin, routing_config_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rs.ID, rs.Name, rs.Brief, string(checksJSON), rs.KeepThreshold, rs.RejectThreshold,
		rs.ExcludeThreshold, rs.Signature, builtin, routingJSON, rs.CreatedAt, rs.UpdatedAt)
	return err
}

// CreateRuleSet validates, computes signature, and inserts a new rule set.
func (s *Store) CreateRuleSet(ctx context.Context, rs *protocol.RuleSet) error {
	if rs.ID == "" {
		rs.ID = protocol.NewID()
	}
	rs.IsBuiltin = false
	rs.CreatedAt = protocol.NowISO()
	rs.UpdatedAt = rs.CreatedAt
	if err := NormalizeRuleSet(rs); err != nil {
		return err
	}
	checksJSON, err := json.Marshal(rs.Checks)
	if err != nil {
		return err
	}
	routingJSON, err := marshalRoutingConfig(rs.Routing)
	if err != nil {
		return err
	}
	_, err = s.writeDB.ExecContext(ctx, `INSERT INTO rule_sets
		(id, name, brief, checks_json, keep_threshold, reject_threshold, exclude_threshold, signature, is_builtin, routing_config_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)`,
		rs.ID, rs.Name, rs.Brief, string(checksJSON), rs.KeepThreshold, rs.RejectThreshold,
		rs.ExcludeThreshold, rs.Signature, routingJSON, rs.CreatedAt, rs.UpdatedAt)
	if err != nil && isUniqueConstraint(err) {
		return fmt.Errorf("%w: rule set id already exists", ErrConflict)
	}
	return err
}

// GetRuleSet loads a rule set by id.
func (s *Store) GetRuleSet(ctx context.Context, id string) (*protocol.RuleSet, error) {
	row := s.readDB.QueryRowContext(ctx, `SELECT `+ruleSetColumns+` FROM rule_sets WHERE id = ?`, id)
	rs, err := scanRuleSet(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return rs, nil
}

// GetRuleSetBySignature loads the newest rule set matching a signature.
func (s *Store) GetRuleSetBySignature(ctx context.Context, sig string) (*protocol.RuleSet, error) {
	row := s.readDB.QueryRowContext(ctx, `SELECT `+ruleSetColumns+` FROM rule_sets WHERE signature = ? ORDER BY updated_at DESC LIMIT 1`, sig)
	rs, err := scanRuleSet(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return rs, nil
}

// ListRuleSets returns all reusable rule templates (built-ins first, then
// creation order), excluding the current workspace rule.
func (s *Store) ListRuleSets(ctx context.Context) ([]protocol.RuleSet, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+ruleSetColumns+` FROM rule_sets WHERE id <> ? ORDER BY is_builtin DESC, created_at ASC, id ASC`, ActiveRuleSetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]protocol.RuleSet, 0)
	for rows.Next() {
		rs, err := scanRuleSet(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rs)
	}
	return out, rows.Err()
}

// GetDefaultRuleSet returns the first reusable rule template (the built-in
// 手机截屏 template when present), excluding the current workspace rule.
func (s *Store) GetDefaultRuleSet(ctx context.Context) (*protocol.RuleSet, error) {
	row := s.readDB.QueryRowContext(ctx, `SELECT `+ruleSetColumns+` FROM rule_sets WHERE id <> ? ORDER BY is_builtin DESC, created_at ASC, id ASC LIMIT 1`, ActiveRuleSetID)
	rs, err := scanRuleSet(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return rs, nil
}

// GetActiveRule returns the current workspace screening rule. If it has not
// been persisted yet, it is cloned from the default template.
func (s *Store) GetActiveRule(ctx context.Context) (*protocol.RuleSet, error) {
	rs, err := s.GetRuleSet(ctx, ActiveRuleSetID)
	if err == nil {
		return rs, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	def, err := s.GetDefaultRuleSet(ctx)
	if err != nil {
		return nil, err
	}
	active := *def
	active.ID = ActiveRuleSetID
	active.Name = "当前筛选规则"
	active.IsBuiltin = false
	active.Checks = append([]protocol.Check(nil), def.Checks...)
	active.Routing = cloneRoutingConfig(def.Routing)
	if err := s.CreateRuleSet(ctx, &active); err != nil {
		if errors.Is(err, ErrConflict) {
			return s.GetRuleSet(ctx, ActiveRuleSetID)
		}
		return nil, err
	}
	return &active, nil
}

// SaveActiveRule validates and upserts the current workspace screening rule.
func (s *Store) SaveActiveRule(ctx context.Context, rs *protocol.RuleSet) error {
	rs.ID = ActiveRuleSetID
	rs.IsBuiltin = false
	if strings.TrimSpace(rs.Name) == "" {
		rs.Name = "当前筛选规则"
	}
	if err := NormalizeRuleSet(rs); err != nil {
		return err
	}
	now := protocol.NowISO()
	createdAt := now
	if existing, err := s.GetRuleSet(ctx, ActiveRuleSetID); err == nil && existing.CreatedAt != "" {
		createdAt = existing.CreatedAt
	}
	rs.CreatedAt = createdAt
	rs.UpdatedAt = now
	checksJSON, err := json.Marshal(rs.Checks)
	if err != nil {
		return err
	}
	routingJSON, err := marshalRoutingConfig(rs.Routing)
	if err != nil {
		return err
	}
	_, err = s.writeDB.ExecContext(ctx, `INSERT INTO rule_sets
		(id, name, brief, checks_json, keep_threshold, reject_threshold, exclude_threshold, signature, is_builtin, routing_config_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name, brief = excluded.brief, checks_json = excluded.checks_json,
			keep_threshold = excluded.keep_threshold, reject_threshold = excluded.reject_threshold,
			exclude_threshold = excluded.exclude_threshold, signature = excluded.signature,
			is_builtin = 0, routing_config_json = excluded.routing_config_json, updated_at = excluded.updated_at`,
		rs.ID, rs.Name, rs.Brief, string(checksJSON), rs.KeepThreshold, rs.RejectThreshold,
		rs.ExcludeThreshold, rs.Signature, routingJSON, rs.CreatedAt, rs.UpdatedAt)
	return err
}

// UpdateRuleSet updates an existing rule set and recomputes its signature.
func (s *Store) UpdateRuleSet(ctx context.Context, rs *protocol.RuleSet) error {
	existing, err := s.GetRuleSet(ctx, rs.ID)
	if err != nil {
		return err
	}
	if existing.IsBuiltin {
		return fmt.Errorf("%w: 内置模板不可修改，请修改当前筛选规则或另存为新模板", ErrConflict)
	}
	rs.IsBuiltin = existing.IsBuiltin
	rs.CreatedAt = existing.CreatedAt
	rs.UpdatedAt = protocol.NowISO()
	if err := NormalizeRuleSet(rs); err != nil {
		return err
	}
	checksJSON, err := json.Marshal(rs.Checks)
	if err != nil {
		return err
	}
	routingJSON, err := marshalRoutingConfig(rs.Routing)
	if err != nil {
		return err
	}
	builtin := 0
	if rs.IsBuiltin {
		builtin = 1
	}
	res, err := s.writeDB.ExecContext(ctx, `UPDATE rule_sets SET
		name = ?, brief = ?, checks_json = ?, keep_threshold = ?, reject_threshold = ?, exclude_threshold = ?,
		signature = ?, is_builtin = ?, routing_config_json = ?, updated_at = ?
		WHERE id = ?`,
		rs.Name, rs.Brief, string(checksJSON), rs.KeepThreshold, rs.RejectThreshold, rs.ExcludeThreshold,
		rs.Signature, builtin, routingJSON, rs.UpdatedAt, rs.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteRuleSet removes a non-builtin rule set. Rule sets referenced by
// screening tasks cannot be deleted.
func (s *Store) DeleteRuleSet(ctx context.Context, id string) error {
	rs, err := s.GetRuleSet(ctx, id)
	if err != nil {
		return err
	}
	if id == ActiveRuleSetID || rs.ID == ActiveRuleSetID {
		return fmt.Errorf("%w: 当前筛选规则不可删除", ErrConflict)
	}
	if rs.IsBuiltin {
		return fmt.Errorf("%w: 内置模板不可删除", ErrConflict)
	}
	_, err = s.writeDB.ExecContext(ctx, `DELETE FROM rule_sets WHERE id = ?`, id)
	if err != nil {
		if strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
			return fmt.Errorf("%w: 规则集正被筛选任务引用，无法删除", ErrConflict)
		}
		return err
	}
	return nil
}
