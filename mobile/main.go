package main

import (
	"log"
	"os"
	"path/filepath"

	"github.com/egoist/mygo"
	"media-decision-mobile/internal/bridge"
	"media-decision/web"
)

func main() {
	mygo.App.SetName("Decision Studio")
	mygo.App.SetVersion("1.0.0")

	dataDir, err := mygo.App.Path(mygo.PathUserData)
	if err != nil || dataDir == "" {
		dataDir = filepath.Join(".", ".decision_studio_mobile")
		if mkErr := os.MkdirAll(dataDir, 0o755); mkErr != nil {
			log.Fatalf("create mobile data dir: %v", mkErr)
		}
	}

	cfgStore, err := bridge.NewConfigStore(dataDir)
	if err != nil {
		log.Fatalf("open mobile config: %v", err)
	}
	lib := newPlatformPhotoLibrary()
	br := bridge.NewBridge(cfgStore, lib)
	handler := bridge.NewHubProxy(br, web.StaticFS())

	// SetFrontend keeps the standard mygo://localhost frontend serving path
	// wired; handling the "mygo" scheme with HubProxy lets every same-origin
	// request (static files, /_mobile/*, /api/*, /health, /proxy/*, SSE) pass
	// through one handler without WebView CORS or mixed-content issues.
	mygo.SetFrontend(web.StaticFS())
	if err := mygo.Protocol.Handle("mygo", handler); err != nil {
		log.Fatalf("register mygo protocol handler: %v", err)
	}

	mygo.Bind(&bridge.MobileService{Bridge: br})

	mygo.App.WhenReady(func() {
		mygo.NewWindow(mygo.WindowOptions{
			Title:  "Decision Studio",
			URL:    "/",
			Width:  430,
			Height: 860,
		})
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatalf("run Decision Studio: %v", err)
	}
}
