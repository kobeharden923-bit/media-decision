// Package protocol defines the shared JSON DTOs used between the Go backend,
// the web frontend, and the mobile (simulator/app) clients.
package protocol

import (
	"encoding/json"
	"fmt"
	"math"
)

// Source kinds.
const (
	SourceKindLocal    = "local"
	SourceKindMobile   = "mobile"
	SourceKindNASAgent = "nas_agent"
)

// Media types.
const (
	MediaTypeImage = "image"
	MediaTypeVideo = "video"
)

// Asset states.
const (
	AssetStateActive  = "active"
	AssetStateMissing = "missing"
	AssetStateTrashed = "trashed"
	AssetStatePurged  = "purged"
	AssetStateDeleted = "deleted"
)

// Decision / item statuses.
const (
	StatusKept     = "kept"
	StatusReview   = "review"
	StatusFiltered = "filtered"
	StatusPending  = "pending"
	StatusError    = "error"
	StatusScanning = "scanning"
)

// Check types.
const (
	CheckTypeYesNo   = "yesno"
	CheckTypeScore   = "score"
	CheckTypeExclude = "exclude"
)

// Routing modes for multi-check decisions.
const (
	RoutingModeAuto     = "auto"
	RoutingModeWeighted = "weighted"
	RoutingModeOr       = "or"
	RoutingModeAnd      = "and"
	RoutingModePrimary  = "primary"
)

// Decision protocols.
const (
	ProtocolNativeDecision = "native_decision"
	ProtocolOpenAIVision   = "openai_vision"
)

// Screening task statuses.
const (
	TaskStatusQueued    = "queued"
	TaskStatusRunning   = "running"
	TaskStatusPaused    = "paused"
	TaskStatusDone      = "done"
	TaskStatusFailed    = "failed"
	TaskStatusCancelled = "cancelled"
)

// Delete intent states.
const (
	IntentStatePending          = "pending"
	IntentStateConfirmedDeleted = "confirmed_deleted"
	IntentStateFailed           = "failed"
	IntentStateCancelled        = "cancelled"
)

// Source is a media source: local folder, mobile device, or NAS agent.
type Source struct {
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	Kind          string         `json:"kind"`
	RootPath      string         `json:"root_path"`
	ExcludeDirs   []string       `json:"exclude_dirs"`
	DeviceInfo    map[string]any `json:"device_info,omitempty"`
	Online        bool           `json:"online,omitempty"`
	LastScannedAt *string        `json:"last_scanned_at,omitempty"`
	CreatedAt     string         `json:"created_at"`
	UpdatedAt     string         `json:"updated_at"`
}

// Check is one screening criterion inside a RuleSet.
type Check struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	Label   string `json:"label"`
	Type    string `json:"type"`
	Enabled bool   `json:"enabled"`
	Tag     string `json:"tag"`
}

// UnmarshalJSON defaults Enabled to true when the field is omitted.
func (c *Check) UnmarshalJSON(data []byte) error {
	type alias struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Label   string `json:"label"`
		Type    string `json:"type"`
		Enabled *bool  `json:"enabled"`
		Tag     string `json:"tag"`
	}
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	c.ID = a.ID
	c.Name = a.Name
	c.Label = a.Label
	c.Type = a.Type
	c.Enabled = a.Enabled == nil || *a.Enabled
	c.Tag = a.Tag
	return nil
}

// CalibrationModel is an optional learned linear calibration of enabled check
// scores on top of the rule's routing configuration.
type CalibrationModel struct {
	Weights             map[string]float64 `json:"weights,omitempty"`
	Bias                float64            `json:"bias"`
	RelaxedExcludes     []string           `json:"relaxed_excludes,omitempty"`
	ManualKeptCount     int                `json:"manual_kept_count"`
	ManualFilteredCount int                `json:"manual_filtered_count"`
	Summary             string             `json:"summary,omitempty"`
	UpdatedAt           string             `json:"updated_at,omitempty"`
}

