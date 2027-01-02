package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/netguard"
)

// ProbeResult is a safe structured result returned by ProbeHTTP.
type ProbeResult struct {
	OK          bool     `json:"ok"`
	LatencyMS   float64  `json:"latency_ms"`
	ToolCount   int      `json:"tool_count"`
	SampleTools []string `json:"sample_tools,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// HTTPClient implements MCP Streamable HTTP (JSON and SSE responses) with optional Mcp-Session-Id.
type HTTPClient struct {
	url       string
	headers   map[string]string
	client    *http.Client
	sessionMu sync.RWMutex
	sessionID string
	nextID    atomic.Int64
}

// NewHTTPClient creates an HTTP MCP client using the default public-only network policy.
func NewHTTPClient(url string, headers map[string]string, timeout time.Duration) *HTTPClient {
	return NewHTTPClientWithPolicy(url, headers, timeout, netguard.Policy{
		DialTimeout:   timeout,
		ClientTimeout: timeout,
		MaxRedirects:  3,
	})
}

// NewHTTPClientWithPolicy creates an HTTP MCP client enforcing the given netguard policy.
func NewHTTPClientWithPolicy(url string, headers map[string]string, timeout time.Duration, policy netguard.Policy) *HTTPClient {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if policy.DialTimeout <= 0 {
		policy.DialTimeout = timeout
	}
	if policy.ClientTimeout <= 0 {
		policy.ClientTimeout = timeout
	}
	policy.DisallowCrossOriginRedirects = true
	hdrs := make(map[string]string, len(headers))
	for k, v := range headers {
		hdrs[k] = v
	}
	return &HTTPClient{
		url:     strings.TrimSpace(url),
		headers: hdrs,
		client:  netguard.NewClient(policy),
	}
}

// ProbeHTTP runs Initialize + ListTools against a candidate HTTP MCP endpoint using policy,
// never persisting settings or leaking header values in the returned result.
func ProbeHTTP(ctx context.Context, rawURL string, headers map[string]string, policy netguard.Policy, timeout time.Duration) ProbeResult {
	start := time.Now()
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return ProbeResult{OK: false, Error: "url is required"}
	}
	if _, err := netguard.ParseURL(u); err != nil {
		return ProbeResult{OK: false, Error: err.Error()}
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cli := NewHTTPClientWithPolicy(u, headers, timeout, policy)
	defer func() { _ = cli.Close() }()
	if err := cli.Initialize(pctx); err != nil {
		return ProbeResult{OK: false, LatencyMS: float64(time.Since(start).Microseconds()) / 1000, Error: sanitizeProbeErr(err, headers)}
	}
	list, err := cli.ListTools(pctx)
	if err != nil {
		return ProbeResult{OK: false, LatencyMS: float64(time.Since(start).Microseconds()) / 1000, Error: sanitizeProbeErr(err, headers)}
	}
	samples := make([]string, 0, min(len(list), 5))
	for i := 0; i < len(list) && i < 5; i++ {
		samples = append(samples, list[i].Name)
	}
	return ProbeResult{
		OK:          true,
		LatencyMS:   float64(time.Since(start).Microseconds()) / 1000,
		ToolCount:   len(list),
		SampleTools: samples,
	}
}

func sanitizeProbeErr(err error, headers map[string]string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, v := range headers {
		if len(v) >= 4 {
			msg = strings.ReplaceAll(msg, v, "***")
		}
	}
	if len(msg) > 256 {
		msg = msg[:256]
	}
	return msg
}

func (c *HTTPClient) post(ctx context.Context, msg RPCRequest) (*RPCResponse, error) {
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	c.sessionMu.RLock()
	sid := c.sessionID
	c.sessionMu.RUnlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mcp http request: %w", err)
	}
	defer resp.Body.Close()
	if newSID := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); newSID != "" {
		c.sessionMu.Lock()
		c.sessionID = newSID
		c.sessionMu.Unlock()
	}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("mcp http status %d", resp.StatusCode)
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return parseSSEResponse(resp.Body, msg.ID)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("mcp http read: %w", err)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	var rpcResp RPCResponse
	if err := json.Unmarshal(body, &rpcResp); err != nil {
		return nil, fmt.Errorf("mcp http decode: %w", err)
	}
	return &rpcResp, nil
}

func parseSSEResponse(r io.Reader, wantID any) (*RPCResponse, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var dataLines []string
	var last *RPCResponse
	flush := func() (*RPCResponse, bool) {
		if len(dataLines) == 0 {
			return nil, false
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		var resp RPCResponse
		if err := json.Unmarshal([]byte(payload), &resp); err != nil {
			return nil, false
		}
		last = &resp
		if wantID != nil && len(resp.ID) > 0 {
			if id, ok := parseNumericID(resp.ID); ok {
				if wid, ok2 := wantID.(int64); ok2 && id == wid {
					return &resp, true
				}
			}
		}
		return nil, false
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if found, ok := flush(); ok {
				return found, nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if found, ok := flush(); ok {
		return found, nil
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("mcp sse read: %w", err)
	}
	return last, nil
}

func (c *HTTPClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	resp, err := c.post(ctx, RPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, fmt.Errorf("mcp http empty response for %s", method)
	}
	if resp.Error != nil {
		return nil, resp.Error
	}
	return resp.Result, nil
}

func (c *HTTPClient) Initialize(ctx context.Context) error {
	if _, err := c.call(ctx, "initialize", initializeParams()); err != nil {
		return err
	}
	_, _ = c.post(ctx, RPCRequest{JSONRPC: "2.0", Method: "notifications/initialized"})
	return nil
}

func (c *HTTPClient) ListTools(ctx context.Context) ([]ToolInfo, error) {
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

func (c *HTTPClient) CallTool(ctx context.Context, name string, args json.RawMessage) (CallToolResult, error) {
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

// ResetSession clears the cached Mcp-Session-Id before reconnecting.
func (c *HTTPClient) ResetSession() {
	c.sessionMu.Lock()
	c.sessionID = ""
	c.sessionMu.Unlock()
}

func (c *HTTPClient) Close() error {
	return nil
}
