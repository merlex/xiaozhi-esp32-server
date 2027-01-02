// Package mcp implements pure-Go MCP clients for stdio, Streamable HTTP/SSE,
// and per-session xiaozhi device MCP over WebSocket/MQTT JSON-RPC 2.0.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	ProtocolVersion       = "2024-11-05"
	ProtocolVersionModern = "2026-07-28"
	VisionExtension       = "me.xiaozhi/vision"
)

// RPCRequest is a JSON-RPC 2.0 request or notification.
type RPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// RPCError is a JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("mcp rpc error %d: %s", e.Code, e.Message)
}

// RPCResponse is a JSON-RPC 2.0 response object.
type RPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// ToolAnnotations carries MCP tool audience annotations.
type ToolAnnotations struct {
	Audience []string `json:"audience,omitempty"`
}

// ToolInfo is a single tool entry returned by MCP tools/list.
type ToolInfo struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	InputSchema json.RawMessage  `json:"inputSchema,omitempty"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
}

// IsUserOnly reports whether annotations.audience includes "user".
func (t ToolInfo) IsUserOnly() bool {
	if t.Annotations == nil {
		return false
	}
	for _, a := range t.Annotations.Audience {
		if strings.EqualFold(strings.TrimSpace(a), "user") {
			return true
		}
	}
	return false
}

// ToolsListResult is the response payload of tools/list.
type ToolsListResult struct {
	Tools      []ToolInfo `json:"tools"`
	NextCursor string     `json:"nextCursor,omitempty"`
	TTLMs      int        `json:"ttlMs,omitempty"`
	CacheScope string     `json:"cacheScope,omitempty"`
}

// DiscoverCapabilities is the capabilities object returned by server/discover.
type DiscoverCapabilities struct {
	Tools      json.RawMessage            `json:"tools,omitempty"`
	Extensions map[string]json.RawMessage `json:"extensions,omitempty"`
}

// DiscoverResult is the response payload of server/discover.
type DiscoverResult struct {
	ResultType        string               `json:"resultType,omitempty"`
	SupportedVersions []string             `json:"supportedVersions"`
	Capabilities      DiscoverCapabilities `json:"capabilities"`
	TTLMs             int                  `json:"ttlMs,omitempty"`
	CacheScope        string               `json:"cacheScope,omitempty"`
}

// ContentItem is a single content block returned by tools/call.
type ContentItem struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Data     string `json:"data,omitempty"`
	Image    string `json:"image,omitempty"` // legacy wrapped ImageContent JSON string
}

// ImageData extracts mime type and base64 data for modern and legacy ImageContent.
func (c ContentItem) ImageData() (mimeType, data string, ok bool) {
	if c.Type != "image" {
		return "", "", false
	}
	if c.MimeType != "" && c.Data != "" {
		return c.MimeType, c.Data, true
	}
	if c.Image != "" {
		var inner struct {
			Type     string `json:"type"`
			MimeType string `json:"mimeType"`
			Data     string `json:"data"`
		}
		if err := json.Unmarshal([]byte(c.Image), &inner); err == nil && inner.Data != "" {
			return inner.MimeType, inner.Data, true
		}
	}
	return "", "", false
}

// CallToolResult is the response payload of tools/call.
type CallToolResult struct {
	Content []ContentItem `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// FormatText concatenates content blocks into a single tool output string.
func (r CallToolResult) FormatText() string {
	if len(r.Content) == 0 {
		return ""
	}
	parts := make([]string, 0, len(r.Content))
	for _, c := range r.Content {
		if c.Type == "image" {
			if mime, data, ok := c.ImageData(); ok {
				parts = append(parts, "data:"+mime+";base64,"+data)
			} else if c.Image != "" {
				parts = append(parts, c.Image)
			} else if c.Text != "" {
				parts = append(parts, c.Text)
			}
			continue
		}
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// ServerStatus is a read-only summary returned by admin APIs (without secrets).
type ServerStatus struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`
	Enabled   bool   `json:"enabled"`
	Status    string `json:"status"` // disabled | connected | error
	ToolCount int    `json:"tool_count"`
	Error     string `json:"error,omitempty"`
}

// Client is a connected MCP server transport.
type Client interface {
	Initialize(ctx context.Context) error
	ListTools(ctx context.Context) ([]ToolInfo, error)
	CallTool(ctx context.Context, name string, args json.RawMessage) (CallToolResult, error)
	Close() error
}

func initializeParams() map[string]any {
	return map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "xiaozhi-go",
			"version": "0.1.0",
		},
	}
}
