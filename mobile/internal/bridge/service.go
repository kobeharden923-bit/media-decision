package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mp "media-decision/mobileapi/protocol"
)

// previewRecord remembers a successful preview frame upload so later syncs
// can tell the Hub that the preview already exists and avoid re-fetching
// frames from the phone library.
type previewRecord struct {
	Fingerprint         string `json:"fingerprint"`
	PreviewKey          string `json:"preview_key"`
	FrameCount          int    `json:"preview_frame_count"`
	RequestedFrameCount int    `json:"requested_frame_count,omitempty"`
}

// Bridge is the shared pure-Go mobile core behind both the HTTP bridge proxy
// and the mygo-bound service.
type Bridge struct {
	cfgStore *ConfigStore
	lib      PhotoLibrary

	transportMu sync.RWMutex
	transport   http.RoundTripper
	client      *http.Client
	proxyClient *http.Client

	statusMu   sync.Mutex
	status     SyncStatus
	cancelSync context.CancelFunc

	previewMu   sync.RWMutex
	previews    map[string]previewRecord
	previewPath string

	permMu     sync.Mutex
	permAsked  bool
	lastPerm   PermissionStatus
	thumbCache *localThumbCache

	eventMu        sync.Mutex
	eventSink      func(HubEvent)
	eventNotify    chan struct{}
	eventDone      chan struct{}
	eventConnected atomic.Bool

	mediaEndpointMu sync.Mutex
	mediaEndpoint   *MediaStreamEndpoint

	keepAliveMu           sync.Mutex
	lastActivityAt        time.Time
	idlePaused            bool
	lastKeepAliveState    KeepAliveState
	lastKeepAliveErr      string
	keepAlivePollInterval time.Duration
	keepAliveNow          func() time.Time

	networkPermMu     sync.Mutex
	networkPermission *NetworkPermissionState

	streamsMu     sync.Mutex
	activeStreams map[string]context.CancelFunc
	streamSem     chan struct{}

	deviceInfoMu     sync.Mutex
	deviceInfoLoaded bool
	deviceInfo       NativeDeviceInfo
	deviceInfoErr    error
}

func defaultTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// NewBridge creates a bridge with the given config store and photo library.
func NewBridge(cfgStore *ConfigStore, lib PhotoLibrary) *Bridge {
	if lib == nil {
		lib = NewMockPhotoLibrary()
	}
	b := &Bridge{
		cfgStore:       cfgStore,
		lib:            lib,
		status:         SyncStatus{Phase: "idle"},
		previews:       map[string]previewRecord{},
		previewPath:    filepath.Join(cfgStore.DataDir(), "mobile_preview_state.json"),
		thumbCache:     newLocalThumbCache(160, 8<<20),
		eventNotify:    make(chan struct{}, 1),
		activeStreams:  map[string]context.CancelFunc{},
		streamSem:      make(chan struct{}, 8),
		lastActivityAt: time.Now(),
	}
	cfgStore.setOnChange(func(old, next Config) {
		if old.HubURL != next.HubURL || old.AuthToken != next.AuthToken || old.SourceID != next.SourceID {
			b.notifyEventLoop()
		}
	})
	tr := defaultTransport()
	b.setTransport(tr)
	b.loadPreviewState()
	return b
}

// SetHTTPTransport replaces the transport used for Hub calls and proxying.
// It is intended for tests (in-process handler transport) and must be called
// before starting work.
func (b *Bridge) SetHTTPTransport(rt http.RoundTripper) {
	if rt == nil {
		rt = defaultTransport()
	}
	b.setTransport(rt)
}

func (b *Bridge) setTransport(rt http.RoundTripper) {
	b.transportMu.Lock()
	b.transport = rt
	b.client = &http.Client{Transport: rt}
	b.proxyClient = &http.Client{Transport: rt}
	b.transportMu.Unlock()
}

func (b *Bridge) httpClient() *http.Client {
	b.transportMu.RLock()
	defer b.transportMu.RUnlock()
	return b.client
}

func (b *Bridge) proxyHTTPClient() *http.Client {
	b.transportMu.RLock()
	defer b.transportMu.RUnlock()
	return b.proxyClient
}

func (b *Bridge) currentTransport() http.RoundTripper {
	b.transportMu.RLock()
	defer b.transportMu.RUnlock()
	return b.transport
}

// Config returns a copy of the current config.
func (b *Bridge) Config() Config { return b.cfgStore.Get() }

