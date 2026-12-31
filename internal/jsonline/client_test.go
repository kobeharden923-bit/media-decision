package jsonline

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestHelperProcess is not a real test; it is invoked as a subprocess by the
// unit tests in this package to simulate JSON-lines worker behaviors.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	mode := os.Getenv("JSONLINE_HELPER_MODE")
	stateFile := os.Getenv("JSONLINE_HELPER_STATE")
	pid := os.Getpid()

	reader := bufio.NewReader(os.Stdin)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			os.Exit(0)
		}
		var req map[string]any
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			os.Exit(1)
		}
		reqID, _ := req["id"].(string)
		op, _ := req["op"].(string)
		if op == "" {
			op = mode
		}

		switch op {
		case "echo":
			resp := map[string]any{
				"id":    reqID,
				"ok":    true,
				"pid":   pid,
				"value": req["value"],
			}
			b, _ := json.Marshal(resp)
			_, _ = os.Stdout.Write(append(b, '\n'))

		case "logical_error":
			if stateFile != "" {
				f, err := os.OpenFile(stateFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
				if err == nil {
					_, _ = fmt.Fprintf(f, "%s\n", reqID)
					_ = f.Close()
				}
			}
			msg, _ := req["msg"].(string)
			resp := map[string]any{
				"id":    reqID,
				"ok":    false,
				"error": msg,
				"pid":   pid,
			}
			b, _ := json.Marshal(resp)
			_, _ = os.Stdout.Write(append(b, '\n'))

		case "crash_once":
			// Use O_CREATE|O_EXCL so the first attempt crashes and the second succeeds.
			if stateFile != "" {
				f, err := os.OpenFile(stateFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
				if err == nil {
					_ = f.Close()
					os.Exit(2)
				}
			}
			resp := map[string]any{
				"id":  reqID,
				"ok":  true,
				"pid": pid,
			}
			b, _ := json.Marshal(resp)
			_, _ = os.Stdout.Write(append(b, '\n'))

		case "crash_always":
			os.Exit(2)

		case "id_mismatch":
			resp := map[string]any{
				"id":  "wrong-id",
				"ok":  true,
				"pid": pid,
			}
			b, _ := json.Marshal(resp)
			_, _ = os.Stdout.Write(append(b, '\n'))

		case "hang":
			// Signal that we received the request if stateFile is set, then block.
			if stateFile != "" {
				_ = os.WriteFile(stateFile, []byte(fmt.Sprintf("%d", pid)), 0o600)
			}
			select {}

		case "slow":
			time.Sleep(100 * time.Millisecond)
			resp := map[string]any{
				"id":    reqID,
				"ok":    true,
				"pid":   pid,
				"value": req["value"],
			}
			b, _ := json.Marshal(resp)
			_, _ = os.Stdout.Write(append(b, '\n'))

		default:
			os.Exit(3)
		}
	}
}

func helperCmd(mode, stateFile string) func() (*exec.Cmd, error) {
	return func() (*exec.Cmd, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
		env := append(os.Environ(), "GO_WANT_HELPER_PROCESS=1")
		if mode != "" {
			env = append(env, "JSONLINE_HELPER_MODE="+mode)
		}
		if stateFile != "" {
			env = append(env, "JSONLINE_HELPER_STATE="+stateFile)
		}
		cmd.Env = env
		return cmd, nil
	}
}

func TestIsExecutableFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX execute permission bits test")
	}
	dir := t.TempDir()
	if IsExecutableFile("") {
		t.Fatal("empty path must not be executable")
	}
	if IsExecutableFile(filepath.Join(dir, "missing")) {
		t.Fatal("missing file must not be executable")
	}
	if IsExecutableFile(dir) {
		t.Fatal("directory must not be executable")
	}
	nonExec := filepath.Join(dir, "plain.txt")
	if err := os.WriteFile(nonExec, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if IsExecutableFile(nonExec) {
		t.Fatal("non-executable file must return false")
	}
	execFile := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(execFile, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !IsExecutableFile(execFile) {
		t.Fatal("executable file must return true")
	}
}

func TestClientLazyStartFramingAndReuse(t *testing.T) {
	var builds atomic.Int32
	c := NewClient(Config{
		BuildCmd: func() (*exec.Cmd, error) {
			builds.Add(1)
			return helperCmd("echo", "")()
		},
		PoolSize:   1,
		BufferSize: 64 * 1024,
		Label:      "test worker",
	})
	defer c.Close()

	if builds.Load() != 0 {
		t.Fatalf("NewClient must be lazy; builds=%d", builds.Load())
	}

	var resp1 struct {
		ID    string `json:"id"`
		PID   int    `json:"pid"`
		Value string `json:"value"`
	}
	if err := c.Do(context.Background(), map[string]any{"op": "echo", "value": "first"}, &resp1); err != nil {
		t.Fatalf("first Do failed: %v", err)
	}
	if resp1.ID != "1" || resp1.Value != "first" || resp1.PID == 0 {
		t.Fatalf("unexpected first response: %+v", resp1)
	}

	var resp2 struct {
		ID    string `json:"id"`
		PID   int    `json:"pid"`
		Value string `json:"value"`
	}
	if err := c.Do(context.Background(), map[string]any{"op": "echo", "value": "second"}, &resp2); err != nil {
		t.Fatalf("second Do failed: %v", err)
	}
	if resp2.ID != "2" || resp2.Value != "second" {
		t.Fatalf("unexpected second response: %+v", resp2)
	}
	if resp2.PID != resp1.PID {
		t.Fatalf("expected persistent worker reuse: pid1=%d pid2=%d", resp1.PID, resp2.PID)
	}
	if builds.Load() != 1 {
		t.Fatalf("expected 1 worker launch, got %d", builds.Load())
	}
}

func TestClientRetriesTransportErrorOnce(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "crashed")
	var builds atomic.Int32
	c := NewClient(Config{
		BuildCmd: func() (*exec.Cmd, error) {
			builds.Add(1)
			return helperCmd("crash_once", stateFile)()
		},
		PoolSize: 1,
		Label:    "retry worker",
	})
	defer c.Close()

	var resp struct {
		ID  string `json:"id"`
		PID int    `json:"pid"`
	}
	if err := c.Do(context.Background(), map[string]any{"op": "crash_once"}, &resp); err != nil {
		t.Fatalf("expected retry to recover from single crash, got: %v", err)
	}
	if resp.ID != "1" || resp.PID == 0 {
		t.Fatalf("unexpected response after retry: %+v", resp)
	}
	if builds.Load() != 2 {
		t.Fatalf("expected 2 worker launches (initial + retry), got %d", builds.Load())
	}

	// Verify it stops after 2 attempts when the worker always crashes.
	var alwaysBuilds atomic.Int32
	c2 := NewClient(Config{
		BuildCmd: func() (*exec.Cmd, error) {
			alwaysBuilds.Add(1)
			return helperCmd("crash_always", "")()
		},
		PoolSize: 1,
		Label:    "crash worker",
	})
	defer c2.Close()

	if err := c2.Do(context.Background(), map[string]any{"op": "crash_always"}, nil); err == nil {
		t.Fatal("expected error when worker crashes on both attempts")
	}
	if alwaysBuilds.Load() != 2 {
		t.Fatalf("expected exactly 2 attempts, got %d builds", alwaysBuilds.Load())
	}
}

func TestClientDoesNotRetryLogicalError(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "attempts")
	var builds atomic.Int32
	c := NewClient(Config{
		BuildCmd: func() (*exec.Cmd, error) {
			builds.Add(1)
			return helperCmd("echo", stateFile)()
		},
		PoolSize: 1,
		Label:    "logical worker",
	})
	defer c.Close()

	err := c.Do(context.Background(), map[string]any{"op": "logical_error", "msg": "bad input"}, nil)
	if err == nil {
		t.Fatal("expected LogicalError")
	}
	var logical *LogicalError
	if !errors.As(err, &logical) {
		t.Fatalf("expected *LogicalError, got %T: %v", err, err)
	}
	if logical.Error() != "bad input" {
		t.Fatalf("unexpected logical error message: %q", logical.Error())
	}
	if builds.Load() != 1 {
		t.Fatalf("LogicalError must not restart worker; builds=%d", builds.Load())
	}
	raw, readErr := os.ReadFile(stateFile)
	if readErr != nil {
		t.Fatalf("read state file: %v", readErr)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected exactly 1 attempt on LogicalError, got %d (%q)", len(lines), string(raw))
	}

	// Default message when worker omits error text.
	err = c.Do(context.Background(), map[string]any{"op": "logical_error", "msg": ""}, nil)
	if !errors.As(err, &logical) || !strings.Contains(err.Error(), "logical worker") {
		t.Fatalf("expected default LogicalError with label, got %v", err)
	}
}

