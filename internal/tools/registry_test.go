package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
)

type mockProvider struct {
	defs []ToolDef
	fn   func(ctx context.Context, call CallContext, name string, args json.RawMessage) (Result, error)
}

func (m *mockProvider) List(context.Context) ([]ToolDef, error) { return m.defs, nil }
func (m *mockProvider) Call(ctx context.Context, call CallContext, name string, args json.RawMessage) (Result, error) {
	if m.fn != nil {
		return m.fn(ctx, call, name, args)
	}
	return Result{Content: "ok"}, nil
}

func TestRegistryNamespacingAllowlistAndCollisions(t *testing.T) {
	p1 := &mockProvider{defs: []ToolDef{
		{Name: "weather", Provider: "builtin"},
		{Name: "self.audio.set_volume", Provider: "device"},
		{Name: strings.Repeat("a", 80), Provider: "mcp:srv.one"},
	}}
	p2 := &mockProvider{defs: []ToolDef{
		{Name: "weather", Provider: "builtin"}, // collision
		{Name: "blocked", Provider: "mcp:secret"},
	}}
	cfg := config.Default().MCP
	cfg.AllowedTools = []string{"builtin__weather*", "device__*", "mcp__srv_one__*"}
	reg := NewRegistry(cfg, nil, nil, p1, p2)

	defs := reg.Tools(context.Background())
	if len(defs) != 4 {
		t.Fatalf("got %d tools: %+v", len(defs), defs)
	}
	for _, d := range defs {
		if len(d.Name) > maxToolNameLen || !isValidToolName(d.Name) {
			t.Fatalf("invalid normalized name %q (len=%d)", d.Name, len(d.Name))
		}
		if strings.Contains(d.Name, "blocked") {
			t.Fatalf("disallowed tool leaked: %q", d.Name)
		}
	}
}

func TestRegistryConfirmTimeoutTruncationAndNoArgLogging(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	m := metrics.New()
	cfg := config.Default().MCP
	cfg.ToolTimeout = config.Duration(60 * time.Millisecond)
	cfg.ResultMaxBytes = 40
	cfg.ConfirmTools = []string{"builtin__danger"}

	p := &mockProvider{
		defs: []ToolDef{
			{Name: "danger", Provider: "builtin"},
			{Name: "slow", Provider: "builtin"},
			{Name: "big", Provider: "builtin"},
			{Name: "play_radio", Provider: "builtin", SessionOnly: true},
		},
		fn: func(ctx context.Context, _ CallContext, name string, _ json.RawMessage) (Result, error) {
			switch name {
			case "slow":
				<-ctx.Done()
				return Result{}, ctx.Err()
			case "big":
				return Result{Content: strings.Repeat("Я", 40)}, nil // multibyte UTF-8
			default:
				return Result{Content: "SECRET_RESULT_VALUE"}, nil
			}
		},
	}

	reg := NewRegistry(cfg, logger, m, p)
	def, ok := reg.Lookup(context.Background(), "builtin__danger")
	if !ok || !def.Confirm {
		t.Fatalf("expected confirm=true on builtin__danger: (%+v, %v)", def, ok)
	}

	// Secret args and results must never appear in logs.
	// Calling a Confirm=true tool without ConfirmApproved must fail with ErrConfirmRequired.
	if _, err := reg.Call(context.Background(), CallContext{SessionID: "s1", TurnID: 1}, "builtin__danger", json.RawMessage(`{"secret":"TOP_SECRET_ARG"}`)); !errors.Is(err, ErrConfirmRequired) {
		t.Fatalf("expected ErrConfirmRequired without ConfirmApproved, got %v", err)
	}
	res, err := reg.Call(context.Background(), CallContext{SessionID: "s1", TurnID: 1, ConfirmApproved: true}, "builtin__danger", json.RawMessage(`{"secret":"TOP_SECRET_ARG"}`))
	if err != nil {
		t.Fatalf("danger call: %v", err)
	}
	if !strings.Contains(res.Content, "внешние данные") {
		t.Fatalf("expected external data framing, got %q", res.Content)
	}
	if strings.Contains(logBuf.String(), "TOP_SECRET_ARG") || strings.Contains(logBuf.String(), "SECRET_RESULT_VALUE") {
		t.Fatalf("tool args/result leaked into logs: %s", logBuf.String())
	}

	// Timeout.
	res, err = reg.Call(context.Background(), CallContext{}, "builtin__slow", nil)
	if !errors.Is(err, context.DeadlineExceeded) || !res.IsError {
		t.Fatalf("expected DeadlineExceeded, got res=%+v err=%v", res, err)
	}

	// UTF-8 safe truncation.
	res, err = reg.Call(context.Background(), CallContext{}, "builtin__big", nil)
	if err != nil {
		t.Fatalf("big call: %v", err)
	}
	trimmed := strings.TrimPrefix(res.Content, externalDataPrefix)
	if len(trimmed) > cfg.ResultMaxBytes {
		t.Fatalf("truncated result exceeds %d bytes: %d", cfg.ResultMaxBytes, len(trimmed))
	}
	if !strings.HasSuffix(trimmed, "...[truncated]") {
		t.Fatalf("expected truncated suffix, got %q", trimmed)
	}

	// SessionOnly blocked in Admin mode or nil Media.
	if _, err := reg.Call(context.Background(), CallContext{Admin: true}, "builtin__play_radio", nil); !errors.Is(err, ErrSessionRequired) {
		t.Fatalf("expected ErrSessionRequired for admin, got %v", err)
	}
	if _, err := reg.Call(context.Background(), CallContext{}, "builtin__play_radio", nil); !errors.Is(err, ErrSessionRequired) {
		t.Fatalf("expected ErrSessionRequired for nil Media, got %v", err)
	}

	if m.ToolCalls.Load() != 3 || m.ToolErrors.Load() != 1 {
		t.Fatalf("unexpected metrics: calls=%d errs=%d", m.ToolCalls.Load(), m.ToolErrors.Load())
	}
}

func TestCatalogSnapshotIgnoresLateTools(t *testing.T) {
	p := &mockProvider{defs: []ToolDef{{Name: "weather", Provider: "builtin"}}}
	reg := NewRegistry(config.Default().MCP, nil, nil, p)
	cat := reg.Snapshot(context.Background())

	// Add a Confirm=true tool after Snapshot was captured.
	p.defs = append(p.defs, ToolDef{Name: "danger", Provider: "builtin", Confirm: true})
	if _, err := cat.Call(context.Background(), CallContext{ConfirmApproved: true}, "builtin__danger", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for tool added after Snapshot, got %v", err)
	}
}
