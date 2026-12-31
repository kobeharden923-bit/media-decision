package jsonline

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
)

const (
	defaultPoolSize   = 1
	defaultBufferSize = 64 * 1024
	defaultLabel      = "jsonline worker"
)

// IsExecutableFile reports whether path exists, is not a directory, and has at
// least one execute permission bit set.
func IsExecutableFile(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return false
	}
	return st.Mode().Perm()&0o111 != 0
}

// LogicalError represents an application-level error returned by a worker with
// ok=false. Transport retries stop immediately on LogicalError.
type LogicalError struct {
	Msg string
}

func (e *LogicalError) Error() string { return e.Msg }

// Config configures a JSON-lines subprocess Client.
type Config struct {
	// BuildCmd constructs a fresh command for each worker process launch.
	BuildCmd func() (*exec.Cmd, error)
	// PoolSize is the number of persistent worker processes (defaults to 1).
	PoolSize int
	// BufferSize is the stdout bufio.Reader size in bytes (defaults to 64 KiB).
	BufferSize int
	// Label is used in error messages (defaults to "jsonline worker").
	Label string
}

type workerProc struct {
	buildCmd   func() (*exec.Cmd, error)
	bufferSize int
	label      string
	closedCh   chan struct{}

	mu sync.Mutex // serializes requests per subprocess

	stateMu sync.Mutex
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  *bufio.Reader
}

func (p *workerProc) isClosed() bool {
	if p.closedCh == nil {
		return false
	}
	select {
	case <-p.closedCh:
		return true
	default:
		return false
	}
}

func (p *workerProc) ensure() error {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if p.isClosed() {
		return fmt.Errorf("%s closed", p.label)
	}
	if p.cmd != nil && p.stdin != nil && p.stdout != nil {
		return nil
	}
	if p.buildCmd == nil {
		return fmt.Errorf("%s unavailable", p.label)
	}
	cmd, err := p.buildCmd()
	if err != nil {
		return err
	}
	if cmd == nil {
		return fmt.Errorf("%s unavailable", p.label)
	}
	if cmd.Stderr == nil {
		cmd.Stderr = io.Discard
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}
	p.cmd = cmd
	p.stdin = stdin
	p.stdout = bufio.NewReaderSize(stdoutPipe, p.bufferSize)
	return nil
}

func (p *workerProc) kill() {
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

func (p *workerProc) doOnce(ctx context.Context, reqLine []byte, reqID string, out any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ensure(); err != nil {
		return err
	}
	p.stateMu.Lock()
	stdin := p.stdin
	stdout := p.stdout
	p.stateMu.Unlock()
	if stdin == nil || stdout == nil {
		return fmt.Errorf("%s stream unavailable", p.label)
	}
	if _, err := stdin.Write(reqLine); err != nil {
		return err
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
		return ctx.Err()
	case <-p.closedCh:
		p.kill()
		return fmt.Errorf("%s closed", p.label)
	case lr := <-ch:
		if lr.err != nil {
			return lr.err
		}
		lineBytes := []byte(lr.line)
		var env struct {
			ID    string `json:"id"`
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(lineBytes, &env); err != nil {
			return err
		}
		if env.ID != "" && env.ID != reqID {
			return fmt.Errorf("%s response id mismatch: %q != %q", p.label, env.ID, reqID)
		}
		if !env.OK {
			msg := env.Error
			if msg == "" {
				msg = fmt.Sprintf("%s request failed", p.label)
			}
			return &LogicalError{Msg: msg}
		}
		if out != nil {
			if err := json.Unmarshal(lineBytes, out); err != nil {
				return err
			}
		}
		return nil
	}
}

// Client manages a lazily-started pool of persistent JSON-lines subprocesses
// with monotonic request IDs, context cancellation, 2-attempt transport retry,
// and coordinated shutdown.
type Client struct {
	buildCmd   func() (*exec.Cmd, error)
	poolSize   int
	bufferSize int
	label      string

	mu       sync.Mutex
	procs    []*workerProc
	pool     chan *workerProc
	closed   bool
	closedCh chan struct{}
	wg       sync.WaitGroup
	seq      uint64
}

// NewClient constructs a Client without spawning any subprocesses. Processes
// are started lazily on the first Do call.
func NewClient(cfg Config) *Client {
	poolSize := cfg.PoolSize
	if poolSize <= 0 {
		poolSize = defaultPoolSize
	}
	bufferSize := cfg.BufferSize
	if bufferSize <= 0 {
		bufferSize = defaultBufferSize
	}
	label := cfg.Label
	if label == "" {
		label = defaultLabel
	}
	return &Client{
		buildCmd:   cfg.BuildCmd,
		poolSize:   poolSize,
		bufferSize: bufferSize,
		label:      label,
		closedCh:   make(chan struct{}),
	}
}

// IsClosed reports whether the client has been closed (or is nil).
func (c *Client) IsClosed() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *Client) ensurePoolLocked() error {
	if c.closed {
		return fmt.Errorf("%s closed", c.label)
	}
	if c.closedCh == nil {
		c.closedCh = make(chan struct{})
	}
	if c.pool == nil {
		c.pool = make(chan *workerProc, c.poolSize)
		for i := 0; i < c.poolSize; i++ {
			p := &workerProc{
				buildCmd:   c.buildCmd,
				bufferSize: c.bufferSize,
				label:      c.label,
				closedCh:   c.closedCh,
			}
			c.procs = append(c.procs, p)
			c.pool <- p
		}
	}
	return nil
}

// Do sends one JSON-line request to an available pooled worker and decodes the
// JSON-line response into out. Transport errors are retried once after killing
// the failed worker process; LogicalError, canceled contexts, and closed
// clients never retry.
func (c *Client) Do(ctx context.Context, payload map[string]any, out any) error {
	if c == nil {
		return errors.New("jsonline client unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if err := c.ensurePoolLocked(); err != nil {
		c.mu.Unlock()
		return err
	}
	pool := c.pool
	closedCh := c.closedCh
	c.wg.Add(1)
	c.mu.Unlock()
	defer c.wg.Done()

	if err := ctx.Err(); err != nil {
		return err
	}

	var proc *workerProc
	select {
	case proc = <-pool:
	case <-closedCh:
		return fmt.Errorf("%s closed", c.label)
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() {
		select {
		case pool <- proc:
		case <-closedCh:
		}
	}()

	reqID := fmt.Sprintf("%d", atomic.AddUint64(&c.seq, 1))
	req := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		req[k] = v
	}
	req["id"] = reqID
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	reqLine := append(raw, '\n')

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		err := proc.doOnce(ctx, reqLine, reqID, out)
		if err == nil {
			return nil
		}
		lastErr = err
		var logical *LogicalError
		if errors.As(err, &logical) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.IsClosed() {
			return fmt.Errorf("%s closed", c.label)
		}
		proc.kill()
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%s request failed", c.label)
	}
	return lastErr
}

// Close marks the client closed, closes closedCh, kills all active worker
// processes, and waits for in-flight requests to finish. Close is idempotent.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		c.wg.Wait()
		return nil
	}
	c.closed = true
	if c.closedCh != nil {
		select {
		case <-c.closedCh:
		default:
			close(c.closedCh)
		}
	}
	procs := append([]*workerProc(nil), c.procs...)
	c.mu.Unlock()
	for _, p := range procs {
		p.kill()
	}
	c.wg.Wait()
	return nil
}