// RoutingConfig controls how enabled checks are combined into a match score.
type RoutingConfig struct {
	Mode        string            `json:"mode,omitempty"`
	Calibration *CalibrationModel `json:"calibration,omitempty"`
}

// RuleSet is a named set of checks and thresholds.
type RuleSet struct {
	ID               string         `json:"id"`
	Name             string         `json:"name"`
	Brief            string         `json:"brief"`
	Checks           []Check        `json:"checks"`
	KeepThreshold    int            `json:"keep_threshold"`
	RejectThreshold  int            `json:"reject_threshold"`
	ExcludeThreshold int            `json:"exclude_threshold"`
	Signature        string         `json:"signature"`
	IsBuiltin        bool           `json:"is_builtin"`
	Routing          *RoutingConfig `json:"routing,omitempty"`
	CreatedAt        string         `json:"created_at"`
	UpdatedAt        string         `json:"updated_at"`
}

// AssetVision stores lightweight on-device Vision analysis for one asset.
type AssetVision struct {
	AssetID          int64   `json:"asset_id,omitempty"`
	SourceID         string  `json:"source_id,omitempty"`
	AssetFingerprint string  `json:"asset_fingerprint,omitempty"`
	PersonCount      int     `json:"person_count"`
	FaceCount        int     `json:"face_count"`
	MaxFaceArea      float64 `json:"max_face_area"`
	Sharpness        float64 `json:"sharpness"`
	Brightness       float64 `json:"brightness"`
	OCRText          string  `json:"ocr_text,omitempty"`
	FeatureDim       int     `json:"feature_dim,omitempty"`
	HasEmbedding     bool    `json:"has_embedding,omitempty"`
	UpdatedAt        string  `json:"updated_at,omitempty"`
}

// Asset is a media file tracked by the hub. Decision fields are populated
// when reading through a rule signature.
type Asset struct {
	ID                int64               `json:"id"`
	SourceID          string              `json:"source_id"`
	AssetKey          string              `json:"asset_key"`
	AbsPath           string              `json:"abs_path"`
	RelPath           string              `json:"rel_path"`
	Filename          string              `json:"filename"`
	Folder            string              `json:"folder"`
	MediaType         string              `json:"media_type"`
	Size              int64               `json:"size"`
	Mtime             float64             `json:"mtime"`
	TakenAt           int64               `json:"taken_at"`
	Width             int                 `json:"width"`
	Height            int                 `json:"height"`
	Duration          float64             `json:"duration"`
	Fingerprint       string              `json:"fingerprint"`
	QuickHash         string              `json:"quick_hash,omitempty"`
	SHA1Hash          string              `json:"sha1_hash,omitempty"`
	PreviewKey        string              `json:"preview_key,omitempty"`
	PreviewFrameCount int                 `json:"preview_frame_count"`
	StreamAvailable   bool                `json:"stream_available,omitempty"`
	State             string              `json:"state"`
	SeenGeneration    int64               `json:"seen_generation"`
	CreatedAt         string              `json:"created_at"`
	UpdatedAt         string              `json:"updated_at"`
	Vision            *AssetVision        `json:"vision,omitempty"`
	Provenance        *DecisionProvenance `json:"provenance,omitempty"`

	// Joined decision fields (derived; not stored on assets).
	Status         string             `json:"status,omitempty"`
	MatchScore     *int               `json:"match_score,omitempty"`
	ReasonTag      string             `json:"reason_tag,omitempty"`
	Scores         map[string]float64 `json:"scores,omitempty"`
	ManualOverride bool               `json:"manual_override,omitempty"`
	LatencyMs      int                `json:"latency_ms,omitempty"`
	OutputTokens   int                `json:"output_tokens,omitempty"`
	ErrorMsg       string             `json:"error_msg,omitempty"`
	DecisionID     int64              `json:"decision_id,omitempty"`
	Decision       *Decision          `json:"decision,omitempty"`
}

