package bridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	mp "media-decision/mobileapi/protocol"
)

// PermissionStatus is the photo library permission state.
type PermissionStatus string

const (
	PermissionAuthorized PermissionStatus = "authorized"
	PermissionLimited    PermissionStatus = "limited"
	PermissionDenied     PermissionStatus = "denied"
)

// Trash outcome statuses.
const (
	TrashStatusConfirmedDeleted = "confirmed_deleted"
	TrashStatusCancelled        = "cancelled"
	TrashStatusFailed           = "failed"

	// Short aliases kept for readability in callers/tests.
	TrashConfirmedDeleted = TrashStatusConfirmedDeleted
	TrashCancelled        = TrashStatusCancelled
	TrashFailed           = TrashStatusFailed
)

// ScanRequest is a paginated metadata scan request.
type ScanRequest struct {
	SinceTimestamp int64
	Offset         int
	Limit          int
	Albums         []string
}

// NativeAlbum summarizes one device photo/video album.
type NativeAlbum struct {
	Name           string `json:"name"`
	Count          int    `json:"count"`
	CoverLocalID   string `json:"cover_local_id,omitempty"`
	CoverMediaType string `json:"cover_media_type,omitempty"`
	LatestTakenAt  int64  `json:"latest_taken_at,omitempty"`
}

// AlbumLister is an optional PhotoLibrary extension that returns device albums.
type AlbumLister interface {
	ListAlbums(ctx context.Context) ([]NativeAlbum, error)
}

// NativeAsset is one phone photo-library asset.
type NativeAsset struct {
	LocalID   string  `json:"local_id"`
	Filename  string  `json:"filename"`
	AlbumName string  `json:"album_name"`
	MediaType string  `json:"media_type"`
	Size      int64   `json:"size"`
	TakenAt   int64   `json:"taken_at"`
	Width     int     `json:"width"`
	Height    int     `json:"height"`
	Duration  float64 `json:"duration"`
}

// ScanPage is one page of scanned assets.
type ScanPage struct {
	Items   []NativeAsset `json:"items"`
	HasMore bool          `json:"has_more"`
}

// FramesRequest asks the native layer for preview frames.
type FramesRequest struct {
	LocalID   string `json:"local_id"`
	MediaType string `json:"media_type"`
	MaxWidth  int    `json:"max_width"`
	Count     int    `json:"count"`
}

// TrashOutcome is the result for one asset move-to-trash attempt.
type TrashOutcome struct {
	LocalID string `json:"local_id"`
	Status  string `json:"status"`
	Error   string `json:"error,omitempty"`
}

// MediaStreamEndpoint is the local loopback streaming server endpoint started
// by the native photo library plugin.
type MediaStreamEndpoint struct {
	BaseURL string `json:"base_url"`
	Token   string `json:"token"`
}

// MediaStreamProvider is an optional PhotoLibrary extension that exposes a
// token-protected 127.0.0.1 HTTP Range streaming server for original media.
type MediaStreamProvider interface {
	StartMediaServer(ctx context.Context) (MediaStreamEndpoint, error)
}

// MediaStreamRestarter is an optional PhotoLibrary extension that forces the
// native plugin to tear down a potentially reclaimed loopback socket and bind
// a fresh listening port before retrying a failed local stream request.
type MediaStreamRestarter interface {
	RestartMediaServer(ctx context.Context) (MediaStreamEndpoint, error)
}

// NativeDeviceInfo describes the phone's native model identity.
type NativeDeviceInfo struct {
	Name         string `json:"name"`
	Model        string `json:"model"`
	Manufacturer string `json:"manufacturer"`
	Platform     string `json:"platform"`
}

// DeviceInfoProvider is an optional PhotoLibrary extension that reports the
// native device model information used for the default mobile source name and
// device_info payload.
type DeviceInfoProvider interface {
	DeviceInfo(ctx context.Context) (NativeDeviceInfo, error)
}

