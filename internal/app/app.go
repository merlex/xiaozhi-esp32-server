// Package app wires all components together.
package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/admin"
	"github.com/merlex/xiaozhi-esp32-server/internal/asr"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/devmedia"
	"github.com/merlex/xiaozhi-esp32-server/internal/dialog"
	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
	"github.com/merlex/xiaozhi-esp32-server/internal/logging"
	"github.com/merlex/xiaozhi-esp32-server/internal/mcp"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
	"github.com/merlex/xiaozhi-esp32-server/internal/mqttudp"
	"github.com/merlex/xiaozhi-esp32-server/internal/notify"
	"github.com/merlex/xiaozhi-esp32-server/internal/observability"
	"github.com/merlex/xiaozhi-esp32-server/internal/ota"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
	"github.com/merlex/xiaozhi-esp32-server/internal/server"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
	"github.com/merlex/xiaozhi-esp32-server/internal/settings"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools/builtin"
	"github.com/merlex/xiaozhi-esp32-server/internal/tts"
	"github.com/merlex/xiaozhi-esp32-server/internal/vision"
)

const Version = "0.1.0"

// App is the running server application.
type App struct {
	configPath      string
	logger          *slog.Logger
	levelVar        *slog.LevelVar
	prov            *xruntime.Provider
	metrics         *metrics.Metrics
	sessions        *sessionreg.Registry
	devices         *device.Registry
	history         *dialog.Store
	obs             *observability.Collector
	notifyStore     *notify.Store
	notifySem       chan struct{}
	visionTokens    *vision.TokenManager
	devmediaStore   *devmedia.Store
	otaMgr          *ota.Manager
	httpSrv         *server.HTTP
	wsSrv           *server.WS
	mqttSvc         *mqttudp.Service
	startupSnapshot map[string]any

	cfgMu  sync.Mutex
	loaded *settings.Loaded
}

func buildStartupSnapshot(cfg *config.Config, settingsPath string) map[string]any {
	return map[string]any{
		"server.http_listen":           cfg.Server.HTTPListen,
		"server.ws_listen":             cfg.Server.WSListen,
		"admin.enabled":                cfg.AdminEnabled(),
		"admin.settings_file":          settingsPath,
		"chat.history_dir":             cfg.Chat.HistoryDir,
		"chat.registry_file":           cfg.Chat.RegistryFile,
		"mqttudp.enabled":              cfg.MQTTUDP.Enabled,
		"observability.enabled":        cfg.Observability.Enabled,
		"observability.dir":            cfg.Observability.Dir,
		"observability.retention_days": cfg.Observability.RetentionDays,
		"observability.max_bytes":      cfg.Observability.MaxBytes,
		"ota.storage_dir":              cfg.OTA.StorageDir,
	}
}

// New loads config + overlay and builds the application (without starting listeners).
func New(configPath string) (*App, error) {
	loaded, err := settings.Load(configPath)
	if err != nil {
		return nil, err
	}
	cfg := loaded.Cfg
	logger, lv := logging.New(cfg.Log.Level, cfg.Log.Format)
	m := metrics.New()
	sessions := sessionreg.New()
	devices := device.NewRegistry(cfg.Chat.RegistryFile)
	history := dialog.NewStore(cfg.Chat.HistoryDir)
	obs := observability.New(cfg.Observability)
	visionTokens, err := vision.NewTokenManager()
	if err != nil {
		obs.Close(context.Background())
		return nil, err
	}
	a := &App{
		configPath:    configPath,
		logger:        logger,
		levelVar:      lv,
		metrics:       m,
		sessions:      sessions,
		devices:       devices,
		history:       history,
		obs:           obs,
		visionTokens:  visionTokens,
		devmediaStore: devmedia.NewStore(devmedia.DefaultLimits),
		loaded:        loaded,
	}
	otaMgr, err := ota.NewManager(cfg.OTA.StorageDir, func() config.OTAConfig {
		if a.prov == nil {
			return cfg.OTA
		}
		if d := a.prov.Get(); d != nil && d.Cfg != nil {
			return d.Cfg.OTA
		}
		return cfg.OTA
	})
	if err != nil {
		obs.Close(context.Background())
		return nil, err
	}
	a.otaMgr = otaMgr
	deps, err := xruntime.Build(
		cfg, logger, history, devices, sessions, m,
		xruntime.WithRevision(loaded.Revision),
		xruntime.WithObservability(obs),
		xruntime.WithToolProviders(builtin.NewProvider(cfg)),
		xruntime.WithVisionTokens(visionTokens),
		xruntime.WithOTA(otaMgr),
		xruntime.WithHTTPAddr(a.HTTPAddr),
	)
	if err != nil {
		obs.Close(context.Background())
		return nil, err
	}
	prov := xruntime.NewProvider(deps)
	notifyStore := notify.NewStore(func() notify.Limits {
		c := prov.Get().Cfg.Notify
		return notify.Limits{
			TTL:      c.TTL.D(),
			MaxClips: c.MaxClips,
			MaxBytes: c.MaxBytes,
		}
	})
	a.prov = prov
	a.notifyStore = notifyStore
	a.notifySem = make(chan struct{}, maxNotifyConcurrency)
	a.startupSnapshot = buildStartupSnapshot(cfg, loaded.SettingsPath)
	if cfg.MQTTUDP.Enabled {
		a.mqttSvc = mqttudp.New(prov, logger)
	}
	var adminH *admin.Handler
	if cfg.AdminEnabled() {
		adminH = admin.New(cfg.Admin.Token, a, logger)
	}
	a.httpSrv = server.NewHTTP(prov, adminH, notifyStore, a.devmediaStore, logger)
	a.wsSrv = server.NewWS(prov, logger)
	return a, nil
}

