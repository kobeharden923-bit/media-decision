package server

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"media-decision/internal/protocol"
)

type streamHeaders struct {
	Status        int
	ContentType   string
	ContentLength int64
	ContentRange  string
	AcceptRanges  string
	ErrMsg        string
}

type streamAttachment struct {
	headers streamHeaders
	pr      *io.PipeReader
}

type pendingStream struct {
	sourceID    string
	readyCh     chan *streamAttachment
	offlineCh   chan struct{}
	offlineOnce sync.Once
	doneCh      chan struct{}
	doneOnce    sync.Once
}

func newPendingStream(sourceID string) *pendingStream {
	return &pendingStream{
		sourceID:  sourceID,
		readyCh:   make(chan *streamAttachment, 1),
		offlineCh: make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
}
func (p *pendingStream) markOffline() {
	p.offlineOnce.Do(func() { close(p.offlineCh) })
}
func (p *pendingStream) finish() {
	p.doneOnce.Do(func() { close(p.doneCh) })
}

// IsMobileOnline reports whether at least one native SSE connection is active.
func (s *Server) IsMobileOnline(sourceID string) bool {
	s.mobileConnMu.Lock()
	defer s.mobileConnMu.Unlock()
	return s.mobileConns[sourceID] > 0
}

func (s *Server) registerMobileConn(sourceID string) {
	s.mobileConnMu.Lock()
	if s.mobileConns == nil {
		s.mobileConns = map[string]int{}
	}
	prev := s.mobileConns[sourceID]
	s.mobileConns[sourceID] = prev + 1
	s.mobileConnMu.Unlock()
	if prev == 0 {
		s.broadcastMobilePresence(sourceID, true)
	}
}

func (s *Server) unregisterMobileConn(sourceID string) {
	s.mobileConnMu.Lock()
	prev := s.mobileConns[sourceID]
	now := prev - 1
	if now <= 0 {
		delete(s.mobileConns, sourceID)
	} else {
		s.mobileConns[sourceID] = now
	}
	s.mobileConnMu.Unlock()
	if prev > 0 && now <= 0 {
		s.broadcastMobilePresence(sourceID, false)
		s.failPendingStreams(sourceID)
	}
}

func (s *Server) broadcastMobilePresence(sourceID string, online bool) {
	data, _ := json.Marshal(map[string]any{"source_id": sourceID, "online": online})
	s.publish(protocol.SSEEvent{Type: "mobile.presence", SourceID: sourceID, Data: data})
}

func (s *Server) failPendingStreams(sourceID string) {
	s.streamsMu.Lock()
	list := make([]*pendingStream, 0)
	for id, ps := range s.streams {
		if ps.sourceID == sourceID {
			list = append(list, ps)
			delete(s.streams, id)
		}
	}
	s.streamsMu.Unlock()
	for _, ps := range list {
		ps.markOffline()
	}
}

func (s *Server) registerStream(streamID string, ps *pendingStream) {
	s.streamsMu.Lock()
	if s.streams == nil {
		s.streams = map[string]*pendingStream{}
	}
	s.streams[streamID] = ps
	s.streamsMu.Unlock()
}

func (s *Server) removeStream(streamID string) {
	s.streamsMu.Lock()
	delete(s.streams, streamID)
	s.streamsMu.Unlock()
}

func (s *Server) takeStream(streamID string) *pendingStream {
	s.streamsMu.Lock()
	ps := s.streams[streamID]
	if ps != nil {
		delete(s.streams, streamID)
	}
	s.streamsMu.Unlock()
	return ps
}

func (s *Server) cancelMobileStream(streamID, sourceID string) {
	data, _ := json.Marshal(map[string]any{"stream_id": streamID, "source_id": sourceID})
	s.publish(protocol.SSEEvent{Type: "media.stream_cancel", SourceID: sourceID, Data: data})
}

func etagMatches(header, etag string) bool {
	for _, part := range strings.Split(header, ",") {
		v := strings.TrimSpace(part)
		if v == "" {
			continue
		}
		if v == "*" {
			return true
		}
		if strings.TrimPrefix(v, "W/") == etag {
			return true
		}
	}
	return false
}

func fallbackContentType(asset *protocol.Asset) string {
	if asset != nil {
		if ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(asset.Filename))); ct != "" {
			return ct
		}
		if asset.MediaType == protocol.MediaTypeVideo {
			return "video/mp4"
		}
		if asset.MediaType == protocol.MediaTypeImage {
			return "image/jpeg"
		}
	}
	return "application/octet-stream"
}

