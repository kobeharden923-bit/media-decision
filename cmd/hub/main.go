package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"media-decision/internal/embed"
	"media-decision/internal/jobs"
	"media-decision/internal/lanaddr"
	"media-decision/internal/media"
	"media-decision/internal/protocol"
	"media-decision/internal/quarantine"
	"media-decision/internal/server"
	"media-decision/internal/store"
	"media-decision/internal/vision"
	"media-decision/web"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func lanAddresses(port int) []string {
	return lanaddr.URLs(strconv.Itoa(port))
}

func main() {
	host := flag.String("host", "127.0.0.1", "listen host")
	port := flag.Int("port", 8787, "listen port")
	dataDir := flag.String("data", "./.decision_studio", "data directory")
	magpie := flag.String("magpie", "http://127.0.0.1:3425", "magpie base URL")
	token := flag.String("token", "magpie", "magpie token")
	authToken := flag.String("auth-token", "", "LAN auth token (optional)")
	requireAuthLocalhost := flag.Bool("require-auth-localhost", false, "require auth token from localhost too")
	noNotify := flag.Bool("no-notify", false, "disable desktop notifications on task completion")
	noVision := flag.Bool("no-vision", false, "disable local Apple Vision helper/indexing")
	noEmbed := flag.Bool("no-embed", false, "disable local SigLIP 2 embedding/indexing")
	flag.Parse()

	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		log.Fatalf("create data dir: %v", err)
	}
	st, err := store.Open(filepath.Join(*dataDir, "hub.db"))
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	tokenVal, err := st.EnsureAuthToken(ctx, *authToken)
	if err != nil {
		log.Fatalf("ensure auth token: %v", err)
	}
	cfg, err := st.GetSettings(ctx)
	if err != nil {
		log.Fatalf("load settings: %v", err)
	}
	broker := jobs.NewBroker()
	previewer := media.NewPreviewer(filepath.Join(*dataDir, "previews"), cfg.PreviewCacheMaxMB)
	runner := jobs.NewRunner(st, broker, previewer)
	if !*noNotify {
		runner.Notify = jobs.SendDesktopNotification
	}
	if err := runner.Recover(ctx); err != nil {
		log.Fatalf("recover tasks: %v", err)
	}
	var visionAnalyzer vision.Analyzer
	if *noVision {
		visionAnalyzer = vision.NewDisabledAnalyzer()
	} else {
		visionAnalyzer = vision.NewSubprocessAnalyzer(vision.ResolveHelperBinary())
	}
	visionIndexer := vision.NewIndexer(st, previewer, visionAnalyzer, broker)
	defer visionIndexer.Close()
	var embedder embed.Embedder
	if *noEmbed {
		embedder = embed.NewDisabledEmbedder()
	} else {
		embedder = embed.NewDefaultSubprocessEmbedder()
	}
	embedIndexer := embed.NewIndexer(st, previewer, embedder, broker)
	defer embedder.Close()
	defer embedIndexer.Close()
	runner.Embedder = embedder
	runner.OnTaskFinished = func(sourceID string) {
		visionIndexer.EnqueueSource(sourceID)
		embedIndexer.EnqueueSource(sourceID)
	}
	srv := &server.Server{
		Store:                  st,
		Previewer:              previewer,
		Quarantine:             quarantine.New(),
		Broker:                 broker,
		Runner:                 runner,
		VisionIndexer:          visionIndexer,
		Embedder:               embedder,
		EmbedIndexer:           embedIndexer,
		MagpieBase:             *magpie,
		MagpieToken:            *token,
		StaticFS:               web.StaticFS(),
		RequireAuthOnLocalhost: *requireAuthLocalhost,
	}
	if visionAnalyzer.Available() {
		if sources, err := st.ListSources(ctx); err == nil {
			for _, src := range sources {
				visionIndexer.EnqueueSource(src.ID)
			}
		}
	}
	if embedder.Available() {
		if sources, err := st.ListSources(ctx); err == nil {
			for _, src := range sources {
				embedIndexer.EnqueueSource(src.ID)
			}
		}
	}
	httpSrv := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", *host, *port),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	fmt.Printf("Decision Hub listening on http://%s:%d\n", *host, *port)
	fmt.Printf("  data:          %s\n", *dataDir)
	fmt.Printf("  magpie:        %s\n", *magpie)
	fmt.Printf("  auth token:    %s\n", tokenVal)
	for _, u := range lanAddresses(*port) {
		fmt.Printf("  LAN:           %s\n", u)
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-sigCh:
	case err := <-errCh:
		if err != nil {
			log.Printf("http server error: %v", err)
		}
	}
	// Pause running tasks gracefully before shutdown.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if tasks, err := st.ListTasks(shutdownCtx, ""); err == nil {
		for _, t := range tasks {
			if t.Status == protocol.TaskStatusRunning {
				pctx, pcancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = runner.Pause(pctx, t.ID)
				pcancel()
			}
		}
	}
	_ = httpSrv.Shutdown(shutdownCtx)
	srv.Close()
	fmt.Println("Decision Hub stopped.")
}
