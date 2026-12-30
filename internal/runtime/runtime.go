// Package runtime holds the reloadable dependency snapshot shared by transports.
package runtime

import (
	"log/slog"
	"sync/atomic"

	"github.com/merlex/xiaozhi-esp32-server/internal/asr"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/dialog"
	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
	"github.com/merlex/xiaozhi-esp32-server/internal/tts"
)

// Deps is an immutable snapshot of config + providers + shared stores.
type Deps struct {
	Cfg      *config.Config
	ASR      asr.Recognizer
	LLM      llm.Chatter
	TTS      tts.Synthesizer
	History  *dialog.Store
	Devices  *device.Registry
	Sessions *sessionreg.Registry
	Metrics  *metrics.Metrics
	Logger   *slog.Logger
}

// Build constructs providers for cfg.
func Build(cfg *config.Config, logger *slog.Logger, history *dialog.Store, devices *device.Registry, sessions *sessionreg.Registry, m *metrics.Metrics) (*Deps, error) {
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
	return &Deps{
		Cfg: cfg, ASR: a, LLM: l, TTS: t,
		History: history, Devices: devices, Sessions: sessions, Metrics: m, Logger: logger,
	}, nil
}

// Provider is an atomically swappable Deps snapshot (hot reload).
type Provider struct {
	v atomic.Pointer[Deps]
}

func NewProvider(d *Deps) *Provider {
	p := &Provider{}
	p.v.Store(d)
	return p
}

func (p *Provider) Get() *Deps  { return p.v.Load() }
func (p *Provider) Set(d *Deps) { p.v.Store(d) }
