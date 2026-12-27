// Package photolib bridges Go to the native photo-library plugin on iOS and
// Android. It keeps the JSON request/response structs and parsing logic free
// of platform build tags so they can be unit-tested on macOS with a mock
// Caller.
package photolib

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"media-decision-mobile/internal/bridge"
)

// PluginID is the native plugin id declared in mygo-plugin.json.
const PluginID = "photolib"

// ErrUnsupported is returned on non-mobile builds where the native plugin is
// not linked into the app.
var ErrUnsupported = errors.New("photolib: native photo library is only available on iOS and Android")

// Caller abstracts mygo.Native("photolib").Call for testing.
type Caller interface {
	Call(ctx context.Context, method string, args any, reply any) error
}

// Library implements bridge.PhotoLibrary and bridge.AlbumLister over the native plugin.
type Library struct {
	caller Caller
}

var _ bridge.PhotoLibrary = (*Library)(nil)
var _ bridge.AlbumLister = (*Library)(nil)
var _ bridge.MediaStreamProvider = (*Library)(nil)
var _ bridge.MediaStreamRestarter = (*Library)(nil)
var _ bridge.DeviceInfoProvider = (*Library)(nil)
var _ bridge.KeepAliveProvider = (*Library)(nil)
var _ bridge.NetworkPermissionProvider = (*Library)(nil)

// NewWithCaller creates a Library with an injected caller.
func NewWithCaller(c Caller) *Library { return &Library{caller: c} }

func (l *Library) c() (Caller, error) {
	if l == nil || l.caller == nil {
		return nil, ErrUnsupported
	}
	return l.caller, nil
}

// RequestArgs is the (empty) request for requestPermission.
type RequestArgs struct{}

// PermissionResponse is the native reply for requestPermission.
type PermissionResponse struct {
	Status string `json:"status"`
}

// ScanArgs are the JSON arguments for scanAssets.
type ScanArgs struct {
	SinceTimestamp int64    `json:"sinceTimestamp"`
	Offset         int      `json:"offset"`
	Limit          int      `json:"limit"`
	Albums         []string `json:"albums,omitempty"`
}

// AlbumDTO mirrors the native album summary fields.
type AlbumDTO struct {
	Name           string `json:"name"`
	Count          int    `json:"count"`
	CoverLocalID   string `json:"coverLocalId"`
	CoverMediaType string `json:"coverMediaType"`
	LatestTakenAt  int64  `json:"latestTakenAt"`
}

// ListAlbumsResponse is the native reply for listAlbums.
type ListAlbumsResponse struct {
	Albums []AlbumDTO `json:"albums"`
}

// NativeAssetDTO mirrors the native asset metadata fields.
type NativeAssetDTO struct {
	LocalID   string  `json:"localId"`
	Filename  string  `json:"filename"`
	AlbumName string  `json:"albumName"`
	MediaType string  `json:"mediaType"`
	Size      int64   `json:"size"`
	TakenAt   int64   `json:"takenAt"`
	Width     int     `json:"width"`
	Height    int     `json:"height"`
	Duration  float64 `json:"duration"`
}

// ScanResponse is the native reply for scanAssets.
type ScanResponse struct {
	Items   []NativeAssetDTO `json:"items"`
	HasMore bool             `json:"hasMore"`
}

// FramesArgs are the JSON arguments for getFrames.
type FramesArgs struct {
	LocalID   string `json:"localId"`
	MediaType string `json:"mediaType"`
	MaxWidth  int    `json:"maxWidth"`
	Count     int    `json:"count"`
}

// FramesResponse is the native reply for getFrames: base64 JPEG frames.
type FramesResponse struct {
	Frames   []string `json:"frames"`
	Duration float64  `json:"duration"`
}

// TrashArgs are the JSON arguments for trashAssets.
type TrashArgs struct {
	LocalIDs []string `json:"localIds"`
}

// TrashOutcomeDTO is one native trash result.
type TrashOutcomeDTO struct {
	LocalID string `json:"localId"`
	Status  string `json:"status"`
	Error   string `json:"error,omitempty"`
}

