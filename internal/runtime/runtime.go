// Package runtime holds the reloadable dependency snapshot shared by transports.
package runtime

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/asr"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/dialog"
	"github.com/merlex/xiaozhi-esp32-server/internal/glyphs"
	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
	"github.com/merlex/xiaozhi-esp32-server/internal/mcp"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
	"github.com/merlex/xiaozhi-esp32-server/internal/observability"
	"github.com/merlex/xiaozhi-esp32-server/internal/ota"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
	"github.com/merlex/xiaozhi-esp32-server/internal/tts"
	"github.com/merlex/xiaozhi-esp32-server/internal/vision"
)

// Deps is an immutable snapshot of config + providers + shared stores.
type Deps struct {
	Cfg      *config.Config
	Revision string
	ASR      asr.Recognizer
	LLM      llm.Chatter
	TTS      tts.Synthesizer
	MCP      *mcp.Manager
	Tools    *tools.Registry
	Vision   *vision.Service
	Glyphs   *glyphs.Provider
	OTA      *ota.Manager
	History  *dialog.Store
	Devices  *device.Registry
	Sessions *sessionreg.Registry
	Metrics  *metrics.Metrics
	Obs      *observability.Collector
	Logger   *slog.Logger

	stateMu   sync.Mutex
	activated bool
	closed    bool
	closeOnce sync.Once
	onClose   func() // optional hook for tests
}

// Activate starts snapshot-owned MCP connections once if the snapshot has not been closed.
// Calling Activate after Close is a safe no-op.
func (d *Deps) Activate(ctx context.Context) {
	if d == nil {
		return
	}
	d.stateMu.Lock()
	if d.closed || d.activated {
		d.stateMu.Unlock()
		return
	}
	d.activated = true
	mgr := d.MCP
	enabled := d.Cfg != nil && d.Cfg.MCP.Enabled
	d.stateMu.Unlock()
	if enabled && mgr != nil {
		mgr.Start(ctx)
	}
}

// ActivateAsync starts snapshot-owned MCP connections in a background goroutine
// tracked by MCP.Close so publishing a snapshot never blocks on offline MCP servers.
func (d *Deps) ActivateAsync() {
	if d == nil {
		return
	}
	d.stateMu.Lock()
	if d.closed || d.activated {
		d.stateMu.Unlock()
		return
	}
	d.activated = true
	mgr := d.MCP
	enabled := d.Cfg != nil && d.Cfg.MCP.Enabled
	d.stateMu.Unlock()
	if enabled && mgr != nil {
		mgr.StartAsync()
	}
}

// Close tears down snapshot-owned resources (such as stdio/HTTP MCP servers) idempotently.
func (d *Deps) Close() {
	if d == nil {
		return
	}
	d.stateMu.Lock()
	d.closed = true
	d.stateMu.Unlock()
	d.closeOnce.Do(func() {
		if d.MCP != nil {
			d.MCP.Close()
		}
		if d.onClose != nil {
			d.onClose()
		}
	})
}

// ExtraProvidersFunc lets app/composition root register builtin tool providers
// without introducing import cycles.
type ExtraProvidersFunc func(cfg *config.Config, logger *slog.Logger, m *metrics.Metrics) []tools.Provider

// BuildOption configures Build / Prepare.
type BuildOption func(*buildOptions)

type buildOptions struct {
	extraProviders []tools.Provider
	revision       string
	obs            *observability.Collector
	visionTokens   *vision.TokenManager
	otaMgr         *ota.Manager
	httpAddr       func() string
}

// WithOTA attaches the persistent process-wide OTA manager to the snapshot.
func WithOTA(mgr *ota.Manager) BuildOption {
	return func(o *buildOptions) {
		o.otaMgr = mgr
	}
}

// WithVisionTokens shares a process-wide Vision HMAC key across config reloads.
func WithVisionTokens(tm *vision.TokenManager) BuildOption {
	return func(o *buildOptions) {
		o.visionTokens = tm
	}
}

// WithHTTPAddr supplies the actual bound HTTP listener address for device-facing URL fallbacks.
func WithHTTPAddr(fn func() string) BuildOption {
	return func(o *buildOptions) {
		o.httpAddr = fn
	}
}

// WithObservability attaches the observability collector to the snapshot and tool registry.
func WithObservability(obs *observability.Collector) BuildOption {
	return func(o *buildOptions) {
		o.obs = obs
	}
}

// WithRevision attaches the config revision string to the built Deps snapshot.
func WithRevision(rev string) BuildOption {
	return func(o *buildOptions) {
		o.revision = rev
	}
}

// WithToolProviders adds additional tool providers (e.g. builtin weather/news/search/radio)
// to the snapshot's Registry.
func WithToolProviders(providers ...tools.Provider) BuildOption {
	return func(o *buildOptions) {
		o.extraProviders = append(o.extraProviders, providers...)
	}
}