// DecisionProvenance explains which stage produced an asset's current
// decision and the key evidence behind it.
type DecisionProvenance struct {
	Stage   string            `json:"stage"`
	Label   string            `json:"label"`
	Summary string            `json:"summary"`
	Metrics map[string]string `json:"metrics,omitempty"`
}

// AssetInput is the write model used by scanners and mobile sync.
type AssetInput struct {
	AssetKey          string
	AbsPath           string
	RelPath           string
	Filename          string
	Folder            string
	MediaType         string
	Size              int64
	Mtime             float64
	TakenAt           int64
	Width             int
	Height            int
	Duration          float64
	Fingerprint       string
	QuickHash         string
	SHA1Hash          string
	PreviewKey        string
	PreviewFrameCount int
	SeenGeneration    int64
}

// AssetCounts is the status summary for a filtered asset query.
type AssetCounts struct {
	All      int `json:"all"`
	Kept     int `json:"kept"`
	Review   int `json:"review"`
	Filtered int `json:"filtered"`
	Pending  int `json:"pending"`
	Error    int `json:"error"`
}

// AssetQuery describes server-side asset pagination/filtering.
type AssetQuery struct {
	SourceID      string
	RuleSetID     string
	RuleSignature string
	Status        string
	State         string
	SinceDays     int
	TakenAfter    int64
	TakenBefore   int64
	Folder        string
	MediaType     string
	Query         string
	VisionFilter  string
	CheckName     string
	CheckMin      *float64
	CheckMax      *float64
	Page          int
	PageSize      int
	Sort          string
	Order         string
}

// AssetPage is the paginated asset response.
type AssetPage struct {
	Items    []Asset     `json:"items"`
	Total    int         `json:"total"`
	Page     int         `json:"page"`
	PageSize int         `json:"page_size"`
	Counts   AssetCounts `json:"counts"`
}

// Decision is one screening result for (asset, rule signature).
type Decision struct {
	ID               int64              `json:"id"`
	AssetID          int64              `json:"asset_id"`
	SourceID         string             `json:"source_id"`
	RuleSetID        string             `json:"rule_set_id"`
	RuleSignature    string             `json:"rule_signature"`
	AssetFingerprint string             `json:"asset_fingerprint"`
	Status           string             `json:"status"`
	MatchScore       *int               `json:"match_score"`
	ReasonTag        string             `json:"reason_tag"`
	Scores           map[string]float64 `json:"scores"`
	RawResponse      json.RawMessage    `json:"raw_response,omitempty"`
	LatencyMs        int                `json:"latency_ms"`
	OutputTokens     int                `json:"output_tokens"`
	ManualOverride   bool               `json:"manual_override"`
	ErrorMsg         string             `json:"error_msg,omitempty"`
	UpdatedAt        string             `json:"updated_at"`
}

// TaskScope describes what assets a screening task should evaluate.
type TaskScope struct {
	SourceID       string   `json:"source_id,omitempty"`
	RuleSetID      string   `json:"rule_set_id,omitempty"`
	SinceDays      int      `json:"since_days,omitempty"`
	TakenAfter     int64    `json:"taken_after,omitempty"`
	TakenBefore    int64    `json:"taken_before,omitempty"`
	Folder         string   `json:"folder,omitempty"`
	MediaType      string   `json:"media_type,omitempty"`
	Query          string   `json:"query,omitempty"`
	Sort           string   `json:"sort,omitempty"`
	VisionFilter   string   `json:"vision_filter,omitempty"`
	SemanticRecall *bool    `json:"semantic_recall,omitempty"`
	AssetIDs       []int64  `json:"asset_ids,omitempty"`
	Concurrency    int      `json:"concurrency,omitempty"`
	FrameCount     int      `json:"frame_count,omitempty"`
	MaxWidth       int      `json:"max_width,omitempty"`
	Force          bool     `json:"force,omitempty"`
	RuleSnapshot   *RuleSet `json:"rule_snapshot,omitempty"`
}