// TrashResponse is the native reply for trashAssets.
type TrashResponse struct {
	Outcomes []TrashOutcomeDTO `json:"outcomes"`
}

// StartMediaServerResponse is the native reply for startMediaServer.
type StartMediaServerResponse struct {
	BaseURL string `json:"baseUrl"`
	Token   string `json:"token"`
}

// DeviceInfoResponse is the native reply for getDeviceInfo.
type DeviceInfoResponse struct {
	Name         string `json:"name"`
	Model        string `json:"model"`
	Manufacturer string `json:"manufacturer"`
	Platform     string `json:"platform"`
}

// RequestPermission asks the native plugin for photo library permission.
func (l *Library) RequestPermission(ctx context.Context) (bridge.PermissionStatus, error) {
	caller, err := l.c()
	if err != nil {
		return bridge.PermissionDenied, err
	}
	var resp PermissionResponse
	if err := caller.Call(ctx, "requestPermission", RequestArgs{}, &resp); err != nil {
		return bridge.PermissionDenied, err
	}
	switch strings.ToLower(strings.TrimSpace(resp.Status)) {
	case "authorized":
		return bridge.PermissionAuthorized, nil
	case "limited":
		return bridge.PermissionLimited, nil
	case "denied":
		return bridge.PermissionDenied, nil
	default:
		return bridge.PermissionDenied, fmt.Errorf("photolib: unknown permission status %q", resp.Status)
	}
}

// ListAlbums fetches device photo/video albums with item counts and covers.
func (l *Library) ListAlbums(ctx context.Context) ([]bridge.NativeAlbum, error) {
	caller, err := l.c()
	if err != nil {
		return nil, err
	}
	var resp ListAlbumsResponse
	if err := caller.Call(ctx, "listAlbums", RequestArgs{}, &resp); err != nil {
		return nil, err
	}
	out := make([]bridge.NativeAlbum, 0, len(resp.Albums))
	for _, it := range resp.Albums {
		out = append(out, bridge.NativeAlbum{
			Name:           it.Name,
			Count:          it.Count,
			CoverLocalID:   it.CoverLocalID,
			CoverMediaType: it.CoverMediaType,
			LatestTakenAt:  it.LatestTakenAt,
		})
	}
	return out, nil
}

// ScanAssets fetches one page of photo/video metadata.
func (l *Library) ScanAssets(ctx context.Context, req bridge.ScanRequest) (bridge.ScanPage, error) {
	caller, err := l.c()
	if err != nil {
		return bridge.ScanPage{}, err
	}
	var resp ScanResponse
	args := ScanArgs{
		SinceTimestamp: req.SinceTimestamp,
		Offset:         req.Offset,
		Limit:          req.Limit,
		Albums:         append([]string(nil), req.Albums...),
	}
	if err := caller.Call(ctx, "scanAssets", args, &resp); err != nil {
		return bridge.ScanPage{}, err
	}
	items := make([]bridge.NativeAsset, 0, len(resp.Items))
	for _, it := range resp.Items {
		items = append(items, bridge.NativeAsset{
			LocalID:   it.LocalID,
			Filename:  it.Filename,
			AlbumName: it.AlbumName,
			MediaType: it.MediaType,
			Size:      it.Size,
			TakenAt:   it.TakenAt,
			Width:     it.Width,
			Height:    it.Height,
			Duration:  it.Duration,
		})
	}
	return bridge.ScanPage{Items: items, HasMore: resp.HasMore}, nil
}

// GetFrames fetches preview frames as JPEG bytes.
func (l *Library) GetFrames(ctx context.Context, req bridge.FramesRequest) ([][]byte, float64, error) {
	caller, err := l.c()
	if err != nil {
		return nil, 0, err
	}
	var resp FramesResponse
	args := FramesArgs{
		LocalID:   req.LocalID,
		MediaType: req.MediaType,
		MaxWidth:  req.MaxWidth,
		Count:     req.Count,
	}
	if err := caller.Call(ctx, "getFrames", args, &resp); err != nil {
		return nil, 0, err
	}
	frames := make([][]byte, 0, len(resp.Frames))
	for i, raw := range resp.Frames {
		b, err := decodeFrame(raw)
		if err != nil {
			return nil, 0, fmt.Errorf("photolib: frame %d: %w", i, err)
		}
		frames = append(frames, b)
	}
	return frames, resp.Duration, nil
}

