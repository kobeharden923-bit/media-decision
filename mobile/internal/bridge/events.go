package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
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
			hubEv := HubEvent{Event: ev, Data: strings.Join(dataLines, "\n")}
			b.emitHubEvent(hubEv)
			if ev == "media.requested" {
				b.handleMediaRequestedEvent(hubEv)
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

const maxMediaExportBytes = int64(256 << 20)

type hubSSEPayload struct {
	Type     string          `json:"type"`
	SourceID string          `json:"source_id"`
	AssetID  int64           `json:"asset_id"`
	Data     json.RawMessage `json:"data"`
}

type mediaRequestedPayload struct {
	SourceID  string `json:"source_id"`
	RequestID string `json:"request_id"`
	AssetID   int64  `json:"asset_id"`
	AssetKey  string `json:"asset_key"`
	MediaType string `json:"media_type"`
	Filename  string `json:"filename"`
}

func (b *Bridge) handleMediaRequestedEvent(ev HubEvent) {
	var sse hubSSEPayload
	if err := json.Unmarshal([]byte(ev.Data), &sse); err != nil {
		return
	}
	var req mediaRequestedPayload
	_ = json.Unmarshal(sse.Data, &req)
	sourceID := sse.SourceID
	if sourceID == "" {
		sourceID = req.SourceID
	}
	// Always read the live config: SourceID is written only on first sync and
	// does not restart the SSE stream (HubURL/AuthToken are unchanged).
	cfg := b.Config()
	if sourceID == "" || sourceID != cfg.SourceID {
		return
	}
	assetID := sse.AssetID
	if assetID == 0 {
		assetID = req.AssetID
	}
	if assetID == 0 || req.AssetKey == "" {
		return
	}
	b.mediaUploadsMu.Lock()
	if b.mediaUploads == nil {
		b.mediaUploads = map[int64]struct{}{}
	}
	if _, busy := b.mediaUploads[assetID]; busy {
		b.mediaUploadsMu.Unlock()
		return
	}
	b.mediaUploads[assetID] = struct{}{}
	b.mediaUploadsMu.Unlock()

	// Snapshot config + request payload for the async upload.
	uploadCfg := cfg
	uploadReq := req
	uploadReq.SourceID = sourceID
	uploadReq.AssetID = assetID
	go func() {
		defer func() {
			b.mediaUploadsMu.Lock()
			delete(b.mediaUploads, assetID)
			b.mediaUploadsMu.Unlock()
		}()
		b.uploadRequestedMedia(uploadCfg, uploadReq)
	}()
}

func (b *Bridge) uploadRequestedMedia(cfg Config, req mediaRequestedPayload) {
	fail := func(msg string) {
		b.reportMediaError(cfg, req.SourceID, req.AssetID, req.RequestID, msg)
	}
	exporter, ok := b.lib.(MediaExporter)
	if !ok {
		fail("当前手机端不支持原视频导出")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	exported, err := exporter.ExportMedia(ctx, ExportMediaRequest{
		LocalID:   req.AssetKey,
		MediaType: req.MediaType,
		MaxBytes:  maxMediaExportBytes,
	})
	if err != nil {
		fail(err.Error())
		return
	}
	if exported.Path != "" {
		defer os.Remove(exported.Path)
	}
	if exported.Path == "" {
		fail("导出文件路径为空")
		return
	}
	if exported.Size > maxMediaExportBytes {
		fail(fmt.Sprintf("原文件超过 %d MB 上限", maxMediaExportBytes>>20))
		return
	}
	f, err := os.Open(exported.Path)
	if err != nil {
		fail(err.Error())
		return
	}
	defer f.Close()

	base := strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
	endpoint := fmt.Sprintf("%s/api/v1/mobile/%s/assets/%d/media", base, url.PathEscape(req.SourceID), req.AssetID)
	q := url.Values{}
	if req.RequestID != "" {
		q.Set("request_id", req.RequestID)
	}
	if encoded := q.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, f)
	if err != nil {
		fail(err.Error())
		return
	}
	if cfg.AuthToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	}
	mimeType := strings.TrimSpace(exported.MimeType)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	httpReq.Header.Set("Content-Type", mimeType)
	if exported.Size > 0 {
		httpReq.ContentLength = exported.Size
	} else if st, serr := f.Stat(); serr == nil {
		httpReq.ContentLength = st.Size()
	}
	client := &http.Client{Transport: b.currentTransport(), Timeout: 3 * time.Minute}
	resp, err := client.Do(httpReq)
	if err != nil {
		fail(err.Error())
		return
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fail(fmt.Sprintf("上传原文件失败: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(body))))
	}
}

func (b *Bridge) reportMediaError(cfg Config, sourceID string, assetID int64, requestID, message string) {
	base := strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
	if base == "" {
		return
	}
	payload, _ := json.Marshal(map[string]any{"request_id": requestID, "error": message})
	endpoint := fmt.Sprintf("%s/api/v1/mobile/%s/assets/%d/media-error", base, url.PathEscape(sourceID), assetID)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	}
	client := &http.Client{Transport: b.currentTransport(), Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
	}
}