// Run starts listeners and blocks until ctx is cancelled, then shuts down.
func (a *App) Run(ctx context.Context) error {
	cfg := a.prov.Get().Cfg
	if a.mqttSvc != nil {
		if err := a.mqttSvc.Start(ctx); err != nil {
			return err
		}
	}
	if err := a.wsSrv.Start(); err != nil {
		a.shutdown()
		return err
	}
	if err := a.httpSrv.Start(); err != nil {
		a.shutdown()
		return err
	}
	a.logger.Info("xiaozhi-go started", "version", Version,
		"http", a.httpSrv.Addr(), "ws", a.wsSrv.Addr(),
		"mqttudp", cfg.MQTTUDP.Enabled, "admin", cfg.AdminEnabled())
	<-ctx.Done()
	a.shutdown()
	return nil
}

func (a *App) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = a.httpSrv.Shutdown(ctx)
	_ = a.wsSrv.Shutdown(ctx)
	if a.mqttSvc != nil {
		a.mqttSvc.Close()
	}
	a.prov.Close()
	a.devices.Flush()
	a.obs.Close(ctx)
}

// HTTPAddr returns the bound HTTP address (after Run/Start).
func (a *App) HTTPAddr() string {
	if a == nil || a.httpSrv == nil {
		return ""
	}
	return a.httpSrv.Addr()
}

// WSAddr returns the bound WS address.
func (a *App) WSAddr() string {
	if a == nil || a.wsSrv == nil {
		return ""
	}
	return a.wsSrv.Addr()
}

// Reload re-reads the base config + overlay and atomically swaps providers/config for new sessions.
func (a *App) Reload() error {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	loaded, err := settings.Load(a.configPath)
	if err != nil {
		return err
	}
	cfg := loaded.Cfg
	deps, err := xruntime.Prepare(
		cfg, a.logger, a.history, a.devices, a.sessions, a.metrics,
		xruntime.WithRevision(loaded.Revision),
		xruntime.WithObservability(a.obs),
		xruntime.WithToolProviders(builtin.NewProvider(cfg)),
		xruntime.WithVisionTokens(a.visionTokens),
		xruntime.WithOTA(a.otaMgr),
		xruntime.WithHTTPAddr(a.HTTPAddr),
	)
	if err != nil {
		return err
	}
	a.prov.Swap(deps)
	a.loaded = loaded
	deps.ActivateAsync()
	a.levelVar.Set(logging.ParseLevel(cfg.Log.Level))
	a.obs.RecordConfigChange(loaded.Revision, "reload", nil)
	a.logger.Info("config reloaded", "revision", loaded.Revision, "providers", cfg.ASR.Provider+"/"+cfg.LLM.Provider+"/"+cfg.TTS.Provider)
	return nil
}

// --- admin.Backend implementation ---