// UpdateConfig merges patch, persists it, and returns the new config. When
// HubURL changes the old SourceID is cleared (unless explicitly replaced) and
// the local preview state for the previous Hub is reset.
func (b *Bridge) UpdateConfig(patch ConfigPatch) (Config, error) {
	oldCfg := b.cfgStore.Get()
	hubChanged := false
	err := b.cfgStore.Update(func(c *Config) error {
		oldURL := strings.TrimRight(strings.TrimSpace(c.HubURL), "/")
		oldDeviceID := c.DeviceID
		patch.Apply(c)
		if oldDeviceID != "" {
			c.DeviceID = oldDeviceID
		}
		newURL := strings.TrimRight(strings.TrimSpace(c.HubURL), "/")
		if patch.HubURL != nil && oldURL != newURL {
			hubChanged = true
			if patch.SourceID == nil {
				c.SourceID = ""
			}
			c.LastSyncAt = ""
		}
		return nil
	})
	if err != nil {
		return Config{}, err
	}
	if hubChanged {
		b.resetPreviewState()
	}
	nextCfg := b.cfgStore.Get()
	if patch.KeepAliveEnabled != nil || patch.KeepAwakeEnabled != nil || patch.KeepAliveIdleMinutes != nil ||
		patch.HubURL != nil || patch.AuthToken != nil || patch.SourceID != nil ||
		oldCfg.KeepAliveEnabled != nextCfg.KeepAliveEnabled ||
		oldCfg.KeepAwakeEnabled != nextCfg.KeepAwakeEnabled ||
		oldCfg.KeepAliveIdleMinutes != nextCfg.KeepAliveIdleMinutes {
		b.markActivity()
		b.SyncKeepAlive(context.Background())
	}
	return nextCfg, nil
}

// StatusResponse is returned by GET /_mobile/status.
type StatusResponse struct {
	Configured          bool                   `json:"configured"`
	HubURL              string                 `json:"hub_url"`
	AuthTokenSet        bool                   `json:"auth_token_set"`
	AuthTokenMasked     string                 `json:"auth_token_masked,omitempty"`
	DeviceName          string                 `json:"device_name"`
	DeviceID            string                 `json:"device_id"`
	SourceID            string                 `json:"source_id"`
	LastSyncAt          string                 `json:"last_sync_at,omitempty"`
	DefaultSinceDays    int                    `json:"default_since_days"`
	MaxWidth            int                    `json:"max_width"`
	FrameCount          int                    `json:"frame_count"`
	SelectedAlbums      []string               `json:"selected_albums"`
	Platform            string                 `json:"platform,omitempty"`
	KeepAlive           KeepAliveStatus        `json:"keep_alive"`
	NetworkPermission   NetworkPermissionState `json:"network_permission"`
	Sync                SyncStatus             `json:"sync"`
	PendingDeletesCount int                    `json:"pending_deletes_count"`
}

func maskToken(token string) string {
	if token == "" {
		return ""
	}
	if len(token) <= 4 {
		return "••••"
	}
	return "••••" + token[len(token)-4:]
}

func isDefaultDeviceName(name string) bool {
	n := strings.TrimSpace(name)
	return n == "" || n == defaultDevice
}

// nativeDeviceInfo caches the optional native device-info provider result so
// the native plugin is queried at most once per Bridge instance.
func (b *Bridge) nativeDeviceInfo(ctx context.Context) (NativeDeviceInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	b.deviceInfoMu.Lock()
	defer b.deviceInfoMu.Unlock()
	if b.deviceInfoLoaded {
		return b.deviceInfo, b.deviceInfoErr
	}
	b.deviceInfoLoaded = true
	provider, ok := b.lib.(DeviceInfoProvider)
	if !ok || provider == nil {
		return NativeDeviceInfo{}, nil
	}
	info, err := provider.DeviceInfo(ctx)
	b.deviceInfo = info
	b.deviceInfoErr = err
	return info, err
}

// ensureDefaultDeviceName fills the default placeholder device name with the
// real native model name once and persists it. Custom user names are kept.
func (b *Bridge) ensureDefaultDeviceName(ctx context.Context, cfg Config) (Config, error) {
	if !isDefaultDeviceName(cfg.DeviceName) {
		return cfg, nil
	}
	info, err := b.nativeDeviceInfo(ctx)
	if err != nil {
		return cfg, nil
	}
	name := strings.TrimSpace(info.Name)
	if name == "" || strings.TrimSpace(cfg.DeviceName) == name {
		return cfg, nil
	}
	return b.UpdateConfig(ConfigPatch{DeviceName: &name})
}

func (b *Bridge) deviceInfoPayload(ctx context.Context, cfg Config) map[string]any {
	info, _ := b.nativeDeviceInfo(ctx)
	platform := strings.TrimSpace(info.Platform)
	if platform == "" {
		platform = "mobile"
	}
	return map[string]any{
		"app":       "decision-studio",
		"platform":  platform,
		"name":      cfg.DeviceName,
		"model":     info.Model,
		"device_id": cfg.DeviceID,
	}
}