// ScreeningTask is a persisted background screening job.
type ScreeningTask struct {
	ID                string    `json:"id"`
	SourceID          string    `json:"source_id"`
	RuleSetID         string    `json:"rule_set_id"`
	RuleSignature     string    `json:"rule_signature"`
	Scope             TaskScope `json:"scope"`
	Status            string    `json:"status"`
	TotalCount        int       `json:"total_count"`
	DoneCount         int       `json:"done_count"`
	ErrorCount        int       `json:"error_count"`
	TotalOutputTokens int       `json:"total_output_tokens"`
	AvgLatencyMs      float64   `json:"avg_latency_ms"`
	LastError         string    `json:"last_error"`
	CreatedAt         string    `json:"created_at"`
	StartedAt         *string   `json:"started_at,omitempty"`
	FinishedAt        *string   `json:"finished_at,omitempty"`
	UpdatedAt         string    `json:"updated_at"`
}

// DeleteIntent represents a queued deletion request for one asset.
type DeleteIntent struct {
	ID         int64   `json:"id"`
	SourceID   string  `json:"source_id"`
	AssetID    int64   `json:"asset_id"`
	AssetKey   string  `json:"asset_key"`
	Reason     string  `json:"reason"`
	MatchScore *int    `json:"match_score"`
	State      string  `json:"state"`
	ErrorMsg   string  `json:"error_msg,omitempty"`
	CreatedAt  string  `json:"created_at"`
	ResolvedAt *string `json:"resolved_at,omitempty"`

	// Joined asset details (optional, populated by list queries).
	Filename          string  `json:"filename,omitempty"`
	RelPath           string  `json:"rel_path,omitempty"`
	AbsPath           string  `json:"abs_path,omitempty"`
	Folder            string  `json:"folder,omitempty"`
	MediaType         string  `json:"media_type,omitempty"`
	Size              int64   `json:"size,omitempty"`
	TakenAt           int64   `json:"taken_at,omitempty"`
	Mtime             float64 `json:"mtime,omitempty"`
	Duration          float64 `json:"duration,omitempty"`
	PreviewKey        string  `json:"preview_key,omitempty"`
	PreviewFrameCount int     `json:"preview_frame_count,omitempty"`
}

// DeleteIntentItem is one requested deletion intent.
type DeleteIntentItem struct {
	AssetID    int64  `json:"asset_id"`
	Reason     string `json:"reason,omitempty"`
	MatchScore *int   `json:"match_score,omitempty"`
}

// DeleteIntentAck is one mobile acknowledgement of a delete intent.
type DeleteIntentAck struct {
	IntentID int64  `json:"intent_id,omitempty"`
	AssetKey string `json:"asset_key,omitempty"`
	Status   string `json:"status"`
	Error    string `json:"error,omitempty"`
}

// DuplicateFile is one member of a duplicate group.
type DuplicateFile struct {
	AssetID  int64   `json:"asset_id"`
	Name     string  `json:"name"`
	Filename string  `json:"filename"`
	Path     string  `json:"path"`
	RelPath  string  `json:"rel_path"`
	Size     int64   `json:"size"`
	Type     string  `json:"type"`
	Folder   string  `json:"folder"`
	Mtime    float64 `json:"mtime"`
	TakenAt  int64   `json:"taken_at"`
}

// DuplicateGroup is a group of byte-identical files.
type DuplicateGroup struct {
	Size  int64           `json:"size"`
	Hash  string          `json:"hash"`
	Files []DuplicateFile `json:"files"`
}

// TrashEntry mirrors serve.py's manifest entry structure exactly.
type TrashEntry struct {
	ID           string   `json:"id"`
	OriginalPath string   `json:"original_path"`
	RelPath      string   `json:"rel_path"`
	TrashPath    string   `json:"trash_path"`
	Size         int64    `json:"size"`
	Reason       string   `json:"reason"`
	MatchScore   *float64 `json:"match_score"`
	Status       string   `json:"status"`
	TrashedAt    string   `json:"trashed_at"`
	RestoredTo   string   `json:"restored_to,omitempty"`
	RestoredAt   string   `json:"restored_at,omitempty"`
	PurgedAt     string   `json:"purged_at,omitempty"`
}

