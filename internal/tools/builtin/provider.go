// Package builtin provides built-in assistant tools: weather (Open-Meteo),
// news (RSS/Atom), optional search (Tavily/Yandex), and online radio (RadioBrowser).
package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/netguard"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

// Option customizes a builtin Provider (primarily for tests).
type Option func(*Provider)

// WithHTTPClient overrides both HTTP clients used by weather/news/search/radiobrowser lookups.
func WithHTTPClient(c *http.Client) Option {
	return func(p *Provider) {
		if c != nil {
			p.publicClient = c
			p.searchClient = c
		}
	}
}

// WithWeatherURLs overrides Open-Meteo geocoding and forecast base URLs.
func WithWeatherURLs(geoBase, forecastBase string) Option {
	return func(p *Provider) {
		if geoBase != "" {
			p.weatherGeoBase = strings.TrimRight(geoBase, "/")
		}
		if forecastBase != "" {
			p.weatherForecastBase = strings.TrimRight(forecastBase, "/")
		}
	}
}

// WithRadioBrowserURL overrides the RadioBrowser API base URL.
func WithRadioBrowserURL(base string) Option {
	return func(p *Provider) {
		if base != "" {
			p.radioBrowserBase = strings.TrimRight(base, "/")
		}
	}
}

// Provider exposes built-in tools configured from config.Config.
type Provider struct {
	cfg                 *config.Config
	publicClient        *http.Client
	searchClient        *http.Client
	weatherGeoBase      string
	weatherForecastBase string
	radioBrowserBase    string
}

// NewProvider builds the built-in tools provider for cfg.
func NewProvider(cfg *config.Config, opts ...Option) *Provider {
	searchPolicy := netguard.Policy{
		DialTimeout:                  8 * time.Second,
		ClientTimeout:                8 * time.Second,
		MaxRedirects:                 3,
		DisallowCrossOriginRedirects: true,
	}
	if cfg != nil {
		searchPolicy.AllowPrivate = cfg.Tools.Search.AllowPrivateEndpoints
		searchPolicy.AllowedPrivateHosts = append([]string(nil), cfg.Tools.Search.AllowedPrivateHosts...)
	}
	p := &Provider{
		cfg: cfg,
		publicClient: netguard.NewClient(netguard.Policy{
			AllowPrivate:  false,
			DialTimeout:   8 * time.Second,
			ClientTimeout: 8 * time.Second,
			MaxRedirects:  3,
		}),
		searchClient:        netguard.NewClient(searchPolicy),
		weatherGeoBase:      "https://geocoding-api.open-meteo.com",
		weatherForecastBase: "https://api.open-meteo.com",
		radioBrowserBase:    "https://de1.api.radio-browser.info",
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

func (p *Provider) searchEnabled() bool {
	if p == nil || p.cfg == nil {
		return false
	}
	prov := strings.ToLower(strings.TrimSpace(p.cfg.Tools.Search.Provider))
	if prov == "" || strings.TrimSpace(p.cfg.Tools.Search.APIKey) == "" {
		return false
	}
	if prov == "yandex" && strings.TrimSpace(p.cfg.Tools.Search.FolderID) == "" {
		return false
	}
	return true
}

// List implements tools.Provider.
func (p *Provider) List(_ context.Context) ([]tools.ToolDef, error) {
	defs := []tools.ToolDef{
		weatherToolDef(),
		newsToolDef(),
	}
	if p.searchEnabled() {
		defs = append(defs, searchToolDef())
	}
	if p.cfg != nil && p.cfg.Media.Enabled {
		defs = append(defs, playRadioToolDef(p.cfg.Media.Stations), stopMediaToolDef())
	}
	return defs, nil
}

// Call implements tools.Provider.
func (p *Provider) Call(ctx context.Context, call tools.CallContext, name string, args json.RawMessage) (tools.Result, error) {
	switch name {
	case "weather", "builtin__weather":
		return p.callWeather(ctx, args)
	case "news", "builtin__news":
		return p.callNews(ctx, args)
	case "search", "builtin__search":
		if !p.searchEnabled() {
			return tools.Result{Content: "поиск не настроен", IsError: true}, tools.ErrNotFound
		}
		return p.callSearch(ctx, args)
	case "play_radio", "builtin__play_radio":
		if p.cfg == nil || !p.cfg.Media.Enabled {
			return tools.Result{Content: "онлайн-радио отключено в конфиге", IsError: true}, tools.ErrNotFound
		}
		return p.callPlayRadio(ctx, call, args)
	case "stop_media", "builtin__stop_media":
		if p.cfg == nil || !p.cfg.Media.Enabled {
			return tools.Result{Content: "онлайн-радио отключено в конфиге", IsError: true}, tools.ErrNotFound
		}
		return p.callStopMedia(call)
	default:
		return tools.Result{Content: fmt.Sprintf("unknown builtin tool %q", name), IsError: true}, tools.ErrNotFound
	}
}
