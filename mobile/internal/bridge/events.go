package bridge

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// HubEvent is one SSE event forwarded from the Hub to the native shell via
// the mygo "hub:event" event. Data is the raw JSON/text payload string.
type HubEvent struct {
	Event string `json:"event"`
	Data  string `json:"data,omitempty"`
}

// SetEventSink registers the callback that receives Hub SSE events. It may be
// called before StartEventLoop.
func (b *Bridge) SetEventSink(fn func(HubEvent)) {
	b.eventMu.Lock()
	b.eventSink = fn
	b.eventMu.Unlock()
}

func (b *Bridge) notifyEventLoop() {
	if b.eventNotify == nil {
		return
	}
	select {
	case b.eventNotify <- struct{}{}:
	default:
	}
}

func (b *Bridge) emitHubEvent(ev HubEvent) {
	b.eventMu.Lock()
	sink := b.eventSink
	b.eventMu.Unlock()
	if sink != nil {
		sink(ev)
	}
}

// StartEventLoop starts a background goroutine that directly connects to the
// Hub /api/v1/events stream (bypassing the WebView proxy, whose Android
// WebResourceResponse buffers SSE chunks). It silently waits while no Hub is
// configured, reconnects immediately when HubURL/AuthToken changes, and backs
// off 1s -> 2s -> 5s on failures until ctx is canceled.
func (b *Bridge) StartEventLoop(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan struct{})
	b.eventMu.Lock()
	b.eventDone = done
	b.eventMu.Unlock()
	go func() {
		defer close(done)
		b.eventLoop(ctx)
	}()
}

func (b *Bridge) eventLoop(ctx context.Context) {
	backoff := []time.Duration{time.Second, 2 * time.Second, 5 * time.Second}
	attempt := 0
	for {
		if ctx.Err() != nil {
			return
		}
		cfg := b.Config()
		base := strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
		if base == "" {
			attempt = 0
			select {
			case <-ctx.Done():
				return
			case <-b.eventNotify:
				continue
			}
		}

		streamCtx, cancel := context.WithCancel(ctx)
		result := make(chan error, 1)
		go func() {
			result <- b.streamHubEvents(streamCtx, cfg)
		}()

		select {
		case <-ctx.Done():
			cancel()
			<-result
			return
		case <-b.eventNotify:
			// Configuration changed: close the old stream and reconnect now.
			cancel()
			<-result
			attempt = 0
			continue
		case err := <-result:
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err != nil && err != context.Canceled {
				// Connection failed or ended; fall through to backoff.
			}
		}

		wait := backoff[attempt]
		if attempt < len(backoff)-1 {
			attempt++
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-b.eventNotify:
			// Config changed during backoff: reconnect immediately.
			timer.Stop()
			attempt = 0
		case <-timer.C:
		}
	}
}

func (b *Bridge) streamHubEvents(ctx context.Context, cfg Config) error {
	base := strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
	if base == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/events", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if cfg.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	}
	resp, err := b.proxyHTTPClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("Hub events HTTP %d", resp.StatusCode)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 2<<20)
	event := ""
	var dataLines []string
	flush := func() {
		if event != "" || len(dataLines) > 0 {
			ev := event
			if ev == "" {
				ev = "message"
			}
			b.emitHubEvent(HubEvent{Event: ev, Data: strings.Join(dataLines, "\n")})
		}
		event = ""
		dataLines = nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field := line
		value := ""
		if i := strings.IndexByte(line, ':'); i >= 0 {
			field = line[:i]
			value = line[i+1:]
			if strings.HasPrefix(value, " ") {
				value = value[1:]
			}
		}
		switch field {
		case "event":
			event = strings.TrimSpace(value)
		case "data":
			dataLines = append(dataLines, value)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	flush()
	return ctx.Err()
}