// TrashManifest is .decision_studio_trash/<batch_id>/manifest.json.
type TrashManifest struct {
	BatchID   string       `json:"batch_id"`
	Root      string       `json:"root"`
	CreatedAt string       `json:"created_at"`
	Entries   []TrashEntry `json:"entries"`
}

// TrashListItem is one active entry returned by the trash list API.
type TrashListItem struct {
	BatchID      string   `json:"batch_id"`
	OriginalPath string   `json:"original_path"`
	RelPath      string   `json:"rel_path"`
	TrashPath    string   `json:"trash_path"`
	Size         int64    `json:"size"`
	Reason       string   `json:"reason"`
	MatchScore   *float64 `json:"match_score"`
	TrashedAt    string   `json:"trashed_at"`
	Exists       bool     `json:"exists"`
}

// TrashRequestItem is one file to move into quarantine.
type TrashRequestItem struct {
	Path       string   `json:"path"`
	Reason     string   `json:"reason"`
	MatchScore *float64 `json:"match_score"`
}

// TrashResultItem is the per-file result of a trash operation.
type TrashResultItem struct {
	OK               bool   `json:"ok"`
	DryRun           bool   `json:"dry_run,omitempty"`
	Path             string `json:"path"`
	RelPath          string `json:"rel_path,omitempty"`
	TrashPath        string `json:"trash_path,omitempty"`
	PlannedTrashPath string `json:"planned_trash_path,omitempty"`
	BatchID          string `json:"batch_id,omitempty"`
	Size             int64  `json:"size,omitempty"`
	Error            string `json:"error,omitempty"`
}

// TrashBatchResult is the response shape of a trash operation.
type TrashBatchResult struct {
	OK       bool              `json:"ok"`
	DryRun   bool              `json:"dry_run"`
	BatchID  string            `json:"batch_id"`
	BatchDir string            `json:"batch_dir"`
	Results  []TrashResultItem `json:"results"`
}

// Settings is the persisted hub configuration.
type Settings struct {
	Protocol              string `json:"protocol"`
	Endpoint              string `json:"endpoint"`
	Model                 string `json:"model"`
	APIKey                string `json:"api_key"`
	GeneratorEndpoint     string `json:"generator_endpoint"`
	GeneratorModel        string `json:"generator_model"`
	GeneratorAPIKey       string `json:"generator_api_key"`
	Concurrency           int    `json:"concurrency"`
	FrameCount            int    `json:"frame_count"`
	MaxWidth              int    `json:"max_width"`
	KeepThreshold         int    `json:"keep_threshold"`
	RejectThreshold       int    `json:"reject_threshold"`
	ExcludeThreshold      int    `json:"exclude_threshold"`
	PreviewCacheMaxMB     int    `json:"preview_cache_max_mb"`
	BurstSkipEnabled      bool   `json:"burst_skip_enabled"`
	SemanticRecallEnabled bool   `json:"semantic_recall_enabled"`
	SemanticRecallPercent int    `json:"semantic_recall_percent"`
	AuthToken             string `json:"auth_token,omitempty"`
}

// VisionStatus describes the local Apple Vision indexing state for a source.
type VisionStatus struct {
	Available  bool   `json:"available"`
	Running    bool   `json:"running"`
	Indexed    int    `json:"indexed"`
	Total      int    `json:"total"`
	WithPeople int    `json:"with_people"`
	WithText   int    `json:"with_text"`
	LastError  string `json:"last_error,omitempty"`
}

// EmbedStatus describes the local SigLIP 2 embedding indexing state for a source.
type EmbedStatus struct {
	Available bool   `json:"available"`
	Running   bool   `json:"running"`
	Indexed   int    `json:"indexed"`
	Total     int    `json:"total"`
	ModelID   string `json:"model_id,omitempty"`
	Device    string `json:"device,omitempty"`
	Dim       int    `json:"dim,omitempty"`
	LastError string `json:"last_error,omitempty"`
}

