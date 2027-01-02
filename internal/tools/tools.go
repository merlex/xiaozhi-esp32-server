// Package tools aggregates builtin, MCP, and per-session device tools behind
// a single allowlisted, rate/timeout-bounded registry.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/media"
)

// ErrSessionRequired is returned when a SessionOnly tool is invoked without a live session media controller.
var ErrSessionRequired = errors.New("tool requires an active device session")

// ErrNotFound is returned when a tool is unknown or filtered out by the allowlist.
var ErrNotFound = errors.New("tool not found or disallowed")

// ErrConfirmRequired is returned when a Confirm=true tool is invoked without explicit approval.
var ErrConfirmRequired = errors.New("tool requires explicit user confirmation")

// ToolDef describes a callable tool exposed by a Provider or Registry.
type ToolDef struct {
	Name            string          // normalized LLM-visible name
	Original        string          // original provider tool name
	Provider        string          // builtin | mcp:<server> | device
	Description     string          // human-readable description
	Parameters      json.RawMessage // JSON Schema object
	Confirm         bool            // requires explicit voice confirmation before execution
	SessionOnly     bool            // bound to a live session (e.g. play_radio, stop_media, device__*)
	TimeoutOverride time.Duration   // optional per-tool timeout floor (e.g. long device camera+Vision call)
}

// Result is the output of a tool invocation.
type Result struct {
	Content string
	IsError bool
}

// CallContext carries per-invocation session metadata.
type CallContext struct {
	SessionID       string
	DeviceID        string
	TurnID          uint64
	Media           *media.Controller
	MediaToken      media.TurnToken
	Admin           bool
	ConfirmApproved bool
}

// Provider exposes a set of tools from one source (builtin, MCP server, or device).
type Provider interface {
	List(ctx context.Context) ([]ToolDef, error)
	Call(ctx context.Context, call CallContext, name string, args json.RawMessage) (Result, error)
}
