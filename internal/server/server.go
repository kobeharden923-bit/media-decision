package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"media-decision/internal/embed"
	"media-decision/internal/jobs"
	"media-decision/internal/media"
	"media-decision/internal/protocol"
	"media-decision/internal/quarantine"
	"media-decision/internal/store"
	"media-decision/internal/vision"
	"media-decision/web"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Server holds all dependencies for the Decision Hub HTTP API.
type Server struct {
	Store           *store.Store
	Previewer       *media.Previewer
	Quarantine      quarantine.Manager
	Broker          *jobs.Broker
	Runner          *jobs.Runner
	VisionIndexer   *vision.Indexer
	Embedder        embed.Embedder
	EmbedIndexer    *embed.Indexer
	ImageTranscoder ImageTranscodeFunc

	MagpieBase  string
	MagpieToken string
	StaticFS    fs.FS
	HTTPClient  *http.Client

	RequireAuthOnLocalhost bool

	// Mobile sync aggregation windows (zero values use defaults).
	MobileSyncIdleDelay        time.Duration
	MobileSyncQuickDelay       time.Duration
	MobileSyncProgressThrottle time.Duration

	mobileSyncMu     sync.Mutex
	mobileSyncClosed bool
	mobileSync       map[string]*mobileSyncState
	mobileSyncWG     sync.WaitGroup

	mobileConnMu sync.Mutex
	mobileConns  map[string]int

	streamsMu sync.Mutex
	streams   map[string]*pendingStream
}

type mobileSyncState struct {
	upserted       int
	uploadedFrames int
	missingMarked  int64
	pendingFrames  bool
	lastProgress   time.Time
	timer          *time.Timer
	seq            uint64
}

const (
	defaultMobileSyncIdleDelay        = 1500 * time.Millisecond
	defaultMobileSyncQuickDelay       = 400 * time.Millisecond
	defaultMobileSyncProgressThrottle = 500 * time.Millisecond
)

// Close stops all in-flight mobile sync aggregation timers and prevents any
// later timer callback from touching the store. Call it before closing the DB.
func (s *Server) Close() {
	if s == nil {
		return
	}
	s.mobileSyncMu.Lock()
	s.mobileSyncClosed = true
	for id, st := range s.mobileSync {
		if st != nil && st.timer != nil {
			st.timer.Stop()
		}
		delete(s.mobileSync, id)
	}
	s.mobileSyncMu.Unlock()
	s.mobileSyncWG.Wait()
	s.streamsMu.Lock()
	pending := make([]*pendingStream, 0, len(s.streams))
	for id, ps := range s.streams {
		pending = append(pending, ps)
		delete(s.streams, id)
	}
	s.streamsMu.Unlock()
	for _, ps := range pending {
		ps.markOffline()
	}
	if s.VisionIndexer != nil {
		_ = s.VisionIndexer.Close()
	}
	if s.EmbedIndexer != nil {
		_ = s.EmbedIndexer.Close()
	}
	if s.Embedder != nil {
		_ = s.Embedder.Close()
	}
}

func (s *Server) client() *http.Client {
	if s.HTTPClient != nil {
		return s.HTTPClient
	}
	return &http.Client{Timeout: 180 * time.Second}
}

