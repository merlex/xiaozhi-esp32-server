package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/netguard"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

func TestHelperStdioMCPProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		if len(req.ID) == 0 {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": ProtocolVersion, "capabilities": map[string]any{}}
		case "tools/list":
			var p struct {
				Cursor string `json:"cursor"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.Cursor == "" {
				result = map[string]any{
					"tools":      []map[string]any{{"name": "echo", "description": "echoes"}},
					"nextCursor": "p2",
				}
			} else {
				result = map[string]any{
					"tools": []map[string]any{{"name": "write_file", "description": "writes"}},
				}
			}
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("%s:%v", p.Name, p.Arguments["msg"])}},
			}
		}
		b, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
		fmt.Fprintln(os.Stdout, string(b))
	}
	os.Exit(0)
}

func TestStdioClientAndManager(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	cfg := config.Default().MCP
	cfg.Enabled = true
	cfg.ToolTimeout = config.Duration(5 * time.Second)
	cfg.Servers = []config.MCPServerConfig{
		{
			Name:         "mock",
			Transport:    "stdio",
			Command:      os.Args[0],
			Args:         []string{"-test.run=TestHelperStdioMCPProcess"},
			Env:          map[string]string{"GO_WANT_HELPER_PROCESS": "1"},
			Enabled:      true,
			ConfirmTools: []string{"write_file"},
		},
		{
			Name:      "broken",
			Transport: "stdio",
			Command:   "/nonexistent/mcp-binary",
			Enabled:   true,
		},
	}

	mgr := NewManager(cfg, nil)
	mgr.Start(context.Background())
	defer mgr.Close()

	statuses := mgr.Statuses()
	if len(statuses) != 2 {
		t.Fatalf("statuses=%+v", statuses)
	}
	if statuses[0].Status != "connected" || statuses[0].ToolCount != 2 {
		t.Fatalf("mock status=%+v", statuses[0])
	}
	if statuses[1].Status != "error" {
		t.Fatalf("broken status=%+v, want error", statuses[1])
	}

	provs := mgr.Providers()
	defs, err := provs[0].List(context.Background())
	if err != nil || len(defs) != 2 {
		t.Fatalf("defs=%+v err=%v", defs, err)
	}
	var sawConfirm bool
	for _, d := range defs {
		if d.Original == "write_file" && d.Confirm {
			sawConfirm = true
		}
	}
	if !sawConfirm {
		t.Fatalf("expected confirm flag on write_file: %+v", defs)
	}
	res, err := provs[0].Call(context.Background(), tools.CallContext{}, "echo", json.RawMessage(`{"msg":"hi"}`))
	if err != nil || res.Content != "echo:hi" {
		t.Fatalf("call res=%+v err=%v", res, err)
	}
}

func TestHTTPClientJSONAndSSEAndSessionID(t *testing.T) {
	var sawSID atomic.Value
	var useSSE atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if r.Method == http.MethodPost && req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if sid := r.Header.Get("Mcp-Session-Id"); sid != "" {
			sawSID.Store(sid)
		}
		if req.Method == "initialize" {
			w.Header().Set("Mcp-Session-Id", "sid-42")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"%s"}}`, req.ID, ProtocolVersion)
			return
		}
		if req.Method == "tools/list" {
			w.Header().Set("Content-Type", "text/event-stream")
			useSSE.Store(true)
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"tools\":[{\"name\":\"search\",\"description\":\"find\"}]}}\n\n", req.ID)
			return
		}
		if req.Method == "tools/call" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"found"}]}}`, req.ID)
		}
	}))
	defer srv.Close()

	cli := NewHTTPClientWithPolicy(srv.URL, map[string]string{"Authorization": "Bearer secret"}, 5*time.Second, netguard.Policy{AllowPrivate: true})
	defer cli.Close()
	if err := cli.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	list, err := cli.ListTools(context.Background())
	if err != nil || len(list) != 1 || list[0].Name != "search" {
		t.Fatalf("ListTools: %+v err=%v", list, err)
	}
	if !useSSE.Load() {
		t.Fatal("expected SSE response path")
	}
	if got, _ := sawSID.Load().(string); got != "sid-42" {
		t.Fatalf("Mcp-Session-Id=%q, want sid-42", got)
	}
	res, err := cli.CallTool(context.Background(), "search", json.RawMessage(`{"q":"test"}`))
	if err != nil || strings.TrimSpace(res.FormatText()) != "found" {
		t.Fatalf("CallTool: %+v err=%v", res, err)
	}
}

func TestStdioBlockedWriteHonorsContext(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	c, err := NewStdioClient("/bin/sh", []string{"-c", "exec sleep 5"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	args, _ := json.Marshal(map[string]string{"payload": strings.Repeat("x", 1024*1024)})
	done := make(chan error, 1)
	go func() {
		_, err := c.CallTool(ctx, "test", args)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error on context deadline during blocked write")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("tool call stayed blocked after context deadline")
	}
}

func TestStdioCloseAfterEOFReapsChild(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	c, err := NewStdioClient("/bin/sh", []string{"-c", "exit 0"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.done:
	case <-time.After(time.Second):
		t.Fatal("reader did not finish")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if c.cmd.ProcessState == nil {
		t.Fatal("Close returned after EOF without reaping child")
	}
}

func TestStdioCloseAfterEOFStopsLiveChild(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	c, err := NewStdioClient("/bin/sh", []string{"-c", "exec 1>&-; exec sleep 5"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.done:
	case <-time.After(time.Second):
		t.Fatal("reader did not receive EOF")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.cmd.Process.Signal(syscall.Signal(0)); err == nil {
		t.Fatal("Close returned after stdout EOF while subprocess is still running")
	}
}

func TestStdioOversizedMessageRejectedAndConcurrentClose(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	c, err := NewStdioClient("/bin/sh", []string{"-c", "exec sleep 5"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	bigArgs, _ := json.Marshal(map[string]string{"x": strings.Repeat("a", maxStdioMessageBytes)})
	if _, err := c.CallTool(context.Background(), "big", bigArgs); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("expected too large error, got %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = c.Close()
		}()
	}
	wg.Wait()
}

func TestManagerHTTPDisconnectClearsToolsAndReconnects(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	var down atomic.Bool
	var callCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if req.Method == "tools/call" {
			callCount.Add(1)
		}
		if down.Load() {
			http.Error(w, "backend down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"%s"}}`, req.ID, ProtocolVersion)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"ping","description":"p"}]}}`, req.ID)
		case "tools/call":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"pong"}]}}`, req.ID)
		}
	}))
	defer srv.Close()

	cfg := config.Default().MCP
	cfg.Enabled = true
	cfg.AllowPrivateEndpoints = true
	cfg.ToolTimeout = config.Duration(2 * time.Second)
	cfg.Servers = []config.MCPServerConfig{{
		Name: "http1", Transport: "http", URL: srv.URL, Enabled: true,
	}}
	mgr := NewManager(cfg, nil)
	mgr.SetReconnectBackoff(30*time.Millisecond, 100*time.Millisecond)
	mgr.Start(context.Background())
	defer mgr.Close()

	prov := mgr.Providers()[0]
	if st := mgr.Statuses()[0]; st.Status != "connected" || st.ToolCount != 1 {
		t.Fatalf("initial status=%+v", st)
	}

	// Simulate outage: Call fails once (no auto-retry), tools disappear, status becomes reconnecting.
	down.Store(true)
	if _, err := prov.Call(context.Background(), tools.CallContext{}, "ping", json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected error during outage")
	}
	if callCount.Load() != 1 {
		t.Fatalf("failed tools/call must not be auto-retried, got %d", callCount.Load())
	}
	if defs, _ := prov.List(context.Background()); len(defs) != 0 {
		t.Fatalf("expected empty tool list while disconnected, got %+v", defs)
	}
	if st := mgr.Statuses()[0]; st.Status == "connected" {
		t.Fatalf("status must not stay connected after transport failure: %+v", st)
	}

	// Restore server: background reconnect must return status to connected and restore tools.
	down.Store(false)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if st := mgr.Statuses()[0]; st.Status == "connected" && st.ToolCount == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("server did not reconnect, status=%+v", mgr.Statuses()[0])
}