func (s *Server) proxyMobileMediaStream(w http.ResponseWriter, r *http.Request, asset *protocol.Asset) {
	// Non-Range ETag 304 shortcut: never wakes the phone.
	if r.Header.Get("Range") == "" && asset.Fingerprint != "" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		etag := fmt.Sprintf("\"%s\"", asset.Fingerprint)
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", "private, max-age=300")
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if !s.IsMobileOnline(asset.SourceID) {
		writeError(w, http.StatusServiceUnavailable, "手机端未在线，请打开手机端 Decision Studio 并保持同一局域网", "mobile_offline")
		return
	}
	streamID := protocol.NewHexID()
	ps := newPendingStream(asset.SourceID)
	s.registerStream(streamID, ps)
	defer func() {
		ps.finish()
		s.removeStream(streamID)
	}()
	data, _ := json.Marshal(map[string]any{
		"stream_id":  streamID,
		"source_id":  asset.SourceID,
		"asset_id":   asset.ID,
		"asset_key":  asset.AssetKey,
		"media_type": asset.MediaType,
		"filename":   asset.Filename,
		"method":     r.Method,
		"range":      r.Header.Get("Range"),
	})
	s.publish(protocol.SSEEvent{Type: "media.stream_request", SourceID: asset.SourceID, AssetID: asset.ID, Data: data})

	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	var att *streamAttachment
	select {
	case <-r.Context().Done():
		s.cancelMobileStream(streamID, asset.SourceID)
		return
	case <-timer.C:
		s.cancelMobileStream(streamID, asset.SourceID)
		writeError(w, http.StatusGatewayTimeout, "等待手机端响应超时", "mobile_stream_timeout")
		return
	case <-ps.offlineCh:
		writeError(w, http.StatusServiceUnavailable, "手机端未在线，请打开手机端 Decision Studio 并保持同一局域网", "mobile_offline")
		return
	case att = <-ps.readyCh:
	}
	if att == nil {
		writeError(w, http.StatusBadGateway, "手机端未返回媒体数据", "mobile_stream_error")
		return
	}
	hdrs := att.headers
	if hdrs.ErrMsg != "" || hdrs.Status >= 400 {
		if att.pr != nil {
			_ = att.pr.Close()
		}
		status := hdrs.Status
		if status < 400 {
			status = http.StatusBadGateway
		}
		if status > 599 {
			status = http.StatusBadGateway
		}
		msg := strings.TrimSpace(hdrs.ErrMsg)
		if msg == "" {
			msg = http.StatusText(status)
		}
		writeError(w, status, msg, "mobile_stream_error")
		return
	}
	status := hdrs.Status
	if status < 100 || status > 599 {
		status = http.StatusOK
	}
	ctype := hdrs.ContentType
	if ctype == "" {
		ctype = fallbackContentType(asset)
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Accept-Ranges", "bytes")
	if hdrs.ContentRange != "" {
		w.Header().Set("Content-Range", hdrs.ContentRange)
	}
	if hdrs.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(hdrs.ContentLength, 10))
	}
	if asset.Fingerprint != "" {
		w.Header().Set("ETag", fmt.Sprintf("\"%s\"", asset.Fingerprint))
	}
	rangePresent := r.Header.Get("Range") != "" || status == http.StatusPartialContent
	if !rangePresent && status == http.StatusOK && asset.MediaType == protocol.MediaTypeImage {
		w.Header().Set("Cache-Control", "private, max-age=300")
	} else {
		w.Header().Set("Cache-Control", "private, max-age=60")
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead || att.pr == nil {
		if att.pr != nil {
			_ = att.pr.Close()
		}
		return
	}

	copyDone := make(chan struct{})
	go func() {
		select {
		case <-r.Context().Done():
			_ = att.pr.Close()
		case <-copyDone:
		}
	}()
	buf := make([]byte, 32*1024)
	flusher, _ := w.(http.Flusher)
	var copyErr error
	for {
		n, er := att.pr.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				copyErr = werr
				break
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if er != nil {
			if er != io.EOF && er != io.ErrClosedPipe {
				copyErr = er
			}
			break
		}
	}
	close(copyDone)
	_ = att.pr.Close()
	if r.Context().Err() != nil || copyErr != nil {
		s.cancelMobileStream(streamID, asset.SourceID)
	}
}

func (s *Server) handleMobileStreamPush(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("source_id")
	streamID := r.PathValue("stream_id")
	src, err := s.Store.GetSource(r.Context(), sourceID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if src.Kind != protocol.SourceKindMobile {
		writeError(w, http.StatusBadRequest, "source is not a mobile source", "invalid_argument")
		return
	}
	ps := s.takeStream(streamID)
	if ps == nil {
		writeError(w, http.StatusGone, "stream request not found or already closed", "stream_gone")
		return
	}
	if ps.sourceID != sourceID {
		writeError(w, http.StatusBadRequest, "stream source mismatch", "invalid_argument")
		return
	}
	status := http.StatusOK
	if raw := strings.TrimSpace(r.Header.Get("X-Stream-Status")); raw != "" {
		if v, e := strconv.Atoi(raw); e == nil && v >= 100 && v <= 599 {
			status = v
		}
	}
	contentLength := int64(-1)
	if raw := strings.TrimSpace(r.Header.Get("X-Stream-Content-Length")); raw != "" {
		if v, e := strconv.ParseInt(raw, 10, 64); e == nil {
			contentLength = v
		}
	}
	hdrs := streamHeaders{
		Status:        status,
		ContentType:   r.Header.Get("X-Stream-Content-Type"),
		ContentLength: contentLength,
		ContentRange:  r.Header.Get("X-Stream-Content-Range"),
		AcceptRanges:  r.Header.Get("X-Stream-Accept-Ranges"),
		ErrMsg:        r.Header.Get("X-Stream-Error"),
	}
	noBody := r.Header.Get("X-Stream-No-Body") == "1" || status >= 400 || hdrs.ErrMsg != ""
	if noBody {
		ps.readyCh <- &streamAttachment{headers: hdrs}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	pr, pw := io.Pipe()
	ps.readyCh <- &streamAttachment{headers: hdrs, pr: pr}
	copyDone := make(chan struct{})
	go func() {
		select {
		case <-ps.doneCh:
			_ = pr.Close()
		case <-copyDone:
		}
	}()
	_, copyErr := io.Copy(pw, r.Body)
	close(copyDone)
	if copyErr != nil {
		_ = pw.CloseWithError(copyErr)
	} else {
		_ = pw.Close()
	}
	if copyErr != nil {
		w.Header().Set("Connection", "close")
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