func decodeFrame(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "data:") {
		if idx := strings.IndexByte(s, ','); idx >= 0 {
			s = s[idx+1:]
		}
	}
	if s == "" {
		return nil, errors.New("empty base64 frame")
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return b, nil
	} else {
		return nil, err
	}
}

// TrashAssets asks the native plugin to move assets to the system trash.
func (l *Library) TrashAssets(ctx context.Context, localIDs []string) ([]bridge.TrashOutcome, error) {
	caller, err := l.c()
	if err != nil {
		return nil, err
	}
	var resp TrashResponse
	args := TrashArgs{LocalIDs: append([]string(nil), localIDs...)}
	if err := caller.Call(ctx, "trashAssets", args, &resp); err != nil {
		return nil, err
	}
	out := make([]bridge.TrashOutcome, 0, len(resp.Outcomes))
	for _, it := range resp.Outcomes {
		status := it.Status
		errMsg := it.Error
		switch status {
		case bridge.TrashStatusConfirmedDeleted, bridge.TrashStatusCancelled, bridge.TrashStatusFailed:
		default:
			if errMsg == "" {
				errMsg = fmt.Sprintf("unknown trash status %q", it.Status)
			}
			status = bridge.TrashStatusFailed
		}
		out = append(out, bridge.TrashOutcome{LocalID: it.LocalID, Status: status, Error: errMsg})
	}
	return out, nil
}

// DeviceInfo asks the native plugin for the phone's real model name.
func (l *Library) DeviceInfo(ctx context.Context) (bridge.NativeDeviceInfo, error) {
	caller, err := l.c()
	if err != nil {
		return bridge.NativeDeviceInfo{}, err
	}
	var resp DeviceInfoResponse
	if err := caller.Call(ctx, "getDeviceInfo", RequestArgs{}, &resp); err != nil {
		return bridge.NativeDeviceInfo{}, err
	}
	return bridge.NativeDeviceInfo{
		Name:         resp.Name,
		Model:        resp.Model,
		Manufacturer: resp.Manufacturer,
		Platform:     resp.Platform,
	}, nil
}

// StartMediaServer asks the native plugin to start (or reuse) its local
// 127.0.0.1 token-protected original media streaming HTTP server.
func (l *Library) StartMediaServer(ctx context.Context) (bridge.MediaStreamEndpoint, error) {
	return l.startMediaServer(ctx, false)
}

// RestartMediaServer asks the native plugin to close any existing loopback
// media server socket and bind a fresh listening port.
func (l *Library) RestartMediaServer(ctx context.Context) (bridge.MediaStreamEndpoint, error) {
	return l.startMediaServer(ctx, true)
}

// StartMediaServerArgs are the optional JSON arguments for startMediaServer.
type StartMediaServerArgs struct {
	ForceRestart bool `json:"forceRestart,omitempty"`
}

func (l *Library) startMediaServer(ctx context.Context, forceRestart bool) (bridge.MediaStreamEndpoint, error) {
	caller, err := l.c()
	if err != nil {
		return bridge.MediaStreamEndpoint{}, err
	}
	var resp StartMediaServerResponse
	if err := caller.Call(ctx, "startMediaServer", StartMediaServerArgs{ForceRestart: forceRestart}, &resp); err != nil {
		return bridge.MediaStreamEndpoint{}, err
	}
	if strings.TrimSpace(resp.BaseURL) == "" || strings.TrimSpace(resp.Token) == "" {
		return bridge.MediaStreamEndpoint{}, errors.New("photolib: startMediaServer returned incomplete endpoint")
	}
	return bridge.MediaStreamEndpoint{BaseURL: strings.TrimSpace(resp.BaseURL), Token: strings.TrimSpace(resp.Token)}, nil
}

