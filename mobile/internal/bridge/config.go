package bridge

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	defaultSinceDays            = 7
	defaultMaxWidth             = 512
	defaultFrames               = 2
	defaultDevice               = "我的手机"
	defaultKeepAliveIdleMinutes = 30
)

// Config is the persisted mobile bridge configuration.
type Config struct {
	HubURL               string   `json:"hub_url"`
	AuthToken            string   `json:"auth_token,omitempty"`
	DeviceName           string   `json:"device_name"`
	DeviceID             string   `json:"device_id,omitempty"`
	SourceID             string   `json:"source_id,omitempty"`
	LastSyncAt           string   `json:"last_sync_at,omitempty"`
	DefaultSinceDays     int      `json:"default_since_days"`
	MaxWidth             int      `json:"max_width"`
	FrameCount           int      `json:"frame_count"`
	SelectedAlbums       []string `json:"selected_albums,omitempty"`
	KeepAliveEnabled     bool     `json:"keep_alive_enabled"`
	KeepAwakeEnabled     bool     `json:"keep_awake_enabled"`
	KeepAliveIdleMinutes int      `json:"keep_alive_idle_minutes"`
}

// Clone returns a shallow copy of Config with an independent SelectedAlbums slice.
func (c Config) Clone() Config {
	if c.SelectedAlbums != nil {
		c.SelectedAlbums = append([]string(nil), c.SelectedAlbums...)
	}
	return c
}

// DefaultConfig returns the default configuration.
func DefaultConfig() Config {
	return Config{
		DeviceName:           defaultDevice,
		DefaultSinceDays:     defaultSinceDays,
		MaxWidth:             defaultMaxWidth,
		FrameCount:           defaultFrames,
		KeepAwakeEnabled:     true,
		KeepAliveIdleMinutes: defaultKeepAliveIdleMinutes,
	}
}

// Normalize fills in defaults and trims string fields.
func (c *Config) Normalize() {
	c.HubURL = strings.TrimSpace(c.HubURL)
	c.AuthToken = strings.TrimSpace(c.AuthToken)
	c.DeviceName = strings.TrimSpace(c.DeviceName)
	c.DeviceID = strings.TrimSpace(c.DeviceID)
	c.SourceID = strings.TrimSpace(c.SourceID)
	c.LastSyncAt = strings.TrimSpace(c.LastSyncAt)
	if c.DeviceName == "" {
		c.DeviceName = defaultDevice
	}
	if c.DefaultSinceDays < 0 {
		c.DefaultSinceDays = defaultSinceDays
	}
	if c.MaxWidth <= 0 {
		c.MaxWidth = defaultMaxWidth
	}
	if c.MaxWidth > 4096 {
		c.MaxWidth = 4096
	}
	if c.FrameCount <= 0 {
		c.FrameCount = defaultFrames
	}
	if c.FrameCount > 6 {
		c.FrameCount = 6
	}
	if c.KeepAliveIdleMinutes < 0 {
		c.KeepAliveIdleMinutes = defaultKeepAliveIdleMinutes
	} else if c.KeepAliveIdleMinutes > 240 {
		c.KeepAliveIdleMinutes = 240
	} else if c.KeepAliveIdleMinutes > 0 && c.KeepAliveIdleMinutes < 5 {
		c.KeepAliveIdleMinutes = 5
	}
	if len(c.SelectedAlbums) > 0 {
		seen := make(map[string]bool, len(c.SelectedAlbums))
		dedup := make([]string, 0, len(c.SelectedAlbums))
		for _, a := range c.SelectedAlbums {
			if seen[a] {
				continue
			}
			seen[a] = true
			dedup = append(dedup, a)
		}
		c.SelectedAlbums = dedup
	} else {
		c.SelectedAlbums = nil
	}
}

// ConfigPatch is a partial update to Config. Nil fields keep their old value.
type ConfigPatch struct {
	HubURL               *string   `json:"hub_url,omitempty"`
	AuthToken            *string   `json:"auth_token,omitempty"`
	DeviceName           *string   `json:"device_name,omitempty"`
	SourceID             *string   `json:"source_id,omitempty"`
	LastSyncAt           *string   `json:"last_sync_at,omitempty"`
	DefaultSinceDays     *int      `json:"default_since_days,omitempty"`
	MaxWidth             *int      `json:"max_width,omitempty"`
	FrameCount           *int      `json:"frame_count,omitempty"`
	SelectedAlbums       *[]string `json:"selected_albums,omitempty"`
	KeepAliveEnabled     *bool     `json:"keep_alive_enabled,omitempty"`
	KeepAwakeEnabled     *bool     `json:"keep_awake_enabled,omitempty"`
	KeepAliveIdleMinutes *int      `json:"keep_alive_idle_minutes,omitempty"`
}

