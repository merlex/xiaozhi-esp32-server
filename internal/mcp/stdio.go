package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	// maxStdioMessageBytes bounds outgoing and incoming JSON-RPC frames on stdio.
	maxStdioMessageBytes = 4 * 1024 * 1024
	stdioWriteQueueSize  = 16
)

var errStdioClosed = errors.New("mcp stdio connection closed")

type stdioWriteReq struct {
	data  []byte
	errCh chan error
}

// StdioClient communicates with a local MCP server subprocess over line-delimited JSON-RPC 2.0.
// Writes run through a dedicated writer goroutine so context cancellation never hangs on stdin.Write.
type StdioClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser

	writeCh      chan stdioWriteReq
	abortCh      chan struct{}
	writerDone   chan struct{}
	done         chan struct{}
	abortOnce    sync.Once
	teardownOnce sync.Once

	mu          sync.Mutex
	pending     map[int64]chan RPCResponse
	unavailable bool
	nextID      atomic.Int64
}

// NewStdioClient spawns command with args/env/cwd and starts the reader and writer loops.
func NewStdioClient(command string, args []string, env map[string]string, cwd string) (*StdioClient, error) {
	cmd := exec.Command(command, args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	if len(env) > 0 {
		cmd.Env = os.Environ()
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp stdio stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("mcp stdio stdout: %w", err)
	}
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("mcp stdio start: %w", err)
	}
	c := &StdioClient{
		cmd:        cmd,
		stdin:      stdin,
		stdout:     stdout,
		writeCh:    make(chan stdioWriteReq, stdioWriteQueueSize),
		abortCh:    make(chan struct{}),
		writerDone: make(chan struct{}),
		done:       make(chan struct{}),
		pending:    make(map[int64]chan RPCResponse),
	}
	go c.writerLoop()
	go c.readLoop()
	return c, nil
}

// Done is closed when the stdout reader loop exits (EOF or read error).
func (c *StdioClient) Done() <-chan struct{} {
	return c.done
}

func (c *StdioClient) abort() {
	c.abortOnce.Do(func() {
		close(c.abortCh)
		c.failAllPending()
	})
}

func (c *StdioClient) writerLoop() {
	defer close(c.writerDone)
	for {
		select {
		case <-c.abortCh:
			return
		case req := <-c.writeCh:
			_, err := c.stdin.Write(req.data)
			if err != nil {
				req.errCh <- fmt.Errorf("mcp stdio write: %w", err)
				c.abort()
				return
			}
			req.errCh <- nil
		}
	}
}

func (c *StdioClient) readLoop() {
	defer close(c.done)
	sc := bufio.NewScanner(c.stdout)
	sc.Buffer(make([]byte, 64*1024), maxStdioMessageBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var resp RPCResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			continue
		}
		if len(resp.ID) == 0 {
			continue
		}
		id, ok := parseNumericID(resp.ID)
		if !ok {
			continue
		}
		c.mu.Lock()
		ch, exists := c.pending[id]
		if exists {
			delete(c.pending, id)
		}
		c.mu.Unlock()
		if exists {
			ch <- resp
			close(ch)
		}
	}
	// Mark protocol unavailable and wake waiters WITHOUT skipping teardown in Close().
	c.failAllPending()
}

func (c *StdioClient) failAllPending() {
	c.mu.Lock()
	c.unavailable = true
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.mu.Unlock()
}

func parseNumericID(raw json.RawMessage) (int64, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0, false
	}
	s = strings.Trim(s, `"`)
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return id, true
}

func (c *StdioClient) writeMessage(ctx context.Context, msg RPCRequest) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if len(b) > maxStdioMessageBytes {
		return fmt.Errorf("mcp stdio message too large: %d bytes (max %d)", len(b), maxStdioMessageBytes)
	}
	req := stdioWriteReq{
		data:  b,
		errCh: make(chan error, 1),
	}
	select {
	case <-c.abortCh:
		return errStdioClosed
	case <-ctx.Done():
		return ctx.Err()
	case c.writeCh <- req:
	}
	select {
	case err := <-req.errCh:
		return err
	case <-c.abortCh:
		return errStdioClosed
	case <-ctx.Done():
		// A write already picked up by writerLoop may be blocked in stdin.Write.
		// Tear down the transport so stdin.Write unblocks immediately and pending calls wake.
		_ = c.Close()
		return ctx.Err()
	}
}

func (c *StdioClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan RPCResponse, 1)
	c.mu.Lock()
	if c.unavailable {
		c.mu.Unlock()
		return nil, errStdioClosed
	}
	c.pending[id] = ch
	c.mu.Unlock()

	if err := c.writeMessage(ctx, RPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}

	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	case resp, ok := <-ch:
		if !ok {
			return nil, errStdioClosed
		}
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	}
}

func (c *StdioClient) Initialize(ctx context.Context) error {
	if _, err := c.call(ctx, "initialize", initializeParams()); err != nil {
		return err
	}
	_ = c.writeMessage(ctx, RPCRequest{JSONRPC: "2.0", Method: "notifications/initialized"})
	return nil
}

func (c *StdioClient) ListTools(ctx context.Context) ([]ToolInfo, error) {
	var all []ToolInfo
	cursor := ""
	for page := 0; page < 50; page++ {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var res ToolsListResult
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, fmt.Errorf("mcp tools/list decode: %w", err)
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return all, nil
}

func (c *StdioClient) CallTool(ctx context.Context, name string, args json.RawMessage) (CallToolResult, error) {
	var argVal any = map[string]any{}
	if len(args) > 0 && string(args) != "null" {
		if err := json.Unmarshal(args, &argVal); err != nil {
			return CallToolResult{}, fmt.Errorf("invalid tool arguments json: %w", err)
		}
	}
	raw, err := c.call(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": argVal,
	})
	if err != nil {
		return CallToolResult{}, err
	}
	var res CallToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return CallToolResult{}, fmt.Errorf("mcp tools/call decode: %w", err)
	}
	return res, nil
}

// Close always tears down pipes, kills the subprocess if still alive, waits for
// reader/writer loops, and reaps the child via cmd.Wait (even after a prior EOF).
func (c *StdioClient) Close() error {
	c.teardownOnce.Do(func() {
		c.abort()
		_ = c.stdin.Close()
		_ = c.stdout.Close()
		if c.cmd != nil && c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		<-c.writerDone
		<-c.done
		if c.cmd != nil && c.cmd.Process != nil {
			_ = c.cmd.Wait()
		}
	})
	return nil
}
