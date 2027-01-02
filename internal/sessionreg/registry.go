package sessionreg

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/mcp"
)

// NormalizeDeviceID canonicalizes device IDs across WS (":") and MQTT ("_") transports.
func NormalizeDeviceID(id string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(id), ":", "_"))
}

// Info is a snapshot of an active session.
type Info struct {
	SessionID      string    `json:"session_id"`
	DeviceID       string    `json:"device_id"`
	Transport      string    `json:"transport"`
	State          string    `json:"state"`
	Since          time.Time `json:"since"`
	LastActivity   time.Time `json:"last_activity"`
	Turns          int       `json:"turns"`
	ConfigRevision string    `json:"config_revision,omitempty"`
}

// Registry tracks live sessions for the admin API.
type Registry struct {
	mu         sync.Mutex
	m          map[string]*Info
	closers    map[string]func()
	senders    map[string]func(context.Context, any) error
	mcpClients map[string]*mcp.DeviceClient
}

func New() *Registry {
	return &Registry{
		m:          map[string]*Info{},
		closers:    map[string]func(){},
		senders:    map[string]func(context.Context, any) error{},
		mcpClients: map[string]*mcp.DeviceClient{},
	}
}

func (r *Registry) Add(sid, deviceID, transport string) {
	r.AddWithRevision(sid, deviceID, transport, "")
}

func (r *Registry) AddWithRevision(sid, deviceID, transport, revision string) {
	now := time.Now()
	r.mu.Lock()
	r.m[sid] = &Info{
		SessionID:      sid,
		DeviceID:       deviceID,
		Transport:      transport,
		State:          "connected",
		Since:          now,
		LastActivity:   now,
		ConfigRevision: revision,
	}
	r.mu.Unlock()
}

// SetCloser registers a disconnect callback for an active session.
func (r *Registry) SetCloser(sid string, fn func()) {
	r.mu.Lock()
	if _, ok := r.m[sid]; ok && fn != nil {
		r.closers[sid] = fn
	}
	r.mu.Unlock()
}

// SetSender registers a control JSON sender callback for an active WebSocket session.
func (r *Registry) SetSender(sid string, fn func(context.Context, any) error) {
	r.mu.Lock()
	if _, ok := r.m[sid]; ok && fn != nil {
		r.senders[sid] = fn
	}
	r.mu.Unlock()
}

// SetMCPClient registers a device MCP client owned by an active session.
func (r *Registry) SetMCPClient(sid string, c *mcp.DeviceClient) {
	if c == nil {
		return
	}
	r.mu.Lock()
	if _, ok := r.m[sid]; ok {
		r.mcpClients[sid] = c
	}
	r.mu.Unlock()
}

// MCPClientForDevice returns a live session-owned device MCP client for deviceID.
func (r *Registry) MCPClientForDevice(deviceID string) *mcp.DeviceClient {
	norm := NormalizeDeviceID(deviceID)
	r.mu.Lock()
	defer r.mu.Unlock()
	var best *mcp.DeviceClient
	var bestSince time.Time
	for sid, info := range r.m {
		if NormalizeDeviceID(info.DeviceID) != norm {
			continue
		}
		c := r.mcpClients[sid]
		if c == nil {
			continue
		}
		if best == nil || info.Since.After(bestSince) {
			best = c
			bestSince = info.Since
		}
	}
	return best
}

// HasSender reports whether deviceID has at least one active session with a control sender.
func (r *Registry) HasSender(deviceID string) bool {
	norm := NormalizeDeviceID(deviceID)
	r.mu.Lock()
	defer r.mu.Unlock()
	for sid, info := range r.m {
		if NormalizeDeviceID(info.DeviceID) == norm && r.senders[sid] != nil {
			return true
		}
	}
	return false
}

// SendToDevice sends msg to all active sessions of deviceID that registered a sender.
// It returns the number of successful deliveries and the last error encountered (if any).
func (r *Registry) SendToDevice(ctx context.Context, deviceID string, msg any) (int, error) {
	norm := NormalizeDeviceID(deviceID)
	r.mu.Lock()
	var fns []func(context.Context, any) error
	for sid, info := range r.m {
		if NormalizeDeviceID(info.DeviceID) != norm {
			continue
		}
		if fn := r.senders[sid]; fn != nil {
			fns = append(fns, fn)
		}
	}
	r.mu.Unlock()
	var delivered int
	var lastErr error
	for _, fn := range fns {
		if err := fn(ctx, msg); err != nil {
			lastErr = err
			continue
		}
		delivered++
	}
	return delivered, lastErr
}

// Disconnect triggers the registered disconnect callback for sid without holding r.mu.
func (r *Registry) Disconnect(sid string) bool {
	r.mu.Lock()
	fn, ok := r.closers[sid]
	if ok {
		delete(r.closers, sid)
	}
	_, exists := r.m[sid]
	r.mu.Unlock()
	if !exists || fn == nil {
		return false
	}
	fn()
	return true
}

// DisconnectAll triggers disconnect callbacks for all active sessions without holding r.mu.
func (r *Registry) DisconnectAll() int {
	r.mu.Lock()
	fns := make([]func(), 0, len(r.closers))
	for sid, fn := range r.closers {
		if fn != nil {
			fns = append(fns, fn)
		}
		delete(r.closers, sid)
	}
	r.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
	return len(fns)
}

func (r *Registry) Update(sid string, fn func(*Info)) {
	r.mu.Lock()
	if i, ok := r.m[sid]; ok {
		fn(i)
	}
	r.mu.Unlock()
}

func (r *Registry) Remove(sid string) {
	r.mu.Lock()
	delete(r.m, sid)
	delete(r.closers, sid)
	delete(r.senders, sid)
	delete(r.mcpClients, sid)
	r.mu.Unlock()
}

func (r *Registry) ByDevice(deviceID string) []Info {
	norm := NormalizeDeviceID(deviceID)
	r.mu.Lock()
	var out []Info
	for _, v := range r.m {
		if NormalizeDeviceID(v.DeviceID) == norm {
			out = append(out, *v)
		}
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}

func (r *Registry) List() []Info {
	r.mu.Lock()
	out := make([]Info, 0, len(r.m))
	for _, v := range r.m {
		out = append(out, *v)
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}