// PhotoLibrary abstracts iOS Photos / Android MediaStore access.
type PhotoLibrary interface {
	RequestPermission(ctx context.Context) (PermissionStatus, error)
	ScanAssets(ctx context.Context, req ScanRequest) (ScanPage, error)
	GetFrames(ctx context.Context, req FramesRequest) ([][]byte, float64, error)
	TrashAssets(ctx context.Context, localIDs []string) ([]TrashOutcome, error)
}

// NetworkPermissionState is the network permission / connectivity snapshot
// reported by the native plugin and returned in /_mobile/status.
type NetworkPermissionState struct {
	Status             string `json:"status"`
	CellularRestricted bool   `json:"cellularRestricted"`
	LocalNetworkDenied bool   `json:"localNetworkDenied"`
	WifiConnected      bool   `json:"wifiConnected"`
	PathSatisfied      bool   `json:"pathSatisfied"`
	Detail             string `json:"detail,omitempty"`
}

// NetworkPermissionProvider is an optional PhotoLibrary extension implemented
// by the native iOS/Android plugins and MockPhotoLibrary.
type NetworkPermissionProvider interface {
	CheckNetworkPermission(ctx context.Context, probe bool) (NetworkPermissionState, error)
	OpenAppSettings(ctx context.Context) error
}

// MockPhotoLibrary is a thread-safe in-memory PhotoLibrary for tests and the
// desktop fallback build.
type MockPhotoLibrary struct {
	mu            sync.Mutex
	assets        []NativeAsset
	permission    PermissionStatus
	getFramesCall int
	getByID       map[string]int
	scanCall      int
	customFrames  map[string][][]byte
	customDur     map[string]float64
	frameErrors   map[string]error
	trashOutcomes map[string]TrashOutcome
	trashErr      error
	trashCalls    [][]string
	trashed       map[string]bool
	framesReqs    []FramesRequest
	scanReqs      []ScanRequest

	customMedia map[string][]byte
	customMime  map[string]string

	streamMu       sync.Mutex
	streamEndpoint *MediaStreamEndpoint
	streamServer   *http.Server
	streamListener net.Listener

	deviceInfo      NativeDeviceInfo
	deviceInfoErr   error
	deviceInfoCalls int

	keepAliveCalls    []KeepAliveOptions
	keepAliveState    KeepAliveState
	keepAliveErr      error
	batteryOptCalls   int
	batteryOptErr     error
	batteryOptIgnored bool

	networkPermissionState NetworkPermissionState
	networkPermissionCalls int
	networkProbeCalls      int
	networkPermissionErr   error
	openSettingsCalls      int
	openSettingsErr        error
}

var _ AlbumLister = (*MockPhotoLibrary)(nil)
var _ MediaStreamProvider = (*MockPhotoLibrary)(nil)
var _ DeviceInfoProvider = (*MockPhotoLibrary)(nil)
var _ KeepAliveProvider = (*MockPhotoLibrary)(nil)
var _ NetworkPermissionProvider = (*MockPhotoLibrary)(nil)

// NewMockPhotoLibrary creates a mock library with authorized permission.
func NewMockPhotoLibrary(assets ...NativeAsset) *MockPhotoLibrary {
	m := &MockPhotoLibrary{
		permission:             PermissionAuthorized,
		getByID:                map[string]int{},
		customFrames:           map[string][][]byte{},
		customDur:              map[string]float64{},
		frameErrors:            map[string]error{},
		trashOutcomes:          map[string]TrashOutcome{},
		trashed:                map[string]bool{},
		customMedia:            map[string][]byte{},
		customMime:             map[string]string{},
		keepAliveState:         KeepAliveState{NotificationGranted: true},
		networkPermissionState: defaultNetworkPermissionState(),
	}
	m.assets = append(m.assets, assets...)
	return m
}

func (m *MockPhotoLibrary) DeviceInfo(ctx context.Context) (NativeDeviceInfo, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return NativeDeviceInfo{}, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deviceInfoCalls++
	if m.deviceInfoErr != nil {
		return NativeDeviceInfo{}, m.deviceInfoErr
	}
	return m.deviceInfo, nil
}