// SetKeepAliveArgs are the JSON arguments for setKeepAlive.
type SetKeepAliveArgs struct {
	Enabled   bool   `json:"enabled"`
	KeepAwake bool   `json:"keepAwake"`
	Title     string `json:"title,omitempty"`
	Subtitle  string `json:"subtitle,omitempty"`
}

// KeepAliveStateResponse is the native reply for getKeepAliveState/setKeepAlive.
type KeepAliveStateResponse struct {
	KeepAliveActive            bool `json:"keepAliveActive"`
	KeepAwakeActive            bool `json:"keepAwakeActive"`
	BatteryOptimizationIgnored bool `json:"batteryOptimizationIgnored"`
	NotificationGranted        bool `json:"notificationGranted"`
}

func (r KeepAliveStateResponse) toBridge() bridge.KeepAliveState {
	return bridge.KeepAliveState{
		KeepAliveActive:            r.KeepAliveActive,
		KeepAwakeActive:            r.KeepAwakeActive,
		BatteryOptimizationIgnored: r.BatteryOptimizationIgnored,
		NotificationGranted:        r.NotificationGranted,
	}
}

// SetKeepAlive configures native background keep-alive and keep-awake.
func (l *Library) SetKeepAlive(ctx context.Context, opts bridge.KeepAliveOptions) (bridge.KeepAliveState, error) {
	caller, err := l.c()
	if err != nil {
		return bridge.KeepAliveState{}, err
	}
	var resp KeepAliveStateResponse
	args := SetKeepAliveArgs{
		Enabled:   opts.Enabled,
		KeepAwake: opts.KeepAwake,
		Title:     opts.Title,
		Subtitle:  opts.Subtitle,
	}
	if err := caller.Call(ctx, "setKeepAlive", args, &resp); err != nil {
		return bridge.KeepAliveState{}, err
	}
	return resp.toBridge(), nil
}

// GetKeepAliveState returns the current native keep-alive state.
func (l *Library) GetKeepAliveState(ctx context.Context) (bridge.KeepAliveState, error) {
	caller, err := l.c()
	if err != nil {
		return bridge.KeepAliveState{}, err
	}
	var resp KeepAliveStateResponse
	if err := caller.Call(ctx, "getKeepAliveState", RequestArgs{}, &resp); err != nil {
		return bridge.KeepAliveState{}, err
	}
	return resp.toBridge(), nil
}

// RequestIgnoreBatteryOptimizations opens the Android battery optimization
// allowlist prompt. On iOS the native plugin replies success as a no-op.
func (l *Library) RequestIgnoreBatteryOptimizations(ctx context.Context) error {
	caller, err := l.c()
	if err != nil {
		return err
	}
	var resp struct {
		OK bool `json:"ok"`
	}
	return caller.Call(ctx, "requestIgnoreBatteryOptimizations", RequestArgs{}, &resp)
}

// CheckNetworkPermissionArgs are the JSON arguments for checkNetworkPermission.
type CheckNetworkPermissionArgs struct {
	Probe bool `json:"probe"`
}

// CheckNetworkPermission queries the native plugin for wireless-data and
// local-network permission/connectivity status.
func (l *Library) CheckNetworkPermission(ctx context.Context, probe bool) (bridge.NetworkPermissionState, error) {
	caller, err := l.c()
	if err != nil {
		return bridge.NetworkPermissionState{}, err
	}
	var resp bridge.NetworkPermissionState
	if err := caller.Call(ctx, "checkNetworkPermission", CheckNetworkPermissionArgs{Probe: probe}, &resp); err != nil {
		return bridge.NetworkPermissionState{}, err
	}
	return resp, nil
}

// OpenAppSettings opens the OS app settings page for Decision Studio.
func (l *Library) OpenAppSettings(ctx context.Context) error {
	caller, err := l.c()
	if err != nil {
		return err
	}
	var resp struct {
		OK bool `json:"ok"`
	}
	return caller.Call(ctx, "openAppSettings", RequestArgs{}, &resp)
}