func (a *App) Status() map[string]any {
	snap := a.metrics.Snapshot()
	snap["version"] = Version
	deps := a.prov.Get()
	cfg := deps.Cfg
	snap["config_revision"] = deps.Revision
	snap["mqttudp_enabled"] = cfg.MQTTUDP.Enabled
	snap["asr_provider"] = cfg.ASR.Provider
	snap["llm_provider"] = cfg.LLM.Provider
	snap["tts_provider"] = cfg.TTS.Provider
	active := a.sessions.List()
	onlineSet := map[string]struct{}{}
	for _, s := range active {
		onlineSet[s.DeviceID] = struct{}{}
	}
	snap["online_devices"] = len(onlineSet)
	mqttSet := map[string]bool{}
	if a.mqttSvc != nil {
		for ms := range a.mqttSvc.ConnectedMacSafes() {
			mqttSet[sessionreg.NormalizeDeviceID(ms)] = true
		}
	}
	snap["mqtt_connected_devices"] = len(mqttSet)
	snap["known_devices"] = len(a.devices.List())
	snap["dropped_events"] = a.obs.DroppedEvents()
	snap["dropped_aggregates"] = a.obs.DroppedAggregates()
	snap["ota_activation_enabled"] = cfg.OTA.Activation.Enabled
	snap["ota_activation_mode"] = cfg.OTA.Activation.Mode
	if a.otaMgr != nil {
		pending, activated, fwCount, assetCount := a.otaMgr.Counts()
		snap["ota_pending_activations"] = pending
		snap["ota_activated_devices"] = activated
		snap["ota_firmware_count"] = fwCount
		snap["ota_assets_count"] = assetCount
	}
	return snap
}

type deviceSummary struct {
	device.Info
	Online           bool              `json:"online"`
	MQTTConnected    bool              `json:"mqtt_connected"`
	ActiveSessions   int               `json:"active_sessions"`
	ActivationStatus string            `json:"activation_status,omitempty"`
	OTATarget        *ota.DeviceTarget `json:"ota_target,omitempty"`
}

func (a *App) Devices() any {
	cfg := a.prov.Get().Cfg
	devs := a.devices.List()
	sessByDev := map[string]int{}
	for _, s := range a.sessions.List() {
		sessByDev[sessionreg.NormalizeDeviceID(s.DeviceID)]++
	}
	mqttSet := map[string]bool{}
	if a.mqttSvc != nil {
		for ms := range a.mqttSvc.ConnectedMacSafes() {
			mqttSet[sessionreg.NormalizeDeviceID(ms)] = true
		}
	}
	out := make([]deviceSummary, 0, len(devs))
	seen := make(map[string]bool, len(devs))
	for _, d := range devs {
		norm := sessionreg.NormalizeDeviceID(d.DeviceID)
		seen[norm] = true
		n := sessByDev[norm]
		mqttConn := mqttSet[norm]
		sum := deviceSummary{
			Info:           d,
			Online:         n > 0,
			MQTTConnected:  mqttConn,
			ActiveSessions: n,
		}
		if a.otaMgr != nil {
			sum.ActivationStatus = a.otaMgr.ActivationStatus(d.DeviceID, cfg.Server.Auth)
			if tgt, ok := a.otaMgr.DeviceTargetFor(d.DeviceID); ok {
				sum.OTATarget = tgt
			}
		}
		out = append(out, sum)
	}
	for ms := range mqttSet {
		norm := sessionreg.NormalizeDeviceID(ms)
		if seen[norm] {
			continue
		}
		sum := deviceSummary{
			Info:          device.Info{DeviceID: ms},
			Online:        sessByDev[norm] > 0,
			MQTTConnected: true,
		}
		if a.otaMgr != nil {
			sum.ActivationStatus = a.otaMgr.ActivationStatus(ms, cfg.Server.Auth)
			if tgt, ok := a.otaMgr.DeviceTargetFor(ms); ok {
				sum.OTATarget = tgt
			}
		}
		out = append(out, sum)
	}
	return out
}

