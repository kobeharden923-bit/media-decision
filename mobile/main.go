package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo"
	"media-decision-mobile/internal/bridge"
	"media-decision-mobile/ui"
)

var hubEvent = mygo.NewEvent[bridge.HubEvent]("hub:event")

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
	mygo.App.OnDidBecomeActive(func() { br.OnAppForeground() })
	mygo.App.OnDidResignActive(func() { br.OnAppBackground() })
	handler := bridge.NewHubProxy(br, ui.StaticFS())

	// SetFrontend keeps the standard mygo://localhost frontend serving path
	// wired; handling the "mygo" scheme with HubProxy lets every same-origin
	// request (standalone mobile UI, /_mobile/*, /api/*, SSE) pass
	// through one handler without WebView CORS or mixed-content issues.
	mygo.SetFrontend(ui.StaticFS())
	if err := mygo.Protocol.Handle("mygo", handler); err != nil {
		log.Fatalf("register mygo protocol handler: %v", err)
	}

	mygo.Bind(&bridge.MobileService{Bridge: br})

	eventCtx, cancelEvents := context.WithCancel(context.Background())
	mygo.App.WhenReady(func() {
		win := mygo.NewWindow(mygo.WindowOptions{
			Title:  "Decision Studio",
			URL:    "/",
			Width:  430,
			Height: 860,
		})
		br.SetEventSink(func(ev bridge.HubEvent) {
			_ = hubEvent.Emit(win, ev)
		})
		br.StartEventLoop(eventCtx)
		win.OnClosed(func() { cancelEvents() })
		mygo.App.OnWillQuit(func(e *mygo.QuitEvent) { cancelEvents() })
		win.Page().SetPermissionHandler(func(req mygo.PermissionRequest) bool {
			return strings.HasPrefix(req.Origin, "mygo://") || strings.HasPrefix(req.Origin, "https://mygo.localhost")
		})
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatalf("run Decision Studio: %v", err)
	}
}
