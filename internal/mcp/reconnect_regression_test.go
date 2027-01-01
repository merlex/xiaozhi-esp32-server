package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

// reconnectLogGate pauses the first recovery after its client is published,
// while the retry worker still owns ms.reconnecting.
type reconnectLogGate struct {
	connections atomic.Int32
	entered     chan struct{}
	release     chan struct{}
	once        sync.Once
}

func (h *reconnectLogGate) Enabled(context.Context, slog.Level) bool { return true }
func (h *reconnectLogGate) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *reconnectLogGate) WithGroup(string) slog.Handler            { return h }
func (h *reconnectLogGate) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "mcp server connected" && h.connections.Add(1) == 2 {
		close(h.entered)
		<-h.release
	}
	return nil
}
func (h *reconnectLogGate) unblock() { h.once.Do(func() { close(h.release) }) }

func TestManagerRepeatedDisconnectDuringReconnect(t *testing.T) {
	for _, transport := range []string{"http", "stdio"} {
		t.Run(transport, func(t *testing.T) {
			ignore := goleak.IgnoreCurrent()
			t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

			var failNext atomic.Bool
			var callCount atomic.Int32
			sc := config.MCPServerConfig{Name: "test", Transport: transport, Enabled: true}
			if transport == "http" {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req RPCRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					if req.Method == "notifications/initialized" {
						w.WriteHeader(http.StatusAccepted)
						return
					}
					if req.Method == "tools/call" {
						callCount.Add(1)
						if failNext.Swap(false) {
							http.Error(w, "temporary outage", http.StatusServiceUnavailable)
							return
						}
					}
					var result any
					switch req.Method {
					case "initialize":
						result = map[string]any{"protocolVersion": ProtocolVersion}
					case "tools/list":
						result = map[string]any{"tools": []any{map[string]any{"name": "echo"}}}
					default:
						result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}}
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0", "id": req.ID, "result": result,
					})
				}))
				defer srv.Close()
				sc.URL = srv.URL
			} else {
				sc.Command = os.Args[0]
				sc.Args = []string{"-test.run=^TestHelperStdioMCPProcess$"}
				sc.Env = map[string]string{"GO_WANT_HELPER_PROCESS": "1"}
			}

			gate := &reconnectLogGate{entered: make(chan struct{}), release: make(chan struct{})}
			cfg := config.Default().MCP
			cfg.AllowPrivateEndpoints = true
			cfg.ToolTimeout = config.Duration(2 * time.Second)
			cfg.Servers = []config.MCPServerConfig{sc}
			mgr := NewManager(cfg, slog.New(gate))
			mgr.SetReconnectBackoff(5*time.Millisecond, 10*time.Millisecond)
			defer func() {
				gate.unblock()
				mgr.Close()
			}()
			mgr.Start(context.Background())
			prov := mgr.Providers()[0]
			if st := mgr.Statuses()[0]; st.Status != "connected" || st.ToolCount == 0 {
				t.Fatalf("initial connection failed: %+v", st)
			}

			disconnect := func() {
				t.Helper()
				if transport == "http" {
					failNext.Store(true)
					if _, err := prov.Call(context.Background(), tools.CallContext{}, "echo", json.RawMessage(`{}`)); err == nil {
						t.Fatal("expected transport failure")
					}
					return
				}
				ms := mgr.servers[0]
				ms.mu.RLock()
				cli := ms.client
				ms.mu.RUnlock()
				if cli == nil {
					t.Fatal("no active stdio client")
				}
				// Use the watcher's failure path synchronously so its retry request
				// finishes before the recovery gate is released. Close also reaps
				// the real helper process, while its watcher ignores the old client.
				mgr.markBroken(ms, cli, errors.New("test stdio disconnect"))
			}

			disconnect()
			select {
			case <-gate.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("recovery did not reach client publication")
			}
			disconnect()
			if st := mgr.Statuses()[0]; st.Status != "reconnecting" || st.ToolCount != 0 {
				t.Fatalf("second disconnect must clear tools: %+v", st)
			}
			gate.unblock()

			deadline := time.Now().Add(2 * time.Second)
			for {
				st := mgr.Statuses()[0]
				if gate.connections.Load() >= 3 && st.Status == "connected" && st.ToolCount > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("retry lost after second disconnect: connections=%d status=%+v", gate.connections.Load(), st)
				}
				time.Sleep(5 * time.Millisecond)
			}
			if transport == "http" && callCount.Load() != 2 {
				t.Fatalf("failed tools/call must not be replayed: calls=%d", callCount.Load())
			}
			if res, err := prov.Call(context.Background(), tools.CallContext{}, "echo", json.RawMessage(`{}`)); err != nil || res.IsError {
				t.Fatalf("tool unavailable after recovery: result=%+v err=%v", res, err)
			}
		})
	}
}
