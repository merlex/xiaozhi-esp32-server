package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/netguard"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

type managedServer struct {
	mgr          *Manager
	cfg          config.MCPServerConfig
	client       Client
	confirm      map[string]struct{}
	mu           sync.RWMutex
	cached       []ToolInfo
	status       string // disabled | pending | connected | error | reconnecting | closed
	errMsg       string
	reconnecting bool
}

func (ms *managedServer) List(_ context.Context) ([]tools.ToolDef, error) {
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	if ms.status != "connected" {
		return nil, nil
	}
	provider := "mcp:" + ms.cfg.Name
	out := make([]tools.ToolDef, 0, len(ms.cached))
	for _, ti := range ms.cached {
		norm := tools.NormalizeName(provider, ti.Name)
		_, confNorm := ms.confirm[norm]
		_, confOrig := ms.confirm[ti.Name]
		out = append(out, tools.ToolDef{
			Name:        norm,
			Original:    ti.Name,
			Provider:    provider,
			Description: ti.Description,
			Parameters:  ti.InputSchema,
			Confirm:     confNorm || confOrig,
		})
	}
	return out, nil
}

func (ms *managedServer) Call(ctx context.Context, _ tools.CallContext, name string, args json.RawMessage) (tools.Result, error) {
	ms.mu.RLock()
	cli := ms.client
	status := ms.status
	ms.mu.RUnlock()
	if cli == nil || status != "connected" {
		return tools.Result{Content: "mcp server unavailable", IsError: true}, errors.New("mcp server unavailable")
	}
	res, err := cli.CallTool(ctx, name, args)
	if err != nil {
		var rpcErr *RPCError
		// Transport errors (not JSON-RPC application errors) mark the server broken and trigger reconnect.
		// Never auto-retry tools/call because the remote side effect may be indeterminate.
		if !errors.As(err, &rpcErr) && !errors.Is(err, context.Canceled) {
			ms.mgr.markBroken(ms, cli, err)
		}
		return tools.Result{IsError: true}, err
	}
	return tools.Result{
		Content: res.FormatText(),
		IsError: res.IsError,
	}, nil
}

// Manager owns all configured stdio/HTTP MCP server clients for one runtime snapshot
// and supervises reconnection with bounded exponential backoff.
type Manager struct {
	logger         *slog.Logger
	timeout        time.Duration
	httpPolicy     netguard.Policy
	initialBackoff time.Duration
	maxBackoff     time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	servers []*managedServer
	closed  bool
}

// NewManager constructs a Manager for cfg (call Start to connect enabled servers).
func NewManager(cfg config.MCPConfig, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	timeout := cfg.ToolTimeout.D()
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		logger:  logger,
		timeout: timeout,
		httpPolicy: netguard.Policy{
			AllowPrivate:        cfg.AllowPrivateEndpoints,
			AllowedPrivateHosts: append([]string(nil), cfg.AllowedPrivateHosts...),
			DialTimeout:         timeout,
			ClientTimeout:       timeout,
			MaxRedirects:        3,
		},
		initialBackoff: time.Second,
		maxBackoff:     30 * time.Second,
		ctx:            ctx,
		cancel:         cancel,
	}
	servers := make([]*managedServer, 0, len(cfg.Servers))
	for _, sc := range cfg.Servers {
		confirm := make(map[string]struct{}, len(sc.ConfirmTools))
		for _, c := range sc.ConfirmTools {
			if s := strings.TrimSpace(c); s != "" {
				confirm[s] = struct{}{}
			}
		}
		status := "disabled"
		if sc.Enabled {
			status = "pending"
		}
		servers = append(servers, &managedServer{
			mgr:     m,
			cfg:     sc,
			confirm: confirm,
			status:  status,
		})
	}
	m.servers = servers
	return m
}

// SetReconnectBackoff overrides reconnect backoff bounds (primarily for tests).
func (m *Manager) SetReconnectBackoff(initial, max time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if initial > 0 {
		m.initialBackoff = initial
	}
	if max > 0 {
		m.maxBackoff = max
	}
}

func (m *Manager) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

func (m *Manager) connectServer(parent context.Context, ms *managedServer) error {
	cctx, cancel := context.WithTimeout(parent, m.timeout)
	defer cancel()

	var (
		cli Client
		err error
	)
	switch ms.cfg.Transport {
	case "stdio":
		sc, e := NewStdioClient(ms.cfg.Command, ms.cfg.Args, ms.cfg.Env, ms.cfg.Cwd)
		if e != nil {
			err = e
		} else {
			cli = sc
		}
	case "http":
		cli = NewHTTPClientWithPolicy(ms.cfg.URL, ms.cfg.Headers, m.timeout, m.httpPolicy)
	}
	if err == nil {
		err = cli.Initialize(cctx)
	}
	var list []ToolInfo
	if err == nil {
		list, err = cli.ListTools(cctx)
	}
	if err != nil {
		if cli != nil {
			_ = cli.Close()
		}
		return err
	}

	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		_ = cli.Close()
		return errors.New("mcp manager closed")
	}

	ms.mu.Lock()
	old := ms.client
	ms.client = cli
	ms.cached = list
	ms.status = "connected"
	ms.errMsg = ""
	ms.mu.Unlock()
	if old != nil && old != cli {
		_ = old.Close()
	}

	// Watch stdio clients so unexpected subprocess exits immediately clear tools and reconnect.
	if sc, ok := cli.(*StdioClient); ok {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			select {
			case <-m.ctx.Done():
			case <-sc.Done():
				m.markBroken(ms, cli, errors.New("stdio subprocess exited"))
			}
		}()
	}

	m.logger.Info("mcp server connected", "server", ms.cfg.Name, "transport", ms.cfg.Transport, "tools", len(list))
	return nil
}

