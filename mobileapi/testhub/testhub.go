// Package testhub builds the real Phase 1 Decision Hub HTTP server in-process
// for tests living in the separate mobile module. It intentionally exports
// only net/http types so callers never need to name internal packages.
package testhub

import (
	"context"
	"net/http"
	"os"

	"media-decision/internal/decision"
	"media-decision/internal/jobs"
	"media-decision/internal/media"
	"media-decision/internal/protocol"
	"media-decision/internal/quarantine"
	"media-decision/internal/server"
	"media-decision/internal/store"
	"media-decision/web"
)

// Options configures the in-process hub.
type Options struct {
	// DSN is the SQLite data source; defaults to ":memory:".
	DSN string
	// AuthToken is the hub LAN auth token; defaults to "secret-token".
	AuthToken string
	// PreviewDir stores preview frames. A temporary directory is used when empty.
	PreviewDir string
	// Transport is used for decision engine and /proxy requests.
	Transport http.RoundTripper
	// RequireAuthOnLocalhost forces Bearer auth even for loopback requests.
	RequireAuthOnLocalhost bool
}

// Env is a running in-process hub.
type Env struct {
	Handler http.Handler
	closeFn func() error
}

// New constructs the real Phase 1 server with a mockable decision transport.
func New(opts Options) (*Env, error) {
	dsn := opts.DSN
	if dsn == "" {
		dsn = ":memory:"
	}
	st, err := store.Open(dsn)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	token := opts.AuthToken
	if token == "" {
		token = "secret-token"
	}
	if _, err := st.EnsureAuthToken(ctx, token); err != nil {
		st.Close()
		return nil, err
	}
	previewDir := opts.PreviewDir
	var tempDir string
	if previewDir == "" {
		d, err := os.MkdirTemp("", "decision-hub-testhub-")
		if err != nil {
			st.Close()
			return nil, err
		}
		tempDir = d
		previewDir = d
	}
	tr := opts.Transport
	if tr == nil {
		tr = http.DefaultTransport
	}
	client := &http.Client{Transport: tr}
	broker := jobs.NewBroker()
	previewer := media.NewPreviewer(previewDir, 128)
	runner := jobs.NewRunner(st, broker, previewer)
	runner.EngineFactory = func(cfg protocol.Settings) decision.Engine {
		return decision.D1{Endpoint: cfg.Endpoint, Model: cfg.Model, APIKey: cfg.APIKey, Client: client}
	}
	srv := &server.Server{
		Store:                  st,
		Previewer:              previewer,
		Quarantine:             quarantine.New(),
		Broker:                 broker,
		Runner:                 runner,
		MagpieBase:             "http://magpie.test",
		MagpieToken:            "magpie-token",
		StaticFS:               web.StaticFS(),
		HTTPClient:             client,
		RequireAuthOnLocalhost: opts.RequireAuthOnLocalhost,
	}
	return &Env{
		Handler: srv.Handler(),
		closeFn: func() error {
			srv.Close()
			if tempDir != "" {
				_ = os.RemoveAll(tempDir)
			}
			return st.Close()
		},
	}, nil
}

// Close releases the store and temporary preview directory.
func (e *Env) Close() error {
	if e == nil || e.closeFn == nil {
		return nil
	}
	return e.closeFn()
}