// Status builds the sanitized status payload for the mobile UI.
func (b *Bridge) Status(ctx context.Context) StatusResponse {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := b.cfgStore.Get()
	if updated, err := b.ensureDefaultDeviceName(ctx, cfg); err == nil {
		cfg = updated
	}
	selectedAlbums := make([]string, len(cfg.SelectedAlbums))
	copy(selectedAlbums, cfg.SelectedAlbums)
	info, _ := b.nativeDeviceInfo(ctx)
	resp := StatusResponse{
		Configured:        strings.TrimSpace(cfg.HubURL) != "",
		HubURL:            cfg.HubURL,
		AuthTokenSet:      cfg.AuthToken != "",
		AuthTokenMasked:   maskToken(cfg.AuthToken),
		DeviceName:        cfg.DeviceName,
		DeviceID:          cfg.DeviceID,
		SourceID:          cfg.SourceID,
		LastSyncAt:        cfg.LastSyncAt,
		DefaultSinceDays:  cfg.DefaultSinceDays,
		MaxWidth:          cfg.MaxWidth,
		FrameCount:        cfg.FrameCount,
		SelectedAlbums:    selectedAlbums,
		Platform:          strings.TrimSpace(info.Platform),
		KeepAlive:         b.keepAliveStatus(ctx),
		NetworkPermission: b.networkPermissionStatus(ctx),
		Sync:              b.SyncStatus(),
	}
	if strings.TrimSpace(cfg.HubURL) != "" {
		pctx := ctx
		var cancel context.CancelFunc
		if _, ok := ctx.Deadline(); !ok {
			pctx, cancel = context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
		}
		if pending, err := b.GetPendingDeletes(pctx); err == nil {
			resp.PendingDeletesCount = pending.Count
		}
	}
	return resp
}

// TestHubResult is returned by TestHub.
type TestHubResult struct {
	OK           bool   `json:"ok"`
	HubURL       string `json:"hub_url"`
	Status       int    `json:"status"`
	SourcesCount int    `json:"sources_count"`
	Version      string `json:"version,omitempty"`
	LatencyMs    int64  `json:"latency_ms"`
	Message      string `json:"message"`
}

// TestHub checks /health and /api/v1/sources with an optional config patch
// without persisting it.
func (b *Bridge) TestHub(ctx context.Context, patch *ConfigPatch) (TestHubResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := b.cfgStore.Get()
	if patch != nil {
		patch.Apply(&cfg)
	}
	cfg.Normalize()
	res := TestHubResult{HubURL: cfg.HubURL}
	if strings.TrimSpace(cfg.HubURL) == "" {
		return res, errors.New("尚未配置 Hub 地址")
	}
	start := time.Now()
	resp, err := b.hubRequest(ctx, cfg, http.MethodGet, "/health", nil, "")
	if err != nil {
		msg := fmt.Errorf("连接 Hub 失败: %w", err)
		if hint := b.NetworkPermissionErrorHint(ctx, err); hint != "" {
			return res, fmt.Errorf("%w；%s", msg, hint)
		}
		return res, msg
	}
	healthBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if readErr != nil {
		return res, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return res, fmt.Errorf("Hub /health -> HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(healthBody)))
	}
	var health struct {
		OK      bool   `json:"ok"`
		Version string `json:"version"`
	}
	_ = json.Unmarshal(healthBody, &health)

	var sources []mp.Source
	if err := b.hubJSONWithConfig(ctx, cfg, http.MethodGet, "/api/v1/sources", nil, &sources); err != nil {
		return res, err
	}
	res.OK = true
	res.Status = http.StatusOK
	res.SourcesCount = len(sources)
	res.Version = health.Version
	res.LatencyMs = time.Since(start).Milliseconds()
	res.Message = "连接成功"
	return res, nil
}

func (b *Bridge) hubRequest(ctx context.Context, cfg Config, method, path string, body []byte, contentType string) (*http.Response, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
	if base == "" {
		return nil, errors.New("尚未配置 Hub 地址")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("Hub 地址无效: %s", cfg.HubURL)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rdr)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if cfg.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	}
	return b.httpClient().Do(req)
}

func hubErrorMessage(data []byte, fallback string) string {
	var env mp.ErrorEnvelope
	if json.Unmarshal(data, &env) == nil && env.Error.Message != "" {
		return env.Error.Message
	}
	if trimmed := strings.TrimSpace(string(data)); trimmed != "" {
		return trimmed
	}
	return fallback
}

type hubHTTPError struct {
	Method  string
	Path    string
	Status  int
	Type    string
	Message string
}

func (e *hubHTTPError) Error() string {
	return fmt.Sprintf("Hub %s %s -> HTTP %d: %s", e.Method, e.Path, e.Status, e.Message)
}

