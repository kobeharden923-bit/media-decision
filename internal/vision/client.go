package vision

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
)

// AnalyzeResult is the per-asset output from the Apple Vision helper.
type AnalyzeResult struct {
	PersonCount   int
	FaceCount     int
	MaxFaceArea   float64
	Sharpness     float64
	Brightness    float64
	OCRText       string
	FeatureDim    int
	FeatureVecB64 string
	LatencyMs     int
}

// Analyzer abstracts the native Vision helper so tests and non-macOS builds can
// inject mocks or disabled implementations.
type Analyzer interface {
	Available() bool
	Analyze(ctx context.Context, framePaths []string) (AnalyzeResult, error)
	Close() error
}

func isExecutableFile(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return false
	}
	return st.Mode().Perm()&0o111 != 0
}

// ResolveHelperBinary searches DECISION_VISION_HELPER, next to the Hub binary,
// and ./bin/vision-helper. It returns "" on non-macOS or when unavailable.
func ResolveHelperBinary() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	candidates := make([]string, 0, 3)
	if v := os.Getenv("DECISION_VISION_HELPER"); v != "" {
		candidates = append(candidates, v)
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "vision-helper"))
	}
	candidates = append(candidates, filepath.Join(".", "bin", "vision-helper"))
	for _, c := range candidates {
		if isExecutableFile(c) {
			return c
		}
	}
	return ""
}

// NewDisabledAnalyzer returns an Analyzer that always reports unavailable.
func NewDisabledAnalyzer() Analyzer {
	return &SubprocessAnalyzer{}
}

type helperResponse struct {
	ID            string  `json:"id"`
	OK            bool    `json:"ok"`
	Version       string  `json:"version"`
	Platform      string  `json:"platform"`
	Error         string  `json:"error"`
	PersonCount   int     `json:"person_count"`
	FaceCount     int     `json:"face_count"`
	MaxFaceArea   float64 `json:"max_face_area"`
	Sharpness     float64 `json:"sharpness"`
	Brightness    float64 `json:"brightness"`
	OCRText       string  `json:"ocr_text"`
	FeatureDim    int     `json:"feature_dim"`
	FeatureVecB64 string  `json:"feature_vec_b64"`
	LatencyMs     int     `json:"latency_ms"`
}

type logicalHelperError struct{ msg string }

func (e *logicalHelperError) Error() string { return e.msg }

type helperProc struct {
	binary string
	mu     sync.Mutex // serializes requests for this subprocess

	stateMu sync.Mutex
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  *bufio.Reader
}

func (p *helperProc) ensure() error {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if p.cmd != nil && p.stdin != nil && p.stdout != nil {
		return nil
	}
	if p.binary == "" {
		return errors.New("vision helper binary unavailable")
	}
	cmd := exec.Command(p.binary)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		stdin.Close()
		return err
	}
	p.cmd = cmd
	p.stdin = stdin
	p.stdout = bufio.NewReaderSize(stdoutPipe, 64*1024)
	return nil
}

func (p *helperProc) kill() {
	p.stateMu.Lock()
	cmd := p.cmd
	stdin := p.stdin
	p.cmd = nil
	p.stdin = nil
	p.stdout = nil
	p.stateMu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}
}

func (p *helperProc) doOnce(ctx context.Context, rawReq []byte, reqID string) (AnalyzeResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ensure(); err != nil {
		return AnalyzeResult{}, err
	}
	p.stateMu.Lock()
	stdin := p.stdin
	stdout := p.stdout
	p.stateMu.Unlock()
	if stdin == nil || stdout == nil {
		return AnalyzeResult{}, errors.New("vision helper stream unavailable")
	}
	if _, err := stdin.Write(append(rawReq, '\n')); err != nil {
		return AnalyzeResult{}, err
	}
	type lineResult struct {
		line string
		err  error
	}
	ch := make(chan lineResult, 1)
	go func() {
		line, err := stdout.ReadString('\n')
		ch <- lineResult{line: line, err: err}
	}()
	select {
	case <-ctx.Done():
		p.kill()
		return AnalyzeResult{}, ctx.Err()
	case lr := <-ch:
		if lr.err != nil {
			return AnalyzeResult{}, lr.err
		}
		var hr helperResponse
		if err := json.Unmarshal([]byte(lr.line), &hr); err != nil {
			return AnalyzeResult{}, err
		}
		if hr.ID != "" && hr.ID != reqID {
			return AnalyzeResult{}, fmt.Errorf("vision helper response id mismatch: %q != %q", hr.ID, reqID)
		}
		if !hr.OK {
			msg := hr.Error
			if msg == "" {
				msg = "vision helper analysis failed"
			}
			return AnalyzeResult{}, &logicalHelperError{msg: msg}
		}
		return AnalyzeResult{
			PersonCount:   hr.PersonCount,
			FaceCount:     hr.FaceCount,
			MaxFaceArea:   hr.MaxFaceArea,
			Sharpness:     hr.Sharpness,
			Brightness:    hr.Brightness,
			OCRText:       hr.OCRText,
			FeatureDim:    hr.FeatureDim,
			FeatureVecB64: hr.FeatureVecB64,
			LatencyMs:     hr.LatencyMs,
		}, nil
	}
}

