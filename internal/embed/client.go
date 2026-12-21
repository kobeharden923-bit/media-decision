package embed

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
	"strings"
	"sync"
	"sync/atomic"

	"media-decision/internal/vision"
)

const DefaultModelID = "siglip2-base-patch16-256"

// ModelInfo describes the loaded SigLIP 2 model runtime.
type ModelInfo struct {
	ModelID    string
	Device     string
	Dim        int
	LogitScale float64
	LogitBias  float64
}

// ImageItem is one asset's preview frames to embed.
type ImageItem struct {
	Key   string
	Paths []string
}

// ImageResult is the embedding result for one ImageItem. Per-item failures are
// reported with OK=false and Error set without failing the whole batch.
type ImageResult struct {
	Key   string
	OK    bool
	Error string
	Dim   int
	Vec   []float32
}

// Embedder abstracts the local SigLIP 2 worker for tests and graceful fallback.
type Embedder interface {
	Available() bool
	ModelID() string
	ModelInfo(ctx context.Context) (ModelInfo, error)
	EmbedImages(ctx context.Context, items []ImageItem) ([]ImageResult, error)
	EmbedTexts(ctx context.Context, texts []string) ([][]float32, ModelInfo, error)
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

func isRegularFile(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func existsDir(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func homePath(parts ...string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(append([]string{home}, parts...)...)
}

// ResolvePythonPath resolves the local SigLIP 2 Python interpreter.
func ResolvePythonPath() string {
	if v := strings.TrimSpace(os.Getenv("DECISION_SIGLIP2_PYTHON")); v != "" {
		if isExecutableFile(v) {
			return v
		}
		return ""
	}
	cand := homePath("CindyProjects", "siglip2-embed", ".venv", "bin", "python")
	if isExecutableFile(cand) {
		return cand
	}
	return ""
}

// ResolveModelDir resolves the local SigLIP 2 model directory.
func ResolveModelDir() string {
	candidates := []string{}
	if v := strings.TrimSpace(os.Getenv("DECISION_SIGLIP2_MODEL")); v != "" {
		candidates = append(candidates, v)
	}
	candidates = append(candidates, homePath("CindyProjects", "siglip2-embed", "model"))
	for _, c := range candidates {
		if existsDir(c) && isRegularFile(filepath.Join(c, "config.json")) {
			return c
		}
	}
	return ""
}

// ResolveWorkerScript resolves tools/siglip2-worker/worker.py.
func ResolveWorkerScript() string {
	candidates := []string{}
	if v := strings.TrimSpace(os.Getenv("DECISION_SIGLIP2_WORKER")); v != "" {
		candidates = append(candidates, v)
	}
	candidates = append(candidates,
		filepath.Join(".", "tools", "siglip2-worker", "worker.py"),
		filepath.Join("..", "..", "tools", "siglip2-worker", "worker.py"),
	)
	if exe, err := os.Executable(); err == nil && exe != "" {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "tools", "siglip2-worker", "worker.py"),
			filepath.Join(dir, "siglip2-worker", "worker.py"),
		)
	}
	for _, c := range candidates {
		if isRegularFile(c) {
			if abs, err := filepath.Abs(c); err == nil {
				return abs
			}
			return c
		}
	}
	return ""
}

type logicalEmbedError struct{ msg string }

func (e *logicalEmbedError) Error() string { return e.msg }

type workerResponse struct {
	ID         string  `json:"id"`
	OK         bool    `json:"ok"`
	Error      string  `json:"error"`
	ModelID    string  `json:"model_id"`
	Device     string  `json:"device"`
	Dim        int     `json:"dim"`
	LogitScale float64 `json:"logit_scale"`
	LogitBias  float64 `json:"logit_bias"`
	Results    []struct {
		Key    string `json:"key"`
		OK     bool   `json:"ok"`
		Error  string `json:"error"`
		Dim    int    `json:"dim"`
		VecB64 string `json:"vec_b64"`
	} `json:"results"`
	VecsB64   []string `json:"vecs_b64"`
	LatencyMs int      `json:"latency_ms"`
}

type embedProc struct {
	python   string
	worker   string
	modelDir string
	modelID  string
	mu       sync.Mutex // serializes requests per process
	stateMu  sync.Mutex
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   *bufio.Reader
}

func envWithOverrides(extra map[string]string) []string {
	out := make([]string, 0, len(os.Environ())+len(extra))
	for _, kv := range os.Environ() {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		if _, replace := extra[key]; replace {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

func (p *embedProc) ensure() error {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if p.cmd != nil && p.stdin != nil && p.stdout != nil {
		return nil
	}
	if p.python == "" || p.worker == "" {
		return errors.New("siglip2 worker unavailable")
	}
	args := []string{p.worker, "--model-dir", p.modelDir}
	if p.modelID != "" {
		args = append(args, "--model-id", p.modelID)
	}
	cmd := exec.Command(p.python, args...)
	cmd.Env = envWithOverrides(map[string]string{
		"HF_HUB_OFFLINE":         "1",
		"TRANSFORMERS_OFFLINE":   "1",
		"TOKENIZERS_PARALLELISM": "false",
	})
	cmd.Stderr = io.Discard
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		return err
	}
	p.cmd = cmd
	p.stdin = stdin
	p.stdout = bufio.NewReaderSize(stdoutPipe, 256*1024)
	return nil
}

func (p *embedProc) kill() {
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

func (p *embedProc) doOnce(ctx context.Context, rawReq []byte, reqID string) (workerResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ensure(); err != nil {
		return workerResponse{}, err
	}
	p.stateMu.Lock()
	stdin := p.stdin
	stdout := p.stdout
	p.stateMu.Unlock()
	if stdin == nil || stdout == nil {
		return workerResponse{}, errors.New("siglip2 worker stream unavailable")
	}
	if _, err := stdin.Write(append(rawReq, '\n')); err != nil {
		return workerResponse{}, err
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
		return workerResponse{}, ctx.Err()
	case lr := <-ch:
		if lr.err != nil {
			return workerResponse{}, lr.err
		}
		var resp workerResponse
		if err := json.Unmarshal([]byte(lr.line), &resp); err != nil {
			return workerResponse{}, err
		}
		if resp.ID != "" && resp.ID != reqID {
			return workerResponse{}, fmt.Errorf("siglip2 worker response id mismatch: %q != %q", resp.ID, reqID)
		}
		if !resp.OK {
			msg := resp.Error
			if msg == "" {
				msg = "siglip2 worker request failed"
			}
			return workerResponse{}, &logicalEmbedError{msg: msg}
		}
		return resp, nil
	}
}

// SubprocessEmbedder manages one persistent local SigLIP 2 Python worker.
type SubprocessEmbedder struct {
	python   string
	modelDir string
	worker   string
	modelID  string

	stateMu  sync.Mutex
	proc     *embedProc
	closed   bool
	closedCh chan struct{}
	info     ModelInfo
	hasInfo  bool

	reqMu sync.Mutex
	wg    sync.WaitGroup
	seq   uint64
}

// NewSubprocessEmbedder creates an embedder. Any empty path is auto-resolved
// from environment/home/working-directory defaults.
func NewSubprocessEmbedder(pythonPath, modelDir, workerPath string) *SubprocessEmbedder {
	if strings.TrimSpace(pythonPath) == "" {
		pythonPath = ResolvePythonPath()
	} else if isExecutableFile(pythonPath) {
		if abs, err := filepath.Abs(pythonPath); err == nil {
			pythonPath = abs
		}
	}
	if strings.TrimSpace(modelDir) == "" {
		modelDir = ResolveModelDir()
	} else if existsDir(modelDir) {
		if abs, err := filepath.Abs(modelDir); err == nil {
			modelDir = abs
		}
	}
	if strings.TrimSpace(workerPath) == "" {
		workerPath = ResolveWorkerScript()
	} else if isRegularFile(workerPath) {
		if abs, err := filepath.Abs(workerPath); err == nil {
			workerPath = abs
		}
	}
	modelID := strings.TrimSpace(os.Getenv("DECISION_SIGLIP2_MODEL_ID"))
	if modelID == "" {
		modelID = DefaultModelID
	}
	return &SubprocessEmbedder{
		python: pythonPath, modelDir: modelDir, worker: workerPath, modelID: modelID,
		closedCh: make(chan struct{}),
	}
}

// NewDefaultSubprocessEmbedder resolves all local paths automatically.
func NewDefaultSubprocessEmbedder() *SubprocessEmbedder {
	return NewSubprocessEmbedder("", "", "")
}

// NewDisabledEmbedder returns an always-unavailable embedder.
func NewDisabledEmbedder() Embedder {
	return &SubprocessEmbedder{modelID: DefaultModelID, closed: true, closedCh: make(chan struct{})}
}

func (a *SubprocessEmbedder) Available() bool {
	if a == nil || a.python == "" || a.worker == "" || a.modelDir == "" {
		return false
	}
	a.stateMu.Lock()
	closed := a.closed
	a.stateMu.Unlock()
	if closed {
		return false
	}
	return isExecutableFile(a.python) && isRegularFile(a.worker) && existsDir(a.modelDir)
}

func (a *SubprocessEmbedder) ModelID() string {
	if a == nil {
		return DefaultModelID
	}
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if a.modelID != "" {
		return a.modelID
	}
	return DefaultModelID
}

func (a *SubprocessEmbedder) isClosed() bool {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.closed
}

func (a *SubprocessEmbedder) ensureProc() (*embedProc, error) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if a.closed {
		return nil, errors.New("siglip2 embedder closed")
	}
	if a.proc == nil {
		a.proc = &embedProc{python: a.python, worker: a.worker, modelDir: a.modelDir, modelID: a.modelID}
	}
	return a.proc, nil
}

func (a *SubprocessEmbedder) killProc() {
	a.stateMu.Lock()
	proc := a.proc
	a.proc = nil
	a.stateMu.Unlock()
	if proc != nil {
		proc.kill()
	}
}

func (a *SubprocessEmbedder) request(ctx context.Context, payload map[string]any, out any) error {
	if !a.Available() {
		return errors.New("siglip2 embedder unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.reqMu.Lock()
	defer a.reqMu.Unlock()
	a.wg.Add(1)
	defer a.wg.Done()
	reqID := fmt.Sprintf("%d", atomic.AddUint64(&a.seq, 1))
	payload["id"] = reqID
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		proc, err := a.ensureProc()
		if err != nil {
			return err
		}
		resp, err := proc.doOnce(ctx, raw, reqID)
		if err == nil {
			if out != nil {
				rawResp, mErr := json.Marshal(resp)
				if mErr != nil {
					return mErr
				}
				if uErr := json.Unmarshal(rawResp, out); uErr != nil {
					return uErr
				}
			}
			return nil
		}
		lastErr = err
		var logical *logicalEmbedError
		if errors.As(err, &logical) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if a.isClosed() {
			return errors.New("siglip2 embedder closed")
		}
		a.killProc()
	}
	if lastErr == nil {
		lastErr = errors.New("siglip2 request failed")
	}
	return lastErr
}

func (a *SubprocessEmbedder) ping(ctx context.Context) (ModelInfo, error) {
	var resp workerResponse
	if err := a.request(ctx, map[string]any{"op": "ping"}, &resp); err != nil {
		return ModelInfo{}, err
	}
	info := ModelInfo{
		ModelID: resp.ModelID, Device: resp.Device, Dim: resp.Dim,
		LogitScale: resp.LogitScale, LogitBias: resp.LogitBias,
	}
	if info.ModelID == "" {
		info.ModelID = a.ModelID()
	}
	if info.Dim <= 0 {
		info.Dim = 768
	}
	a.stateMu.Lock()
	a.info = info
	a.hasInfo = true
	if info.ModelID != "" {
		a.modelID = info.ModelID
	}
	a.stateMu.Unlock()
	return info, nil
}

func (a *SubprocessEmbedder) ModelInfo(ctx context.Context) (ModelInfo, error) {
	return a.ping(ctx)
}

func (a *SubprocessEmbedder) EmbedImages(ctx context.Context, items []ImageItem) ([]ImageResult, error) {
	if len(items) == 0 {
		return []ImageResult{}, nil
	}
	type reqItem struct {
		Key   string   `json:"key"`
		Paths []string `json:"paths"`
	}
	wire := make([]reqItem, 0, len(items))
	for _, it := range items {
		wire = append(wire, reqItem{Key: it.Key, Paths: it.Paths})
	}
	var resp struct {
		ModelID string `json:"model_id"`
		Dim     int    `json:"dim"`
		Results []struct {
			Key    string `json:"key"`
			OK     bool   `json:"ok"`
			Error  string `json:"error"`
			Dim    int    `json:"dim"`
			VecB64 string `json:"vec_b64"`
		} `json:"results"`
	}
	if err := a.request(ctx, map[string]any{
		"op": "embed_images", "items": wire, "batch_size": 16,
	}, &resp); err != nil {
		return nil, err
	}
	if len(resp.Results) != len(items) {
		return nil, fmt.Errorf("siglip2 embed_images result count %d != item count %d", len(resp.Results), len(items))
	}
	out := make([]ImageResult, 0, len(items))
	for i, r := range resp.Results {
		key := r.Key
		if key == "" {
			key = items[i].Key
		}
		ir := ImageResult{Key: key, OK: r.OK, Error: r.Error, Dim: r.Dim}
		if r.OK {
			if r.VecB64 == "" {
				ir.OK = false
				ir.Error = "empty feature vector"
			} else {
				raw, err := base64.StdEncoding.DecodeString(r.VecB64)
				if err != nil {
					ir.OK = false
					ir.Error = err.Error()
				} else {
					ir.Vec = vision.DecodeFloat32s(raw)
					if len(ir.Vec) == 0 {
						ir.OK = false
						ir.Error = "invalid feature vector"
					} else if ir.Dim <= 0 {
						ir.Dim = len(ir.Vec)
					}
				}
			}
		}
		out = append(out, ir)
	}
	return out, nil
}

func (a *SubprocessEmbedder) EmbedTexts(ctx context.Context, texts []string) ([][]float32, ModelInfo, error) {
	if len(texts) == 0 {
		info, err := a.ModelInfo(ctx)
		return [][]float32{}, info, err
	}
	var resp struct {
		ModelID    string   `json:"model_id"`
		Dim        int      `json:"dim"`
		VecsB64    []string `json:"vecs_b64"`
		LogitScale float64  `json:"logit_scale"`
		LogitBias  float64  `json:"logit_bias"`
	}
	if err := a.request(ctx, map[string]any{"op": "embed_texts", "texts": texts}, &resp); err != nil {
		return nil, ModelInfo{}, err
	}
	if len(resp.VecsB64) != len(texts) {
		return nil, ModelInfo{}, fmt.Errorf("siglip2 embed_texts vector count %d != text count %d", len(resp.VecsB64), len(texts))
	}
	vecs := make([][]float32, 0, len(texts))
	for _, b64 := range resp.VecsB64 {
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, ModelInfo{}, err
		}
		vec := vision.DecodeFloat32s(raw)
		if len(vec) == 0 {
			return nil, ModelInfo{}, errors.New("siglip2 returned empty text vector")
		}
		vecs = append(vecs, vec)
	}
	a.stateMu.Lock()
	info := a.info
	if resp.ModelID != "" {
		a.modelID = resp.ModelID
		info.ModelID = resp.ModelID
	} else if info.ModelID == "" {
		info.ModelID = a.modelID
	}
	if resp.Dim > 0 {
		info.Dim = resp.Dim
	}
	info.LogitScale = resp.LogitScale
	info.LogitBias = resp.LogitBias
	if info.Device == "" {
		// embed_texts does not carry device; retain cached value if any.
		info.Device = a.info.Device
	}
	a.info = info
	a.hasInfo = true
	a.stateMu.Unlock()
	return vecs, info, nil
}

func (a *SubprocessEmbedder) Close() error {
	if a == nil {
		return nil
	}
	a.stateMu.Lock()
	if a.closed {
		ch := a.closedCh
		a.stateMu.Unlock()
		if ch != nil {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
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
	proc := a.proc
	a.proc = nil
	a.stateMu.Unlock()
	if proc != nil {
		proc.kill()
	}
	a.wg.Wait()
	return nil
}