func isSourceDeviceMismatchError(err error) bool {
	var he *hubHTTPError
	return errors.As(err, &he) && he.Status == http.StatusConflict && he.Type == "source_device_mismatch"
}

func (b *Bridge) hubRequestBytes(ctx context.Context, cfg Config, method, path string, body []byte, contentType string, out any) error {
	resp, err := b.hubRequest(ctx, cfg, method, path, body, contentType)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := hubErrorMessage(data, http.StatusText(resp.StatusCode))
		var env mp.ErrorEnvelope
		typ := ""
		if json.Unmarshal(data, &env) == nil {
			if env.Error.Message != "" {
				msg = env.Error.Message
			}
			typ = strings.TrimSpace(env.Error.Type)
		}
		return &hubHTTPError{Method: method, Path: path, Status: resp.StatusCode, Type: typ, Message: msg}
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode Hub response: %w", err)
		}
	}
	return nil
}

func (b *Bridge) hubJSONWithConfig(ctx context.Context, cfg Config, method, path string, reqBody any, out any) error {
	var body []byte
	contentType := ""
	if reqBody != nil {
		var err error
		body, err = json.Marshal(reqBody)
		if err != nil {
			return err
		}
		contentType = "application/json"
	}
	return b.hubRequestBytes(ctx, cfg, method, path, body, contentType, out)
}

func (b *Bridge) hubJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	return b.hubJSONWithConfig(ctx, b.cfgStore.Get(), method, path, reqBody, out)
}

// --- preview record persistence ---

func (b *Bridge) previewRecord(sourceID, assetKey string) (previewRecord, bool) {
	b.previewMu.RLock()
	defer b.previewMu.RUnlock()
	rec, ok := b.previews[previewStateKey(sourceID, assetKey)]
	return rec, ok
}

func (b *Bridge) hasPreview(sourceID, assetKey, fingerprint string) bool {
	rec, ok := b.previewRecord(sourceID, assetKey)
	return ok && rec.Fingerprint == fingerprint && rec.PreviewKey != "" && rec.FrameCount > 0
}

func (b *Bridge) savePreviewRecord(sourceID, assetKey string, rec previewRecord) {
	b.previewMu.Lock()
	defer b.previewMu.Unlock()
	b.previews[previewStateKey(sourceID, assetKey)] = rec
}

func previewStateKey(sourceID, assetKey string) string {
	return sourceID + "|" + assetKey
}

func (b *Bridge) loadPreviewState() {
	data, err := os.ReadFile(b.previewPath)
	if err != nil {
		return
	}
	var m map[string]previewRecord
	if json.Unmarshal(data, &m) == nil && m != nil {
		b.previews = m
	}
}

func (b *Bridge) savePreviewState() {
	b.previewMu.RLock()
	data, err := json.MarshalIndent(b.previews, "", "  ")
	b.previewMu.RUnlock()
	if err != nil {
		return
	}
	data = append(data, '\n')
	_ = atomicWriteFile(b.previewPath, data, 0o600)
}

func (b *Bridge) resetPreviewState() {
	b.previewMu.Lock()
	b.previews = map[string]previewRecord{}
	b.previewMu.Unlock()
	_ = os.Remove(b.previewPath)
}

// MobileService is bound into the MyGo shell via mygo.Bind and shares the same
// Bridge instance as the /_mobile/* HTTP endpoints.
type MobileService struct {
	Bridge *Bridge
}

func (s *MobileService) Status(ctx context.Context) StatusResponse {
	return s.Bridge.Status(ctx)
}

func (s *MobileService) SaveConfig(ctx context.Context, patch ConfigPatch) (StatusResponse, error) {
	if _, err := s.Bridge.UpdateConfig(patch); err != nil {
		return StatusResponse{}, err
	}
	return s.Bridge.Status(ctx), nil
}

func (s *MobileService) TestHub(ctx context.Context, patch ConfigPatch) (TestHubResult, error) {
	return s.Bridge.TestHub(ctx, &patch)
}

func (s *MobileService) StartSync(ctx context.Context, sinceDays *int) (SyncStatus, error) {
	return s.Bridge.StartSync(SyncOptions{SinceDays: sinceDays})
}

func (s *MobileService) CancelSync(ctx context.Context) SyncStatus {
	return s.Bridge.CancelSync()
}

func (s *MobileService) PendingDeletes(ctx context.Context) (PendingDeletes, error) {
	return s.Bridge.GetPendingDeletes(ctx)
}

func (s *MobileService) ExecutePendingDeletes(ctx context.Context) (DeleteExecutionResult, error) {
	return s.Bridge.ExecutePendingDeletes(ctx)
}

// formatFloat is a tiny helper used by multipart frame upload.
func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}