func (m *MockPhotoLibrary) RequestPermission(ctx context.Context) (PermissionStatus, error) {
	if err := ctx.Err(); err != nil {
		return PermissionDenied, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.permission, nil
}

func (m *MockPhotoLibrary) ScanAssets(ctx context.Context, req ScanRequest) (ScanPage, error) {
	if err := ctx.Err(); err != nil {
		return ScanPage{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scanCall++
	m.scanReqs = append(m.scanReqs, ScanRequest{
		SinceTimestamp: req.SinceTimestamp,
		Offset:         req.Offset,
		Limit:          req.Limit,
		Albums:         append([]string(nil), req.Albums...),
	})
	var albumFilter map[string]bool
	if len(req.Albums) > 0 {
		albumFilter = make(map[string]bool, len(req.Albums))
		for _, a := range req.Albums {
			albumFilter[a] = true
		}
	}
	filtered := make([]NativeAsset, 0, len(m.assets))
	for _, a := range m.assets {
		if m.trashed[a.LocalID] {
			continue
		}
		if req.SinceTimestamp > 0 && a.TakenAt < req.SinceTimestamp {
			continue
		}
		if albumFilter != nil && !albumFilter[a.AlbumName] {
			continue
		}
		filtered = append(filtered, a)
	}
	offset := req.Offset
	if offset < 0 {
		offset = 0
	}
	if offset > len(filtered) {
		offset = len(filtered)
	}
	limit := req.Limit
	if limit <= 0 {
		limit = len(filtered) - offset
	}
	end := offset + limit
	if end > len(filtered) {
		end = len(filtered)
	}
	items := append([]NativeAsset(nil), filtered[offset:end]...)
	return ScanPage{Items: items, HasMore: end < len(filtered)}, nil
}

// ListAlbums groups active mock assets by AlbumName.
func (m *MockPhotoLibrary) ListAlbums(ctx context.Context) ([]NativeAlbum, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	byName := map[string]*NativeAlbum{}
	for _, a := range m.assets {
		if m.trashed[a.LocalID] {
			continue
		}
		alb, ok := byName[a.AlbumName]
		if !ok {
			byName[a.AlbumName] = &NativeAlbum{
				Name:           a.AlbumName,
				Count:          1,
				CoverLocalID:   a.LocalID,
				CoverMediaType: a.MediaType,
				LatestTakenAt:  a.TakenAt,
			}
			continue
		}
		alb.Count++
		if a.TakenAt > alb.LatestTakenAt {
			alb.LatestTakenAt = a.TakenAt
			alb.CoverLocalID = a.LocalID
			alb.CoverMediaType = a.MediaType
		}
	}
	out := make([]NativeAlbum, 0, len(byName))
	for _, alb := range byName {
		out = append(out, *alb)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].LatestTakenAt != out[j].LatestTakenAt {
			return out[i].LatestTakenAt > out[j].LatestTakenAt
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (m *MockPhotoLibrary) GetFrames(ctx context.Context, req FramesRequest) ([][]byte, float64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getFramesCall++
	m.getByID[req.LocalID]++
	m.framesReqs = append(m.framesReqs, req)
	if err := m.frameErrors[req.LocalID]; err != nil {
		return nil, 0, err
	}
	idx := -1
	for i := range m.assets {
		if m.assets[i].LocalID == req.LocalID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, 0, fmt.Errorf("mock: asset %q not found", req.LocalID)
	}
	a := m.assets[idx]
	if custom, ok := m.customFrames[req.LocalID]; ok {
		dur := m.customDur[req.LocalID]
		out := make([][]byte, len(custom))
		for i := range custom {
			out[i] = append([]byte(nil), custom[i]...)
		}
		return out, dur, nil
	}
	mediaType := req.MediaType
	if mediaType == "" {
		mediaType = a.MediaType
	}
	count := 1
	if mediaType == mp.MediaTypeVideo {
		count = req.Count
		if count <= 0 {
			count = 1
		}
		if count > 6 {
			count = 6
		}
	}
	frames := make([][]byte, 0, count)
	for i := 0; i < count; i++ {
		payload := fmt.Sprintf("mock-jpeg:%s:%s:%d:%d", req.LocalID, mediaType, i, req.MaxWidth)
		frame := make([]byte, 0, len(payload)+6)
		frame = append(frame, 0xFF, 0xD8, 0xFF, 0xE0)
		frame = append(frame, []byte(payload)...)
		frame = append(frame, 0xFF, 0xD9)
		frames = append(frames, frame)
	}
	dur := a.Duration
	if dur == 0 {
		if v, ok := m.customDur[req.LocalID]; ok {
			dur = v
		}
	}
	return frames, dur, nil
}

func (m *MockPhotoLibrary) TrashAssets(ctx context.Context, localIDs []string) ([]TrashOutcome, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	batch := append([]string(nil), localIDs...)
	m.trashCalls = append(m.trashCalls, batch)
	if m.trashErr != nil {
		return nil, m.trashErr
	}
	known := make(map[string]bool, len(m.assets))
	for _, a := range m.assets {
		known[a.LocalID] = true
	}
	out := make([]TrashOutcome, 0, len(localIDs))
	for _, id := range localIDs {
		if override, ok := m.trashOutcomes[id]; ok {
			outcome := override
			outcome.LocalID = id
			if outcome.Status == "" {
				outcome.Status = TrashStatusFailed
			}
			if outcome.Status == TrashStatusConfirmedDeleted {
				m.trashed[id] = true
			}
			out = append(out, outcome)
			continue
		}
		if !known[id] {
			out = append(out, TrashOutcome{LocalID: id, Status: TrashStatusFailed, Error: "asset not found"})
			continue
		}
		m.trashed[id] = true
		out = append(out, TrashOutcome{LocalID: id, Status: TrashStatusConfirmedDeleted})
	}
	return out, nil
}

// --- test / desktop helpers ---

func (m *MockPhotoLibrary) SetDeviceInfo(info NativeDeviceInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deviceInfo = info
}

func (m *MockPhotoLibrary) SetDeviceInfoError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deviceInfoErr = err
}

func (m *MockPhotoLibrary) DeviceInfoCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deviceInfoCalls
}

func (m *MockPhotoLibrary) SetPermission(p PermissionStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.permission = p
}

func (m *MockPhotoLibrary) AddAsset(a NativeAsset) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.assets = append(m.assets, a)
}

func (m *MockPhotoLibrary) SetAssets(assets []NativeAsset) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.assets = append([]NativeAsset(nil), assets...)
	m.trashed = map[string]bool{}
}

func (m *MockPhotoLibrary) RemoveAsset(localID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.assets[:0]
	for _, a := range m.assets {
		if a.LocalID != localID {
			out = append(out, a)
		}
	}
	m.assets = out
}

func (m *MockPhotoLibrary) Assets() []NativeAsset {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]NativeAsset, 0, len(m.assets))
	for _, a := range m.assets {
		if !m.trashed[a.LocalID] {
			out = append(out, a)
		}
	}
	return out
}