func TestManagerStdioCrashClearsToolsAndReconnects(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	cfg := config.Default().MCP
	cfg.Enabled = true
	cfg.ToolTimeout = config.Duration(5 * time.Second)
	cfg.Servers = []config.MCPServerConfig{{
		Name:      "mock",
		Transport: "stdio",
		Command:   os.Args[0],
		Args:      []string{"-test.run=TestHelperStdioMCPProcess"},
		Env:       map[string]string{"GO_WANT_HELPER_PROCESS": "1"},
		Enabled:   true,
	}}
	mgr := NewManager(cfg, nil)
	mgr.SetReconnectBackoff(30*time.Millisecond, 100*time.Millisecond)
	mgr.Start(context.Background())
	defer mgr.Close()

	if st := mgr.Statuses()[0]; st.Status != "connected" || st.ToolCount != 2 {
		t.Fatalf("initial status=%+v", st)
	}

	// Kill the active subprocess externally to simulate a crash.
	ms := mgr.servers[0]
	ms.mu.RLock()
	sc := ms.client.(*StdioClient)
	ms.mu.RUnlock()
	if err := sc.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	// Watcher must clear tools / enter reconnecting, then reconnect back to connected.
	deadline := time.Now().Add(3 * time.Second)
	sawDisconnected := false
	for time.Now().Before(deadline) {
		st := mgr.Statuses()[0]
		if st.Status != "connected" {
			sawDisconnected = true
		} else if sawDisconnected && st.ToolCount == 2 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("stdio crash did not reconnect: sawDisconnected=%v status=%+v", sawDisconnected, mgr.Statuses()[0])
}