func TestClientResponseIDMismatch(t *testing.T) {
	var builds atomic.Int32
	c := NewClient(Config{
		BuildCmd: func() (*exec.Cmd, error) {
			builds.Add(1)
			return helperCmd("id_mismatch", "")()
		},
		PoolSize: 1,
		Label:    "id worker",
	})
	defer c.Close()

	err := c.Do(context.Background(), map[string]any{"op": "id_mismatch"}, nil)
	if err == nil {
		t.Fatal("expected response id mismatch error")
	}
	if !strings.Contains(err.Error(), "response id mismatch") {
		t.Fatalf("unexpected error: %v", err)
	}
	if builds.Load() != 2 {
		t.Fatalf("expected 2 attempts on transport id mismatch, got %d", builds.Load())
	}
}

func TestClientContextCancelKillsWorkerAndDoesNotRetry(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "started")
	var builds atomic.Int32
	c := NewClient(Config{
		BuildCmd: func() (*exec.Cmd, error) {
			builds.Add(1)
			return helperCmd("hang", stateFile)()
		},
		PoolSize: 1,
		Label:    "hang worker",
	})
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := c.Do(ctx, map[string]any{"op": "hang"}, nil)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("cancel took too long: %v", elapsed)
	}
	if builds.Load() != 1 {
		t.Fatalf("canceled context must not retry; builds=%d", builds.Load())
	}
}

func TestClientConcurrentPoolAccess(t *testing.T) {
	c := NewClient(Config{
		BuildCmd: helperCmd("slow", ""),
		PoolSize: 2,
		Label:    "pool worker",
	})
	defer c.Close()

	var wg sync.WaitGroup
	pids := make([]int, 2)
	errs := make([]error, 2)
	start := time.Now()
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var resp struct {
				PID int `json:"pid"`
			}
			errs[idx] = c.Do(context.Background(), map[string]any{"op": "slow", "value": idx}, &resp)
			pids[idx] = resp.PID
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)

	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent request %d failed: %v", i, err)
		}
	}
	if pids[0] == 0 || pids[1] == 0 || pids[0] == pids[1] {
		t.Fatalf("expected 2 distinct worker PIDs for pool size 2, got %v", pids)
	}
	// Each slow request sleeps 100ms; running concurrently should stay well under sequential + overhead.
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("concurrent pool requests took unexpectedly long: %v", elapsed)
	}
}

func TestClientCloseIdempotentAndInterruptsInFlight(t *testing.T) {
	startedFile := filepath.Join(t.TempDir(), "started")
	c := NewClient(Config{
		BuildCmd: helperCmd("hang", startedFile),
		PoolSize: 1,
		Label:    "close worker",
	})

	doErr := make(chan error, 1)
	go func() {
		doErr <- c.Do(context.Background(), map[string]any{"op": "hang"}, nil)
	}()

	// Wait until the subprocess has actually received the request.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(startedFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not start in time")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Call Close concurrently to verify idempotency and wg synchronization.
	var closeWG sync.WaitGroup
	for i := 0; i < 3; i++ {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			if err := c.Close(); err != nil {
				t.Errorf("Close returned error: %v", err)
			}
		}()
	}
	closeWG.Wait()

	if !c.IsClosed() {
		t.Fatal("client should report closed")
	}
	select {
	case err := <-doErr:
		if err == nil {
			t.Fatal("in-flight Do should fail when closed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight Do did not unblock after Close")
	}

	// Subsequent Do must fail immediately with closed error.
	if err := c.Do(context.Background(), map[string]any{"op": "echo"}, nil); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected closed error on Do after Close, got %v", err)
	}
	// Extra sequential Close must remain a no-op.
	if err := c.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
}
