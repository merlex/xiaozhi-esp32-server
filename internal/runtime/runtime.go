// Package runtime holds the reloadable dependency snapshot shared by transports.
package runtime

import (
	"context"
	"log/slog"
	"sync"

	"github.com/merlex/xiaozhi-esp32-server/internal/asr"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/dialog"
	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
	"github.com/merlex/xiaozhi-esp32-server/internal/mcp"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
	"github.com/merlex/xiaozhi-esp32-server/internal/tts"
)

// Deps is an immutable snapshot of config + providers + shared stores.
type Deps struct {
	Cfg      *config.Config
	ASR      asr.Recognizer
	LLM      llm.Chatter
	TTS      tts.Synthesizer
	MCP      *mcp.Manager
	Tools    *tools.Registry
	History  *dialog.Store
	Devices  *device.Registry
	Sessions *sessionreg.Registry
	Metrics  *metrics.Metrics
	Logger   *slog.Logger

	closeOnce sync.Once
	onClose   func() // optional hook for tests
}

// Close tears down snapshot-owned resources (such as stdio/HTTP MCP servers) idempotently.
func (d *Deps) Close() {
	if d == nil {
		return
	}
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

// BuildOption configures Build.
type BuildOption func(*buildOptions)

type buildOptions struct {
	extraProviders []tools.Provider
}

// WithToolProviders adds additional tool providers (e.g. builtin weather/news/search/radio)
// to the snapshot's Registry.
func WithToolProviders(providers ...tools.Provider) BuildOption {
	return func(o *buildOptions) {
		o.extraProviders = append(o.extraProviders, providers...)
	}
}

// Build constructs providers for cfg.
func Build(cfg *config.Config, logger *slog.Logger, history *dialog.Store, devices *device.Registry, sessions *sessionreg.Registry, m *metrics.Metrics, opts ...BuildOption) (*Deps, error) {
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
	if cfg.MCP.Enabled {
		mcpMgr.Start(context.Background())
	}
	providers := append([]tools.Provider(nil), bo.extraProviders...)
	providers = append(providers, mcpMgr.Providers()...)
	reg := tools.NewRegistry(cfg.MCP, logger, m, providers...)
	return &Deps{
		Cfg: cfg, ASR: a, LLM: l, TTS: t,
		MCP: mcpMgr, Tools: reg,
		History: history, Devices: devices, Sessions: sessions, Metrics: m, Logger: logger,
	}, nil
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