func (m *MockPhotoLibrary) SetFrames(localID string, frames [][]byte, duration float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.customFrames[localID] = frames
	m.customDur[localID] = duration
}

func (m *MockPhotoLibrary) SetFramesError(localID string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		delete(m.frameErrors, localID)
		return
	}
	m.frameErrors[localID] = err
}

func (m *MockPhotoLibrary) SetTrashOutcome(localID, status, errMsg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.trashOutcomes[localID] = TrashOutcome{LocalID: localID, Status: status, Error: errMsg}
}

func (m *MockPhotoLibrary) SetTrashError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.trashErr = err
}

func (m *MockPhotoLibrary) GetFramesCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getFramesCall
}

func (m *MockPhotoLibrary) GetFramesCallsFor(localID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getByID[localID]
}

func (m *MockPhotoLibrary) FramesRequests() []FramesRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]FramesRequest(nil), m.framesReqs...)
}

func (m *MockPhotoLibrary) ScanCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scanCall
}

func (m *MockPhotoLibrary) ScanRequests() []ScanRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ScanRequest(nil), m.scanReqs...)
}

func (m *MockPhotoLibrary) TrashCalls() [][]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]string, len(m.trashCalls))
	for i := range m.trashCalls {
		out[i] = append([]string(nil), m.trashCalls[i]...)
	}
	return out
}

