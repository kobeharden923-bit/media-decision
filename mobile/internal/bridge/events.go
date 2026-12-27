package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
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
// configured, reconnects immediately when HubURL/AuthToken/SourceID changes,
// and backs off 1s -> 2s -> 5s on failures until ctx is canceled.
func (b *Bridge) StartEventLoop(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan struct{})
	b.eventMu.Lock()
	b.eventDone = done
	b.eventMu.Unlock()
	b.SyncKeepAlive(ctx)
	b.startKeepAliveMonitor(ctx)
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
			b.cancelAllMediaStreams()
			return
		}
		cfg := b.Config()
		base := strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
		if base == "" {
			attempt = 0
			select {
			case <-ctx.Done():
				b.cancelAllMediaStreams()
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
			b.cancelAllMediaStreams()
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
				b.cancelAllMediaStreams()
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
			b.cancelAllMediaStreams()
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
	eventsURL := base + "/api/v1/events"
	if strings.TrimSpace(cfg.SourceID) != "" {
		q := url.Values{}
		q.Set("client", "mobile")
		q.Set("source_id", cfg.SourceID)
		eventsURL += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, eventsURL, nil)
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
	b.eventConnected.Store(true)
	defer b.eventConnected.Store(false)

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
			hubEv := HubEvent{Event: ev, Data: strings.Join(dataLines, "\n")}
			b.emitHubEvent(hubEv)
			switch ev {
			case "media.stream_request":
				b.handleMediaStreamRequestEvent(hubEv)
			case "media.stream_cancel":
				b.handleMediaStreamCancelEvent(hubEv)
			}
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

type hubSSEPayload struct {
	Type     string          `json:"type"`
	SourceID string          `json:"source_id"`
	AssetID  int64           `json:"asset_id"`
	Data     json.RawMessage `json:"data"`
}

type mediaStreamRequestPayload struct {
	StreamID  string `json:"stream_id"`
	SourceID  string `json:"source_id"`
	AssetID   int64  `json:"asset_id"`
	AssetKey  string `json:"asset_key"`
	MediaType string `json:"media_type"`
	Filename  string `json:"filename"`
	Method    string `json:"method"`
	Range     string `json:"range"`
}

type mediaStreamCancelPayload struct {
	StreamID string `json:"stream_id"`
	SourceID string `json:"source_id"`
}

var loopbackStreamClient = &http.Client{
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          8,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 0,
	},
}

func (b *Bridge) invalidateMediaServer(ep MediaStreamEndpoint) {
	b.mediaEndpointMu.Lock()
	if b.mediaEndpoint != nil && *b.mediaEndpoint == ep {
		b.mediaEndpoint = nil
	}
	b.mediaEndpointMu.Unlock()
}

func (b *Bridge) ensureMediaServer(ctx context.Context) (MediaStreamEndpoint, error) {
	b.mediaEndpointMu.Lock()
	defer b.mediaEndpointMu.Unlock()
	if b.mediaEndpoint != nil {
		return *b.mediaEndpoint, nil
	}
	provider, ok := b.lib.(MediaStreamProvider)
	if !ok {
		return MediaStreamEndpoint{}, errors.New("当前手机端不支持原媒体流服务")
	}
	ep, err := provider.StartMediaServer(ctx)
	if err != nil {
		return MediaStreamEndpoint{}, err
	}
	if strings.TrimSpace(ep.BaseURL) == "" || strings.TrimSpace(ep.Token) == "" {
		return MediaStreamEndpoint{}, errors.New("原生媒体流服务返回了无效地址")
	}
	b.mediaEndpoint = &ep
	return ep, nil
}

func (b *Bridge) restartMediaServer(ctx context.Context, stale MediaStreamEndpoint) (MediaStreamEndpoint, error) {
	b.mediaEndpointMu.Lock()
	defer b.mediaEndpointMu.Unlock()
	if b.mediaEndpoint != nil && *b.mediaEndpoint != stale {
		return *b.mediaEndpoint, nil
	}
	b.mediaEndpoint = nil
	var (
		ep  MediaStreamEndpoint
		err error
	)
	if restarter, ok := b.lib.(MediaStreamRestarter); ok {
		ep, err = restarter.RestartMediaServer(ctx)
	} else if provider, ok := b.lib.(MediaStreamProvider); ok {
		ep, err = provider.StartMediaServer(ctx)
	} else {
		return MediaStreamEndpoint{}, errors.New("当前手机端不支持原媒体流服务")
	}
	if err != nil {
		return MediaStreamEndpoint{}, err
	}
	if strings.TrimSpace(ep.BaseURL) == "" || strings.TrimSpace(ep.Token) == "" {
		return MediaStreamEndpoint{}, errors.New("原生媒体流服务返回了无效地址")
	}
	b.mediaEndpoint = &ep
	return ep, nil
}

func (b *Bridge) handleMediaStreamRequestEvent(ev HubEvent) {
	var sse hubSSEPayload
	if err := json.Unmarshal([]byte(ev.Data), &sse); err != nil {
		return
	}
	var req mediaStreamRequestPayload
	if err := json.Unmarshal(sse.Data, &req); err != nil {
		return
	}
	sourceID := sse.SourceID
	if sourceID == "" {
		sourceID = req.SourceID
	}
	cfg := b.Config()
	if sourceID == "" || sourceID != cfg.SourceID {
		return
	}
	if req.StreamID == "" || req.AssetKey == "" {
		return
	}
	req.SourceID = sourceID
	if req.AssetID == 0 {
		req.AssetID = sse.AssetID
	}
	b.markActivity()

	b.streamsMu.Lock()
	if b.activeStreams == nil {
		b.activeStreams = map[string]context.CancelFunc{}
	}
	if _, exists := b.activeStreams[req.StreamID]; exists {
		b.streamsMu.Unlock()
		return
	}
	streamCtx, cancel := context.WithCancel(context.Background())
	b.activeStreams[req.StreamID] = cancel
	b.streamsMu.Unlock()

	go func() {
		defer func() {
			cancel()
			b.streamsMu.Lock()
			delete(b.activeStreams, req.StreamID)
			b.streamsMu.Unlock()
		}()
		defer b.markActivity()
		select {
		case b.streamSem <- struct{}{}:
			defer func() { <-b.streamSem }()
		case <-streamCtx.Done():
			return
		}
		b.runMediaStream(streamCtx, cfg, req)
	}()
}

func (b *Bridge) handleMediaStreamCancelEvent(ev HubEvent) {
	var sse hubSSEPayload
	if err := json.Unmarshal([]byte(ev.Data), &sse); err != nil {
		return
	}
	var payload mediaStreamCancelPayload
	_ = json.Unmarshal(sse.Data, &payload)
	streamID := payload.StreamID
	if streamID == "" {
		return
	}
	b.streamsMu.Lock()
	cancel := b.activeStreams[streamID]
	b.streamsMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (b *Bridge) cancelAllMediaStreams() {
	b.streamsMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(b.activeStreams))
	for _, c := range b.activeStreams {
		cancels = append(cancels, c)
	}
	b.streamsMu.Unlock()
	for _, c := range cancels {
		c()
	}
}

func (b *Bridge) runMediaStream(ctx context.Context, cfg Config, req mediaStreamRequestPayload) {
	defer b.markActivity()
	reqCfg := cfg
	if req.SourceID != "" {
		reqCfg.SourceID = req.SourceID
	}
	fail := func(msg string) {
		b.pushStreamErrorWithSource(ctx, reqCfg, req.SourceID, req.StreamID, msg)
	}
	endpoint, err := b.ensureMediaServer(ctx)
	if err != nil {
		fail(err.Error())
		return
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method != http.MethodHead {
		method = http.MethodGet
	}
	doLocal := func(ep MediaStreamEndpoint) (*http.Response, error) {
		localURL := strings.TrimRight(ep.BaseURL, "/") + "/media?localId=" + url.QueryEscape(req.AssetKey)
		localReq, err := http.NewRequestWithContext(ctx, method, localURL, nil)
		if err != nil {
			return nil, err
		}
		localReq.Header.Set("X-Stream-Token", ep.Token)
		if req.Range != "" {
			localReq.Header.Set("Range", req.Range)
		}
		return loopbackStreamClient.Do(localReq)
	}
	localResp, err := doLocal(endpoint)
	if err != nil && ctx.Err() == nil {
		// The iOS host can reclaim the loopback listening socket while the app
		// is suspended. Force the native plugin to rebind a fresh port once
		// before retrying so we never get handed back the same defunct socket.
		if retryEP, retryErr := b.restartMediaServer(ctx, endpoint); retryErr == nil {
			endpoint = retryEP
			localResp, err = doLocal(endpoint)
		}
	}
	if err != nil {
		fail(err.Error())
		return
	}
	defer localResp.Body.Close()

	status := localResp.StatusCode
	errMsg := ""
	noBody := method == http.MethodHead || status >= 400
	if status >= 400 {
		body, _ := io.ReadAll(io.LimitReader(localResp.Body, 4096))
		errMsg = strings.TrimSpace(string(body))
		if errMsg == "" {
			errMsg = http.StatusText(status)
		}
	}
	pushURL := fmt.Sprintf("%s/api/v1/mobile/%s/streams/%s",
		strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/"),
		url.PathEscape(req.SourceID), url.PathEscape(req.StreamID))
	var body io.Reader = http.NoBody
	contentLength := int64(0)
	if !noBody {
		body = localResp.Body
		contentLength = localResp.ContentLength
	}
	pushReq, err := http.NewRequestWithContext(ctx, http.MethodPost, pushURL, body)
	if err != nil {
		fail(err.Error())
		return
	}
	if cfg.AuthToken != "" {
		pushReq.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	}
	pushReq.Header.Set("Content-Type", "application/octet-stream")
	pushReq.Header.Set("X-Stream-Status", strconv.Itoa(status))
	if ct := localResp.Header.Get("Content-Type"); ct != "" {
		pushReq.Header.Set("X-Stream-Content-Type", ct)
	}
	if cl := localResp.Header.Get("Content-Length"); cl != "" {
		pushReq.Header.Set("X-Stream-Content-Length", cl)
	} else if localResp.ContentLength >= 0 {
		pushReq.Header.Set("X-Stream-Content-Length", strconv.FormatInt(localResp.ContentLength, 10))
	}
	if cr := localResp.Header.Get("Content-Range"); cr != "" {
		pushReq.Header.Set("X-Stream-Content-Range", cr)
	}
	if ar := localResp.Header.Get("Accept-Ranges"); ar != "" {
		pushReq.Header.Set("X-Stream-Accept-Ranges", ar)
	}
	if errMsg != "" {
		pushReq.Header.Set("X-Stream-Error", errMsg)
	}
	if noBody {
		pushReq.Header.Set("X-Stream-No-Body", "1")
		pushReq.ContentLength = 0
	} else if contentLength >= 0 {
		pushReq.ContentLength = contentLength
	} else {
		pushReq.ContentLength = -1
	}
	client := &http.Client{Transport: b.currentTransport()}
	resp, err := client.Do(pushReq)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
}

func (b *Bridge) pushStreamErrorWithSource(ctx context.Context, cfg Config, sourceID, streamID, message string) {
	if ctx.Err() != nil || strings.TrimSpace(streamID) == "" {
		return
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
	target := fmt.Sprintf("%s/api/v1/mobile/%s/streams/%s", base, url.PathEscape(sourceID), url.PathEscape(streamID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, http.NoBody)
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if cfg.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	}
	req.Header.Set("X-Stream-Status", "502")
	req.Header.Set("X-Stream-Error", message)
	req.Header.Set("X-Stream-No-Body", "1")
	req.ContentLength = 0
	client := &http.Client{Transport: b.currentTransport()}
	resp, err := client.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
	}
}
