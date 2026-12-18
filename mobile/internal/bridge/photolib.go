package bridge

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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

// ExportMediaRequest asks the native layer to stream one original media file
// to a temporary local path (never base64 over JSON).
type ExportMediaRequest struct {
	LocalID   string `json:"local_id"`
	MediaType string `json:"media_type,omitempty"`
	MaxBytes  int64  `json:"max_bytes,omitempty"`
}

// ExportedMedia describes a temporary exported original file.
type ExportedMedia struct {
	Path     string `json:"path"`
	MimeType string `json:"mime_type"`
	Size     int64  `json:"size"`
	Filename string `json:"filename"`
}

// MediaExporter is an optional PhotoLibrary extension for original media export.
type MediaExporter interface {
	ExportMedia(ctx context.Context, req ExportMediaRequest) (ExportedMedia, error)
}

// PhotoLibrary abstracts iOS Photos / Android MediaStore access.
type PhotoLibrary interface {
	RequestPermission(ctx context.Context) (PermissionStatus, error)
	ScanAssets(ctx context.Context, req ScanRequest) (ScanPage, error)
	GetFrames(ctx context.Context, req FramesRequest) ([][]byte, float64, error)
	TrashAssets(ctx context.Context, localIDs []string) ([]TrashOutcome, error)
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

	customMedia   map[string][]byte
	customMime    map[string]string
	exportErrors  map[string]error
	exportReqs    []ExportMediaRequest
	exportCalls   int
	exportedPaths []string
}

var _ AlbumLister = (*MockPhotoLibrary)(nil)
var _ MediaExporter = (*MockPhotoLibrary)(nil)

// NewMockPhotoLibrary creates a mock library with authorized permission.
func NewMockPhotoLibrary(assets ...NativeAsset) *MockPhotoLibrary {
	m := &MockPhotoLibrary{
		permission:    PermissionAuthorized,
		getByID:       map[string]int{},
		customFrames:  map[string][][]byte{},
		customDur:     map[string]float64{},
		frameErrors:   map[string]error{},
		trashOutcomes: map[string]TrashOutcome{},
		trashed:       map[string]bool{},
		customMedia:   map[string][]byte{},
		customMime:    map[string]string{},
		exportErrors:  map[string]error{},
	}
	m.assets = append(m.assets, assets...)
	return m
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
}

// ExportMedia writes mock original bytes to a temporary file for streaming
// upload tests. The caller (uploader goroutine) removes the file afterwards.
func (m *MockPhotoLibrary) ExportMedia(ctx context.Context, req ExportMediaRequest) (ExportedMedia, error) {
	if err := ctx.Err(); err != nil {
		return ExportedMedia{}, err
	}
	m.mu.Lock()
	m.exportCalls++
	m.exportReqs = append(m.exportReqs, req)
	if err, ok := m.exportErrors[req.LocalID]; ok && err != nil {
		m.mu.Unlock()
		return ExportedMedia{}, err
	}
	var asset *NativeAsset
	for i := range m.assets {
		if m.assets[i].LocalID == req.LocalID {
			a := m.assets[i]
			asset = &a
			break
		}
	}
	if asset == nil {
		m.mu.Unlock()
		return ExportedMedia{}, fmt.Errorf("mock: asset %q not found", req.LocalID)
	}
	data, ok := m.customMedia[req.LocalID]
	if !ok {
		data = []byte("mock-media:" + req.LocalID)
	}
	data = append([]byte(nil), data...)
	mimeType := m.customMime[req.LocalID]
	m.mu.Unlock()

	mediaType := strings.TrimSpace(req.MediaType)
	if mediaType == "" {
		mediaType = strings.TrimSpace(asset.MediaType)
	}
	if mimeType == "" {
		if strings.EqualFold(mediaType, "video") {
			mimeType = "video/mp4"
		} else {
			mimeType = "image/jpeg"
		}
	}
	if req.MaxBytes > 0 && int64(len(data)) > req.MaxBytes {
		return ExportedMedia{}, fmt.Errorf("mock: media size %d exceeds max bytes %d", len(data), req.MaxBytes)
	}
	ext := strings.ToLower(filepath.Ext(asset.Filename))
	if ext == "" {
		if strings.HasPrefix(mimeType, "video/") {
			ext = ".mp4"
		} else {
			ext = ".jpg"
		}
	}
	tmp, err := os.CreateTemp("", "md-mock-export-*"+ext)
	if err != nil {
		return ExportedMedia{}, err
	}
	path := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(path)
		return ExportedMedia{}, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(path)
		return ExportedMedia{}, err
	}
	m.mu.Lock()
	m.exportedPaths = append(m.exportedPaths, path)
	m.mu.Unlock()
	filename := asset.Filename
	if filename == "" {
		filename = req.LocalID + ext
	}
	return ExportedMedia{Path: path, MimeType: mimeType, Size: int64(len(data)), Filename: filename}, nil
}

func (m *MockPhotoLibrary) SetMediaData(localID string, data []byte, mimeType string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.customMedia[localID] = append([]byte(nil), data...)
	if mimeType != "" {
		m.customMime[localID] = mimeType
	}
}

func (m *MockPhotoLibrary) SetExportError(localID string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		delete(m.exportErrors, localID)
		return
	}
	m.exportErrors[localID] = err
}

func (m *MockPhotoLibrary) ExportMediaCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.exportCalls
}

func (m *MockPhotoLibrary) ExportMediaRequests() []ExportMediaRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ExportMediaRequest(nil), m.exportReqs...)
}

func (m *MockPhotoLibrary) ExportedPaths() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.exportedPaths...)
}

// NowUnix is a small helper shared by callers generating timestamps.
func NowUnix() int64 { return time.Now().Unix() }