func (a *App) DeviceDetail(deviceID string) (any, bool) {
	cfg := a.prov.Get().Cfg
	info, ok := a.devices.Get(deviceID)
	active := a.sessions.ByDevice(deviceID)
	mqttConn := a.hasMQTTClient(deviceID)
	if !ok && len(active) == 0 && !mqttConn {
		return nil, false
	}
	if !ok {
		info = device.Info{DeviceID: deviceID}
	}
	res := map[string]any{
		"device":          info,
		"online":          len(active) > 0,
		"mqtt_connected":  mqttConn,
		"active_sessions": active,
	}
	if a.otaMgr != nil {
		res["activation_status"] = a.otaMgr.ActivationStatus(deviceID, cfg.Server.Auth)
		if tgt, ok := a.otaMgr.DeviceTargetFor(deviceID); ok {
			res["ota_target"] = tgt
		}
	}
	return res, true
}

func (a *App) Sessions() any { return a.sessions.List() }

func (a *App) DisconnectSession(sid string) bool { return a.sessions.Disconnect(sid) }

func (a *App) DisconnectAllSessions() int { return a.sessions.DisconnectAll() }

func (a *App) MaskedConfig() any { return a.prov.Get().Cfg.Masked() }

func (a *App) TestProviders(ctx context.Context) map[string]any {
	cfg := a.prov.Get().Cfg
	res := map[string]any{}

	test := func(name string, fn func() error) {
		start := time.Now()
		err := fn()
		entry := map[string]any{"ok": err == nil, "latency_ms": float64(time.Since(start).Microseconds()) / 1000}
		if err != nil {
			entry["error"] = err.Error()
		}
		res[name] = entry
	}

	test("llm", func() error {
		ch, err := llm.New(cfg.LLM)
		if err != nil {
			return err
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		_, err = ch.Stream(cctx, []llm.Message{{Role: "user", Content: "ping"}}, nil, nil)
		return err
	})
	test("tts", func() error {
		syn, err := tts.New(cfg.TTS, tts.WithMetrics(a.metrics))
		if err != nil {
			return err
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		r, err := syn.Synthesize(cctx, "ping")
		if err != nil {
			return err
		}
		if len(r.PCM) == 0 {
			return context.DeadlineExceeded
		}
		return nil
	})
	test("asr", func() error {
		rec, err := asr.New(cfg.ASR)
		if err != nil {
			return err
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		_, err = rec.Transcribe(cctx, make([]int16, 8000), 16000)
		return err
	})
	return res
}

func (a *App) MCPServers() any {
	deps, release := a.prov.Acquire()
	defer release()
	if deps == nil || deps.MCP == nil {
		return []mcp.ServerStatus{}
	}
	st := deps.MCP.Statuses()
	if st == nil {
		return []mcp.ServerStatus{}
	}
	return st
}

func (a *App) MCPTools(ctx context.Context) any {
	deps, release := a.prov.Acquire()
	defer release()
	if deps == nil || deps.Tools == nil {
		return []map[string]any{}
	}
	defs := deps.Tools.Tools(ctx)
	out := make([]map[string]any, 0, len(defs))
	for _, d := range defs {
		out = append(out, map[string]any{
			"name":         d.Name,
			"original":     d.Original,
			"provider":     d.Provider,
			"description":  d.Description,
			"confirm":      d.Confirm,
			"session_only": d.SessionOnly,
			"parameters":   d.Parameters,
		})
	}
	return out
}

func (a *App) TestMCPTool(ctx context.Context, name string, args json.RawMessage, confirm bool) (any, int) {
	deps, release := a.prov.Acquire()
	defer release()
	if deps == nil || deps.Tools == nil {
		return map[string]any{"ok": false, "error": "tool registry unavailable"}, http.StatusNotFound
	}
	def, ok := deps.Tools.Lookup(ctx, name)
	if !ok {
		return map[string]any{"ok": false, "error": "tool not found or disallowed"}, http.StatusNotFound
	}
	if def.SessionOnly || def.Provider == "device" {
		return map[string]any{"ok": false, "error": "tool requires an active device session"}, http.StatusConflict
	}
	if def.Confirm && !confirm {
		return map[string]any{"ok": false, "error": "confirmation required; pass confirm: true"}, http.StatusConflict
	}
	res, err := deps.Tools.Call(ctx, tools.CallContext{Admin: true, ConfirmApproved: confirm}, name, args)
	out := map[string]any{
		"ok":       err == nil && !res.IsError,
		"content":  res.Content,
		"is_error": res.IsError,
	}
	if err != nil {
		out["error"] = err.Error()
	}
	return out, http.StatusOK
}
