// Package protocol re-exports the shared Phase 1 protocol types and helpers
// for packages outside the media-decision module (such as the separate
// mobile/go.mod module). Go's internal package rule forbids importing
// media-decision/internal/protocol from another module directly, so this
// lightweight public adapter keeps a single source of truth.
package protocol

import "media-decision/internal/protocol"

// Source and media type constants.
const (
	SourceKindLocal    = protocol.SourceKindLocal
	SourceKindMobile   = protocol.SourceKindMobile
	SourceKindNASAgent = protocol.SourceKindNASAgent

	MediaTypeImage = protocol.MediaTypeImage
	MediaTypeVideo = protocol.MediaTypeVideo
)

// Asset and intent state constants.
const (
	AssetStateActive  = protocol.AssetStateActive
	AssetStateMissing = protocol.AssetStateMissing
	AssetStateTrashed = protocol.AssetStateTrashed
	AssetStatePurged  = protocol.AssetStatePurged
	AssetStateDeleted = protocol.AssetStateDeleted

	IntentStatePending          = protocol.IntentStatePending
	IntentStateConfirmedDeleted = protocol.IntentStateConfirmedDeleted
	IntentStateFailed           = protocol.IntentStateFailed
	IntentStateCancelled        = protocol.IntentStateCancelled
)

// Task status constants.
const (
	TaskStatusQueued    = protocol.TaskStatusQueued
	TaskStatusRunning   = protocol.TaskStatusRunning
	TaskStatusPaused    = protocol.TaskStatusPaused
	TaskStatusDone      = protocol.TaskStatusDone
	TaskStatusFailed    = protocol.TaskStatusFailed
	TaskStatusCancelled = protocol.TaskStatusCancelled
)

// Shared DTO aliases.
type (
	Source             = protocol.Source
	Asset              = protocol.Asset
	AssetPage          = protocol.AssetPage
	AssetCounts        = protocol.AssetCounts
	RuleSet            = protocol.RuleSet
	Check              = protocol.Check
	ScreeningTask      = protocol.ScreeningTask
	TaskScope          = protocol.TaskScope
	MobileAsset        = protocol.MobileAsset
	MobileSyncRequest  = protocol.MobileSyncRequest
	MobileSyncedAsset  = protocol.MobileSyncedAsset
	MobileSyncResponse = protocol.MobileSyncResponse
	DeleteIntent       = protocol.DeleteIntent
	DeleteIntentItem   = protocol.DeleteIntentItem
	DeleteIntentAck    = protocol.DeleteIntentAck
	Settings           = protocol.Settings
	SSEEvent           = protocol.SSEEvent
	ErrorEnvelope      = protocol.ErrorEnvelope
	ErrorBody          = protocol.ErrorBody
)

// Shared helpers.
func Fingerprint(size int64, mtime float64) string { return protocol.Fingerprint(size, mtime) }
func NowISO() string                               { return protocol.NowISO() }
func NormalizeRelPath(p string) string             { return protocol.NormalizeRelPath(p) }
func FolderOf(relPath string) string               { return protocol.FolderOf(relPath) }
func BuildPairingURI(hubURL, token string) string  { return protocol.BuildPairingURI(hubURL, token) }