func (m *MockPhotoLibrary) ResetCounters() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getFramesCall = 0
	m.getByID = map[string]int{}
	m.scanCall = 0
	m.trashCalls = nil
	m.framesReqs = nil
	m.scanReqs = nil
	m.networkPermissionCalls = 0
	m.networkProbeCalls = 0
	m.openSettingsCalls = 0
}

// StartMediaServer starts an in-process 127.0.0.1 loopback HTTP server serving
// mock original media with Range/HEAD support and X-Stream-Token validation.
func (m *MockPhotoLibrary) StartMediaServer(ctx context.Context) (MediaStreamEndpoint, error) {
	if err := ctx.Err(); err != nil {
		return MediaStreamEndpoint{}, err
	}
	m.streamMu.Lock()
	defer m.streamMu.Unlock()
	if m.streamEndpoint != nil {
		return *m.streamEndpoint, nil
	}
	var tok [16]byte
	if _, err := rand.Read(tok[:]); err != nil {
		return MediaStreamEndpoint{}, err
	}
	token := hex.EncodeToString(tok[:])
	mux := http.NewServeMux()
	mux.HandleFunc("/media", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Header.Get("X-Stream-Token") != token && r.URL.Query().Get("token") != token {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		localID := r.URL.Query().Get("localId")
		m.mu.Lock()
		var data []byte
		filename := localID
		mimeType := ""
		found := false
		for _, a := range m.assets {
			if a.LocalID == localID {
				found = true
				filename = a.Filename
				if strings.EqualFold(a.MediaType, mp.MediaTypeVideo) {
					mimeType = "video/mp4"
				} else {
					mimeType = "image/jpeg"
				}
				break
			}
		}
		if found {
			if custom, ok := m.customMedia[localID]; ok {
				data = append([]byte(nil), custom...)
			} else {
				data = []byte("mock-media:" + localID)
			}
			if cm := m.customMime[localID]; cm != "" {
				mimeType = cm
			}
		}
		m.mu.Unlock()
		if !found {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if filename == "" {
			filename = localID
		}
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		w.Header().Set("Content-Type", mimeType)
		w.Header().Set("Accept-Ranges", "bytes")
		http.ServeContent(w, r, filename, time.Time{}, bytes.NewReader(data))
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return MediaStreamEndpoint{}, err
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	ep := MediaStreamEndpoint{BaseURL: "http://" + ln.Addr().String(), Token: token}
	m.streamEndpoint = &ep
	m.streamServer = srv
	m.streamListener = ln
	return ep, nil
}

// Close stops the mock loopback streaming server.
func (m *MockPhotoLibrary) Close() {
	m.streamMu.Lock()
	srv := m.streamServer
	ln := m.streamListener
	m.streamEndpoint = nil
	m.streamServer = nil
	m.streamListener = nil
	m.streamMu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	if ln != nil {
		_ = ln.Close()
	}
}

func (m *MockPhotoLibrary) SetMediaData(localID string, data []byte, mimeType string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.customMedia[localID] = append([]byte(nil), data...)
	if mimeType != "" {
		m.customMime[localID] = mimeType
	}
}

// NowUnix is a small helper shared by callers generating timestamps.
func NowUnix() int64 { return time.Now().Unix() }

// --- KeepAliveProvider mock methods ---

func (m *MockPhotoLibrary) SetKeepAlive(ctx context.Context, opts KeepAliveOptions) (KeepAliveState, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return KeepAliveState{}, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keepAliveCalls = append(m.keepAliveCalls, opts)
	if m.keepAliveErr != nil {
		return m.keepAliveState, m.keepAliveErr
	}
	m.keepAliveState.KeepAliveActive = opts.Enabled
	m.keepAliveState.KeepAwakeActive = opts.KeepAwake
	m.keepAliveState.BatteryOptimizationIgnored = m.batteryOptIgnored
	return m.keepAliveState, nil
}

func (m *MockPhotoLibrary) GetKeepAliveState(ctx context.Context) (KeepAliveState, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return KeepAliveState{}, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.keepAliveState
	st.BatteryOptimizationIgnored = m.batteryOptIgnored
	return st, nil
}

func (m *MockPhotoLibrary) RequestIgnoreBatteryOptimizations(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.batteryOptCalls++
	if m.batteryOptErr != nil {
		return m.batteryOptErr
	}
	m.batteryOptIgnored = true
	m.keepAliveState.BatteryOptimizationIgnored = true
	return nil
}

func (m *MockPhotoLibrary) KeepAliveCalls() []KeepAliveOptions {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]KeepAliveOptions, len(m.keepAliveCalls))
	copy(out, m.keepAliveCalls)
	return out
}

func (m *MockPhotoLibrary) LastKeepAliveCall() (KeepAliveOptions, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.keepAliveCalls) == 0 {
		return KeepAliveOptions{}, false
	}
	return m.keepAliveCalls[len(m.keepAliveCalls)-1], true
}