// SSEEvent is pushed on GET /api/v1/events.
type SSEEvent struct {
	Type     string          `json:"type"`
	TaskID   string          `json:"task_id,omitempty"`
	SourceID string          `json:"source_id,omitempty"`
	AssetID  int64           `json:"asset_id,omitempty"`
	Decision *Decision       `json:"decision,omitempty"`
	Task     *ScreeningTask  `json:"task,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	TS       string          `json:"ts"`
}

// MobileAsset is one asset entry uploaded by the mobile client.
type MobileAsset struct {
	AssetKey          string  `json:"asset_key"`
	AbsPath           string  `json:"abs_path,omitempty"`
	RelPath           string  `json:"rel_path"`
	Filename          string  `json:"filename"`
	Folder            string  `json:"folder,omitempty"`
	MediaType         string  `json:"media_type"`
	Size              int64   `json:"size"`
	Mtime             float64 `json:"mtime"`
	TakenAt           int64   `json:"taken_at,omitempty"`
	Width             int     `json:"width,omitempty"`
	Height            int     `json:"height,omitempty"`
	Duration          float64 `json:"duration,omitempty"`
	Fingerprint       string  `json:"fingerprint,omitempty"`
	QuickHash         string  `json:"quick_hash,omitempty"`
	SHA1Hash          string  `json:"sha1_hash,omitempty"`
	PreviewKey        string  `json:"preview_key,omitempty"`
	PreviewFrameCount int     `json:"preview_frame_count,omitempty"`
}

// MobileSyncRequest is POST /api/v1/mobile/{source_id}/sync.
type MobileSyncRequest struct {
	Assets         []MobileAsset  `json:"assets"`
	SeenGeneration int64          `json:"seen_generation,omitempty"`
	Complete       bool           `json:"complete,omitempty"`
	DeviceInfo     map[string]any `json:"device_info,omitempty"`
	ExcludeDirs    []string       `json:"exclude_dirs,omitempty"`
}

// MobileSyncedAsset is returned per upserted asset.
type MobileSyncedAsset struct {
	ID                int64  `json:"id"`
	AssetKey          string `json:"asset_key"`
	Filename          string `json:"filename"`
	PreviewKey        string `json:"preview_key,omitempty"`
	PreviewFrameCount int    `json:"preview_frame_count"`
	MissingPreview    bool   `json:"missing_preview"`
}

// MobileSyncResponse is the response of mobile sync.
type MobileSyncResponse struct {
	SourceID               string                       `json:"source_id"`
	Generation             int64                        `json:"generation"`
	Upserted               int                          `json:"upserted"`
	Missing                int                          `json:"missing"`
	MissingMarked          int64                        `json:"missing_marked"`
	Total                  int                          `json:"total"`
	MissingPreviewAssetIDs []int64                      `json:"missing_preview_asset_ids"`
	TargetFrameCount       int                          `json:"target_frame_count,omitempty"`
	TargetMaxWidth         int                          `json:"target_max_width,omitempty"`
	Assets                 []MobileSyncedAsset          `json:"assets"`
	AssetMap               map[string]MobileSyncedAsset `json:"asset_map"`
}

// FrameUploadJSON is the JSON variant of the mobile frame upload.
type FrameUploadJSON struct {
	Frames []string `json:"frames"`
}

// ErrorEnvelope matches serve.py's error response shape.
type ErrorEnvelope struct {
	Error ErrorBody `json:"error"`
}

// ErrorBody is the inner error object.
type ErrorBody struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

// Numeric helpers shared by protocol consumers.

// Round1 rounds to one decimal place.
func Round1(v float64) float64 { return math.Round(v*10) / 10 }

// Round2 rounds to two decimal places.
func Round2(v float64) float64 { return math.Round(v*100) / 100 }

// FormatScore returns a compact string form (debugging).
func FormatScore(v float64) string { return fmt.Sprintf("%g", v) }