// Handler returns the fully wired HTTP handler including CORS and auth.
func (s *Server) Handler() http.Handler {
	if s.Quarantine.TrashName == "" {
		s.Quarantine = quarantine.New()
	}
	if s.Broker == nil {
		if s.Runner != nil && s.Runner.Broker != nil {
			s.Broker = s.Runner.Broker
		} else {
			s.Broker = jobs.NewBroker()
		}
	}
	if s.Runner != nil && s.Runner.Broker == nil {
		s.Runner.Broker = s.Broker
	}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", s.handleHealth)

	// Sources
	mux.HandleFunc("GET /api/v1/sources", s.handleListSources)
	mux.HandleFunc("POST /api/v1/sources", s.handleCreateSource)
	mux.HandleFunc("GET /api/v1/sources/{id}", s.handleGetSource)
	mux.HandleFunc("DELETE /api/v1/sources/{id}", s.handleDeleteSource)
	mux.HandleFunc("POST /api/v1/sources/{id}/scan", s.handleScanSource)
	mux.HandleFunc("GET /api/v1/sources/{id}/folders", s.handleSourceFolders)
	mux.HandleFunc("GET /api/v1/sources/{id}/vision/status", s.handleVisionStatus)
	mux.HandleFunc("POST /api/v1/sources/{id}/vision/reindex", s.handleVisionReindex)
	mux.HandleFunc("GET /api/v1/sources/{id}/embed/status", s.handleEmbedStatus)
	mux.HandleFunc("POST /api/v1/sources/{id}/embed/reindex", s.handleEmbedReindex)

	// Cleanup / quarantine / duplicates / delete intents
	mux.HandleFunc("POST /api/v1/sources/{id}/trash", s.handleTrash)
	mux.HandleFunc("GET /api/v1/sources/{id}/trash", s.handleTrashList)
	mux.HandleFunc("POST /api/v1/sources/{id}/restore", s.handleRestore)
	mux.HandleFunc("POST /api/v1/sources/{id}/purge", s.handlePurge)
	mux.HandleFunc("POST /api/v1/sources/{id}/duplicates", s.handleDuplicates)
	mux.HandleFunc("POST /api/v1/sources/{id}/delete-intents", s.handleCreateDeleteIntents)
	mux.HandleFunc("GET /api/v1/sources/{id}/delete-intents", s.handleListDeleteIntents)
	mux.HandleFunc("DELETE /api/v1/sources/{id}/delete-intents/{intent_id}", s.handleDeleteIntent)

	// Assets & media
	mux.HandleFunc("GET /api/v1/assets", s.handleListAssets)
	mux.HandleFunc("GET /api/v1/assets/{id}", s.handleGetAsset)
	mux.HandleFunc("POST /api/v1/assets/batch-override", s.handleBatchOverrideAssets)
	mux.HandleFunc("POST /api/v1/assets/similar-rescue", s.handleSimilarRescue)
	mux.HandleFunc("POST /api/v1/assets/semantic-search", s.handleSemanticSearch)
	mux.HandleFunc("POST /api/v1/assets/{id}/override", s.handleOverrideAsset)
	mux.HandleFunc("GET /api/v1/assets/{id}/thumb", s.handleAssetThumb)
	mux.HandleFunc("GET /api/v1/assets/{id}/frames", s.handleAssetFrames)
	mux.HandleFunc("GET /api/v1/assets/{id}/media", s.handleAssetMedia)

	// Rule sets
	mux.HandleFunc("GET /api/v1/active-rule", s.handleGetActiveRule)
	mux.HandleFunc("PUT /api/v1/active-rule", s.handlePutActiveRule)
	mux.HandleFunc("POST /api/v1/active-rule/preview", s.handleRulePreview)
	mux.HandleFunc("POST /api/v1/active-rule/reroute", s.handleRerouteActiveRule)
	mux.HandleFunc("POST /api/v1/active-rule/calibration/preview", s.handleCalibrationPreview)
	mux.HandleFunc("POST /api/v1/active-rule/calibration/apply", s.handleCalibrationApply)
	mux.HandleFunc("POST /api/v1/active-rule/calibration/reset", s.handleCalibrationReset)
	mux.HandleFunc("GET /api/v1/rulesets", s.handleListRuleSets)
	mux.HandleFunc("POST /api/v1/rulesets", s.handleCreateRuleSet)
	mux.HandleFunc("POST /api/v1/rulesets/generate", s.handleGenerateRuleSet)
	mux.HandleFunc("GET /api/v1/rulesets/{id}", s.handleGetRuleSet)
	mux.HandleFunc("PUT /api/v1/rulesets/{id}", s.handleUpdateRuleSet)
	mux.HandleFunc("DELETE /api/v1/rulesets/{id}", s.handleDeleteRuleSet)
	mux.HandleFunc("POST /api/v1/rulesets/{id}/reroute", s.handleRerouteRuleSet)

	// Tasks & SSE
	mux.HandleFunc("GET /api/v1/tasks", s.handleListTasks)
	mux.HandleFunc("POST /api/v1/tasks", s.handleCreateTask)
	mux.HandleFunc("GET /api/v1/tasks/{id}", s.handleGetTask)
	mux.HandleFunc("POST /api/v1/tasks/{id}/pause", s.handlePauseTask)
	mux.HandleFunc("POST /api/v1/tasks/{id}/resume", s.handleResumeTask)
	mux.HandleFunc("POST /api/v1/tasks/{id}/cancel", s.handleCancelTask)
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)

	// Mobile
	mux.HandleFunc("POST /api/v1/mobile/{source_id}/sync", s.handleMobileSync)
	mux.HandleFunc("POST /api/v1/mobile/{source_id}/assets/{asset_id}/frames", s.handleMobileFrames)
	mux.HandleFunc("POST /api/v1/mobile/{source_id}/streams/{stream_id}", s.handleMobileStreamPush)
	mux.HandleFunc("GET /api/v1/mobile/{source_id}/delete-intents", s.handleListDeleteIntents)
	mux.HandleFunc("POST /api/v1/mobile/{source_id}/delete-intents/ack", s.handleMobileAck)
	mux.HandleFunc("POST /api/v1/mobile/{source_id}/delete-intents/{intent_id}/cancel", s.handleMobileCancelDeleteIntent)

	// Settings & proxy
	mux.HandleFunc("GET /api/v1/settings", s.handleGetSettings)
	mux.HandleFunc("PUT /api/v1/settings", s.handlePutSettings)
	mux.HandleFunc("GET /api/v1/settings/pairing-qr", s.handlePairingQR)
	mux.HandleFunc("POST /api/v1/settings/test-decision", s.handleTestDecision)
	mux.HandleFunc("/proxy/", s.handleProxy)
	mux.HandleFunc("/proxy", s.handleProxy)

	// Static frontend fallback
	mux.HandleFunc("/", s.handleStatic)

	return s.middleware(mux)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                   true,
		"version":              "1.0.0",
		"magpie":               s.MagpieBase,
		"auth_required_on_lan": true,
	})
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
		return
	}
	p := r.URL.Path
	if p == "/" {
		p = "/index.html"
	}
	if p == "/favicon.ico" {
		fsys := s.staticFS()
		if _, err := fs.Stat(fsys, "favicon.ico"); err != nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(p)), "/")
	if clean == "" || strings.HasPrefix(clean, "..") {
		writeError(w, http.StatusNotFound, "not found", "not_found")
		return
	}
	fsys := s.staticFS()
	data, err := fs.ReadFile(fsys, clean)
	if err != nil {
		if clean == "index.html" {
			writeError(w, http.StatusInternalServerError, "embedded frontend unavailable", "internal_error")
			return
		}
		writeError(w, http.StatusNotFound, "not found", "not_found")
		return
	}
	ctype := mime.TypeByExtension(filepath.Ext(clean))
	if ctype == "" {
		if strings.HasSuffix(clean, ".html") {
			ctype = "text/html; charset=utf-8"
		} else {
			ctype = "application/octet-stream"
		}
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (s *Server) staticFS() fs.FS {
	if s.StaticFS != nil {
		return s.StaticFS
	}
	return web.StaticFS()
}

func (s *Server) publish(e protocol.SSEEvent) {
	if s.Broker == nil {
		return
	}
	if e.TS == "" {
		e.TS = protocol.NowISO()
	}
	s.Broker.Publish(e)
}

func (s *Server) getDefaultRuleSet(r *http.Request) (*protocol.RuleSet, error) {
	return s.Store.GetActiveRule(r.Context())
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, message, typ string) {
	if typ == "" {
		typ = "error"
	}
	writeJSON(w, code, map[string]any{"error": map[string]string{"message": message, "type": typ}})
}

func writeStoreError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	typ := "internal_error"
	switch {
	case errors.Is(err, store.ErrNotFound):
		code, typ = http.StatusNotFound, "not_found"
	case errors.Is(err, store.ErrConflict):
		code, typ = http.StatusConflict, "conflict"
	case errors.Is(err, store.ErrInvalidArgument):
		code, typ = http.StatusBadRequest, "invalid_argument"
	case errors.Is(err, store.ErrInvalidCheckName):
		code, typ = http.StatusBadRequest, "invalid_check_name"
	}
	writeError(w, code, err.Error(), typ)
}

func decodeJSON(r *http.Request, v any) error {
	if r.Body == nil {
		return fmt.Errorf("empty request body")
	}
	body := io.LimitReader(r.Body, 32<<20)
	dec := json.NewDecoder(body)
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}

func parseID(w http.ResponseWriter, raw string) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid id", "invalid_argument")
		return 0, false
	}
	return id, true
}

func pathWithin(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}