// Apply merges non-nil fields into c.
func (p ConfigPatch) Apply(c *Config) {
	if p.HubURL != nil {
		c.HubURL = strings.TrimSpace(*p.HubURL)
	}
	if p.AuthToken != nil {
		c.AuthToken = strings.TrimSpace(*p.AuthToken)
	}
	if p.DeviceName != nil {
		c.DeviceName = strings.TrimSpace(*p.DeviceName)
	}
	if p.SourceID != nil {
		c.SourceID = strings.TrimSpace(*p.SourceID)
	}
	if p.LastSyncAt != nil {
		c.LastSyncAt = strings.TrimSpace(*p.LastSyncAt)
	}
	if p.DefaultSinceDays != nil {
		c.DefaultSinceDays = *p.DefaultSinceDays
	}
	if p.MaxWidth != nil {
		c.MaxWidth = *p.MaxWidth
	}
	if p.FrameCount != nil {
		c.FrameCount = *p.FrameCount
	}
	if p.SelectedAlbums != nil {
		c.SelectedAlbums = append([]string(nil), (*p.SelectedAlbums)...)
	}
	if p.KeepAliveEnabled != nil {
		c.KeepAliveEnabled = *p.KeepAliveEnabled
	}
	if p.KeepAwakeEnabled != nil {
		c.KeepAwakeEnabled = *p.KeepAwakeEnabled
	}
	if p.KeepAliveIdleMinutes != nil {
		c.KeepAliveIdleMinutes = *p.KeepAliveIdleMinutes
	}
}

// ConfigStore persists Config atomically at dataDir/mobile_config.json.
type ConfigStore struct {
	mu       sync.RWMutex
	dataDir  string
	path     string
	cfg      Config
	onChange func(old, next Config)
}

func (s *ConfigStore) setOnChange(fn func(old, next Config)) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

func newDeviceID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

// NewConfigStore opens or creates the config file in dataDir.
func NewConfigStore(dataDir string) (*ConfigStore, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("data dir is required")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	s := &ConfigStore{
		dataDir: dataDir,
		path:    filepath.Join(dataDir, "mobile_config.json"),
		cfg:     DefaultConfig(),
	}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		id, err := newDeviceID()
		if err != nil {
			return nil, fmt.Errorf("generate device id: %w", err)
		}
		s.cfg.DeviceID = id
		if err := s.writeLocked(s.cfg); err != nil {
			return nil, err
		}
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg := DefaultConfig()
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.Normalize()
	if cfg.DeviceID == "" {
		id, err := newDeviceID()
		if err != nil {
			return nil, fmt.Errorf("generate device id: %w", err)
		}
		cfg.DeviceID = id
		s.cfg = cfg.Clone()
		if err := s.writeLocked(s.cfg); err != nil {
			return nil, fmt.Errorf("persist device id: %w", err)
		}
		return s, nil
	}
	s.cfg = cfg.Clone()
	return s, nil
}

// DataDir returns the directory holding the config and local state files.
func (s *ConfigStore) DataDir() string { return s.dataDir }

// Path returns the config file path.
func (s *ConfigStore) Path() string { return s.path }

// Get returns a copy of the current config.
func (s *ConfigStore) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Clone()
}

// Set replaces and persists the config.
func (s *ConfigStore) Set(cfg Config) error {
	cfg = cfg.Clone()
	cfg.Normalize()
	s.mu.Lock()
	old := s.cfg.Clone()
	if cfg.DeviceID == "" && old.DeviceID != "" {
		cfg.DeviceID = old.DeviceID
	}
	if err := s.writeLocked(cfg); err != nil {
		s.mu.Unlock()
		return err
	}
	s.cfg = cfg.Clone()
	cb := s.onChange
	next := s.cfg.Clone()
	s.mu.Unlock()
	if cb != nil {
		cb(old, next)
	}
	return nil
}

// Update applies fn to a copy, persists it, and only then replaces the
// in-memory value. If fn or the write fails the old config stays intact.
func (s *ConfigStore) Update(fn func(*Config) error) error {
	s.mu.Lock()
	old := s.cfg.Clone()
	next := s.cfg.Clone()
	if err := fn(&next); err != nil {
		s.mu.Unlock()
		return err
	}
	next.Normalize()
	if old.DeviceID != "" {
		next.DeviceID = old.DeviceID
	}
	if err := s.writeLocked(next); err != nil {
		s.mu.Unlock()
		return err
	}
	s.cfg = next.Clone()
	cb := s.onChange
	out := s.cfg.Clone()
	s.mu.Unlock()
	if cb != nil {
		cb(old, out)
	}
	return nil
}

func (s *ConfigStore) writeLocked(cfg Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return atomicWriteFile(s.path, b, 0o600)
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