func (m *MockPhotoLibrary) ResetKeepAliveCalls() {
	m.mu.Lock()
	m.keepAliveCalls = nil
	m.batteryOptCalls = 0
	m.mu.Unlock()
}

func (m *MockPhotoLibrary) SetKeepAliveError(err error) {
	m.mu.Lock()
	m.keepAliveErr = err
	m.mu.Unlock()
}

func (m *MockPhotoLibrary) SetBatteryOptimizationIgnored(v bool) {
	m.mu.Lock()
	m.batteryOptIgnored = v
	m.keepAliveState.BatteryOptimizationIgnored = v
	m.mu.Unlock()
}

func (m *MockPhotoLibrary) SetBatteryOptError(err error) {
	m.mu.Lock()
	m.batteryOptErr = err
	m.mu.Unlock()
}

func (m *MockPhotoLibrary) BatteryOptCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.batteryOptCalls
}

// --- NetworkPermissionProvider mock methods ---

func (m *MockPhotoLibrary) CheckNetworkPermission(ctx context.Context, probe bool) (NetworkPermissionState, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return NetworkPermissionState{}, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.networkPermissionCalls++
	if probe {
		m.networkProbeCalls++
	}
	if m.networkPermissionErr != nil {
		return m.networkPermissionState, m.networkPermissionErr
	}
	return m.networkPermissionState, nil
}

func (m *MockPhotoLibrary) OpenAppSettings(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.openSettingsCalls++
	return m.openSettingsErr
}

func (m *MockPhotoLibrary) SetNetworkPermissionState(st NetworkPermissionState) {
	m.mu.Lock()
	m.networkPermissionState = st
	m.mu.Unlock()
}

func (m *MockPhotoLibrary) SetNetworkPermissionError(err error) {
	m.mu.Lock()
	m.networkPermissionErr = err
	m.mu.Unlock()
}

func (m *MockPhotoLibrary) SetOpenAppSettingsError(err error) {
	m.mu.Lock()
	m.openSettingsErr = err
	m.mu.Unlock()
}

func (m *MockPhotoLibrary) NetworkPermissionCalls() (total int, probes int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.networkPermissionCalls, m.networkProbeCalls
}

func (m *MockPhotoLibrary) ResetNetworkPermissionCalls() {
	m.mu.Lock()
	m.networkPermissionCalls = 0
	m.networkProbeCalls = 0
	m.openSettingsCalls = 0
	m.mu.Unlock()
}

func (m *MockPhotoLibrary) OpenAppSettingsCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.openSettingsCalls
}