// SubprocessAnalyzer manages a small pool of persistent vision-helper
// subprocesses. Each process serves one JSON line request at a time and is
// restarted automatically after an unexpected EOF or I/O error.
type SubprocessAnalyzer struct {
	binary   string
	mu       sync.Mutex
	procs    []*helperProc
	pool     chan *helperProc
	closed   bool
	closedCh chan struct{}
	wg       sync.WaitGroup
	seq      uint64
}

// NewSubprocessAnalyzer creates an analyzer for binary. Pass "" to resolve the
// helper automatically via ResolveHelperBinary.
func NewSubprocessAnalyzer(binary string) *SubprocessAnalyzer {
	if binary == "" {
		binary = ResolveHelperBinary()
	}
	return &SubprocessAnalyzer{binary: binary, closedCh: make(chan struct{})}
}

func (a *SubprocessAnalyzer) Available() bool {
	return a != nil && runtime.GOOS == "darwin" && a.binary != "" && isExecutableFile(a.binary)
}

func (a *SubprocessAnalyzer) isClosed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closed
}

func (a *SubprocessAnalyzer) ensurePoolLocked() error {
	if a.closed {
		return errors.New("vision analyzer closed")
	}
	if a.pool == nil {
		a.pool = make(chan *helperProc, 2)
		for i := 0; i < 2; i++ {
			p := &helperProc{binary: a.binary}
			a.procs = append(a.procs, p)
			a.pool <- p
		}
	}
	return nil
}

// Analyze sends one analyze command to an available helper process.
func (a *SubprocessAnalyzer) Analyze(ctx context.Context, framePaths []string) (AnalyzeResult, error) {
	if !a.Available() {
		return AnalyzeResult{}, errors.New("vision helper unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	if err := a.ensurePoolLocked(); err != nil {
		a.mu.Unlock()
		return AnalyzeResult{}, err
	}
	pool := a.pool
	a.wg.Add(1)
	a.mu.Unlock()
	defer a.wg.Done()

	var proc *helperProc
	select {
	case proc = <-pool:
	case <-a.closedCh:
		return AnalyzeResult{}, errors.New("vision analyzer closed")
	case <-ctx.Done():
		return AnalyzeResult{}, ctx.Err()
	}
	defer func() {
		select {
		case pool <- proc:
		case <-a.closedCh:
		}
	}()

	reqID := fmt.Sprintf("%d", atomic.AddUint64(&a.seq, 1))
	payload := map[string]any{"op": "analyze", "id": reqID, "paths": framePaths}
	raw, err := json.Marshal(payload)
	if err != nil {
		return AnalyzeResult{}, err
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		res, err := proc.doOnce(ctx, raw, reqID)
		if err == nil {
			return res, nil
		}
		lastErr = err
		var logical *logicalHelperError
		if errors.As(err, &logical) {
			return AnalyzeResult{}, err
		}
		if ctx.Err() != nil {
			return AnalyzeResult{}, ctx.Err()
		}
		if a.isClosed() {
			return AnalyzeResult{}, errors.New("vision analyzer closed")
		}
		proc.kill()
	}
	if lastErr == nil {
		lastErr = errors.New("vision analyze failed")
	}
	return AnalyzeResult{}, lastErr
}

// Close terminates all helper processes and waits for in-flight calls.
func (a *SubprocessAnalyzer) Close() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		a.wg.Wait()
		return nil
	}
	a.closed = true
	if a.closedCh != nil {
		select {
		case <-a.closedCh:
		default:
			close(a.closedCh)
		}
	}
	procs := append([]*helperProc(nil), a.procs...)
	a.mu.Unlock()
	for _, p := range procs {
		p.kill()
	}
	a.wg.Wait()
	return nil
}

// DecodeFeatureVecBytes decodes the helper's base64 little-endian vector.
func DecodeFeatureVecBytes(featureVecB64 string) []byte {
	if featureVecB64 == "" {
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(featureVecB64)
	if err != nil {
		return nil
	}
	return b
}