func (m *Manager) markBroken(ms *managedServer, cli Client, err error) {
	if m.isClosed() {
		return
	}
	ms.mu.Lock()
	if ms.client != cli || ms.status == "closed" {
		ms.mu.Unlock()
		return
	}
	ms.client = nil
	ms.cached = nil
	ms.status = "reconnecting"
	if err != nil {
		ms.errMsg = err.Error()
	}
	ms.mu.Unlock()

	if cli != nil {
		_ = cli.Close()
	}
	m.logger.Warn("mcp server disconnected; scheduling reconnect", "server", ms.cfg.Name, "transport", ms.cfg.Transport, "err", err)
	m.scheduleReconnect(ms)
}

func (m *Manager) scheduleReconnect(ms *managedServer) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	initial := m.initialBackoff
	maxBackoff := m.maxBackoff
	m.mu.Unlock()

	ms.mu.Lock()
	if ms.reconnecting || ms.status == "closed" {
		ms.mu.Unlock()
		return
	}
	ms.reconnecting = true
	ms.mu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ownsReconnect := true
		defer func() {
			if ownsReconnect {
				ms.mu.Lock()
				ms.reconnecting = false
				ms.mu.Unlock()
			}
		}()
		backoff := initial
		for {
			t := time.NewTimer(backoff)
			select {
			case <-m.ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			if m.isClosed() {
				return
			}
			if err := m.connectServer(m.ctx, ms); err == nil {
				// Publication precedes connectServer's return. A call or stdio
				// watcher may have already marked this new client broken, so
				// keep owning retries unless it is still connected. Releasing
				// ownership under the same lock as markBroken ensures a later
				// disconnect can start its own worker without losing its retry.
				ms.mu.Lock()
				if ms.status == "connected" && ms.client != nil {
					ms.reconnecting = false
					ownsReconnect = false
					ms.mu.Unlock()
					return
				}
				ms.mu.Unlock()
			} else if m.ctx.Err() == nil {
				ms.mu.Lock()
				if ms.status != "closed" {
					ms.status = "reconnecting"
					ms.errMsg = err.Error()
				}
				ms.mu.Unlock()
			}
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}()
}

// Start connects all enabled servers and caches their tool lists.
// Individual server failures degrade gracefully and schedule background reconnect.
func (m *Manager) Start(ctx context.Context) {
	for _, ms := range m.servers {
		if !ms.cfg.Enabled {
			continue
		}
		if m.isClosed() || ctx.Err() != nil {
			return
		}
		if err := m.connectServer(ctx, ms); err != nil {
			if m.isClosed() {
				return
			}
			ms.mu.Lock()
			if ms.status != "closed" {
				ms.status = "error"
				ms.errMsg = err.Error()
				ms.cached = nil
			}
			ms.mu.Unlock()
			m.logger.Warn("mcp server start failed", "server", ms.cfg.Name, "transport", ms.cfg.Transport, "err", err)
			m.scheduleReconnect(ms)
		}
	}
}

// StartAsync launches Start in a background goroutine tracked by Close().
// If Close has already been called, StartAsync is a no-op.
func (m *Manager) StartAsync() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.wg.Add(1)
	ctx := m.ctx
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		m.Start(ctx)
	}()
}

// Providers returns tools.Provider views for all enabled servers.
func (m *Manager) Providers() []tools.Provider {
	if m == nil {
		return nil
	}
	out := make([]tools.Provider, 0, len(m.servers))
	for _, ms := range m.servers {
		if ms.cfg.Enabled {
			out = append(out, ms)
		}
	}
	return out
}

// Statuses returns read-only status snapshots for admin APIs.
func (m *Manager) Statuses() []ServerStatus {
	if m == nil {
		return nil
	}
	out := make([]ServerStatus, 0, len(m.servers))
	for _, ms := range m.servers {
		ms.mu.RLock()
		out = append(out, ServerStatus{
			Name:      ms.cfg.Name,
			Transport: ms.cfg.Transport,
			Enabled:   ms.cfg.Enabled,
			Status:    ms.status,
			ToolCount: len(ms.cached),
			Error:     ms.errMsg,
		})
		ms.mu.RUnlock()
	}
	return out
}

// Close cancels reconnect loops, closes all managed server clients, and waits for background goroutines.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.cancel()
	servers := append([]*managedServer(nil), m.servers...)
	m.mu.Unlock()

	for _, ms := range servers {
		ms.mu.Lock()
		cli := ms.client
		ms.client = nil
		ms.cached = nil
		if ms.cfg.Enabled {
			ms.status = "closed"
		}
		ms.mu.Unlock()
		if cli != nil {
			_ = cli.Close()
		}
	}
	m.wg.Wait()
}