// Prepare constructs providers and local dependencies for cfg WITHOUT starting
// external MCP subprocesses or HTTP connections. Call Activate or ActivateAsync
// only after persisting and publishing the snapshot.
func Prepare(cfg *config.Config, logger *slog.Logger, history *dialog.Store, devices *device.Registry, sessions *sessionreg.Registry, m *metrics.Metrics, opts ...BuildOption) (*Deps, error) {
	var bo buildOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&bo)
		}
	}
	a, err := asr.New(cfg.ASR)
	if err != nil {
		return nil, err
	}
	l, err := llm.New(cfg.LLM)
	if err != nil {
		return nil, err
	}
	t, err := tts.New(cfg.TTS, tts.WithMetrics(m))
	if err != nil {
		return nil, err
	}
	mcpMgr := mcp.NewManager(cfg.MCP, logger)
	providers := append([]tools.Provider(nil), bo.extraProviders...)
	providers = append(providers, mcpMgr.Providers()...)
	reg := tools.NewRegistry(cfg.MCP, logger, m, providers...)
	if bo.obs != nil {
		obs := bo.obs
		reg.SetObserver(func(call tools.CallContext, toolName string, dur time.Duration, isErr bool) {
			obs.RecordToolCall(call.DeviceID, call.SessionID, call.TurnID, toolName, dur, isErr)
		})
	}
	var gp *glyphs.Provider
	if cfg.GlyphPush.Enabled && len(cfg.GlyphPush.Manifests) > 0 {
		gp = glyphs.NewProvider(cfg.GlyphPush.Manifests, cfg.GlyphPush.MaxGlyphs, cfg.GlyphPush.MaxBitmapBytes, logger)
	}
	visionTokens := bo.visionTokens
	if visionTokens == nil {
		tm, err := vision.NewTokenManager()
		if err != nil {
			return nil, err
		}
		visionTokens = tm
	}
	visionSvc := vision.NewService(cfg, visionTokens, logger, bo.obs, bo.httpAddr)
	return &Deps{
		Cfg: cfg, Revision: bo.revision, ASR: a, LLM: l, TTS: t,
		MCP: mcpMgr, Tools: reg, Vision: visionSvc, Glyphs: gp, OTA: bo.otaMgr,
		History: history, Devices: devices, Sessions: sessions, Metrics: m, Obs: bo.obs, Logger: logger,
	}, nil
}

// Build constructs providers for cfg and activates MCP servers immediately.
func Build(cfg *config.Config, logger *slog.Logger, history *dialog.Store, devices *device.Registry, sessions *sessionreg.Registry, m *metrics.Metrics, opts ...BuildOption) (*Deps, error) {
	deps, err := Prepare(cfg, logger, history, devices, sessions, m, opts...)
	if err != nil {
		return nil, err
	}
	deps.Activate(context.Background())
	return deps, nil
}

type refEntry struct {
	deps *Deps
	refs int
}

// Provider manages a reference-counted hot-reloadable Deps snapshot.
// The currently active snapshot holds a baseline refcount of 1, released on Swap or Close.
type Provider struct {
	mu     sync.Mutex
	active *refEntry
	closed bool
}

// NewProvider wraps d with a baseline refcount of 1.
func NewProvider(d *Deps) *Provider {
	p := &Provider{}
	if d != nil {
		p.active = &refEntry{deps: d, refs: 1}
	}
	return p
}

// Get returns the currently active snapshot without incrementing its refcount.
// Callers that hold a snapshot across async I/O, sessions, or admin tool calls must use Acquire.
func (p *Provider) Get() *Deps {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active == nil {
		return nil
	}
	return p.active.deps
}

// Acquire returns the active snapshot and an idempotent release function.
// When the last holder (including the baseline reference) releases, Deps.Close is invoked outside the lock.
func (p *Provider) Acquire() (*Deps, func()) {
	p.mu.Lock()
	entry := p.active
	if entry == nil {
		p.mu.Unlock()
		return nil, func() {}
	}
	entry.refs++
	deps := entry.deps
	p.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			var toClose *Deps
			p.mu.Lock()
			entry.refs--
			if entry.refs == 0 {
				toClose = entry.deps
			}
			p.mu.Unlock()
			if toClose != nil {
				toClose.Close()
			}
		})
	}
	return deps, release
}

// Swap atomically installs newDeps with baseline refcount=1 and releases the old snapshot's baseline ref.
// If no sessions or admin calls hold oldDeps, oldDeps.Close is called immediately after unlocking.
func (p *Provider) Swap(newDeps *Deps) {
	var toClose *Deps
	p.mu.Lock()
	old := p.active
	if newDeps != nil {
		p.active = &refEntry{deps: newDeps, refs: 1}
	} else {
		p.active = nil
	}
	if old != nil {
		old.refs--
		if old.refs == 0 {
			toClose = old.deps
		}
	}
	p.mu.Unlock()
	if toClose != nil {
		toClose.Close()
	}
}

// Set is an alias for Swap.
func (p *Provider) Set(d *Deps) { p.Swap(d) }

// Close releases the baseline reference of the active snapshot (idempotent).
func (p *Provider) Close() {
	var toClose *Deps
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	old := p.active
	p.active = nil
	if old != nil {
		old.refs--
		if old.refs == 0 {
			toClose = old.deps
		}
	}
	p.mu.Unlock()
	if toClose != nil {
		toClose.Close()
	}
}
