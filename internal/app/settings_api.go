package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/merlex/xiaozhi-esp32-server/internal/admin"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/mcp"
	"github.com/merlex/xiaozhi-esp32-server/internal/netguard"
	"github.com/merlex/xiaozhi-esp32-server/internal/observability"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
	"github.com/merlex/xiaozhi-esp32-server/internal/settings"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools/builtin"
)

func sameOriginURL(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil || ua.Host == "" || ub.Host == "" {
		return false
	}
	sa, sb := strings.ToLower(ua.Scheme), strings.ToLower(ub.Scheme)
	if sa != sb || (sa != "http" && sa != "https") {
		return false
	}
	if !strings.EqualFold(ua.Hostname(), ub.Hostname()) {
		return false
	}
	normPort := func(scheme, port string) string {
		if port != "" {
			return port
		}
		if scheme == "https" {
			return "443"
		}
		return "80"
	}
	return normPort(sa, ua.Port()) == normPort(sb, ub.Port())
}

func effectiveSearchEndpoint(sc config.SearchToolConfig) string {
	if bu := strings.TrimSpace(sc.BaseURL); bu != "" {
		return bu
	}
	switch strings.ToLower(strings.TrimSpace(sc.Provider)) {
	case "tavily":
		return "https://api.tavily.com"
	case "yandex":
		return "https://searchapi.api.cloud.yandex.net/v2/web/search"
	default:
		return ""
	}
}

func decodeStrictJSON(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

// GetSettings returns the secret-free settings view with provenance and revision.
func (a *App) GetSettings() any {
	a.cfgMu.Lock()
	loaded := a.loaded
	a.cfgMu.Unlock()
	return settings.BuildView(loaded, a.startupSnapshot)
}

// ValidateSettings validates a candidate PatchRequest locally without persistence or network calls.
func (a *App) ValidateSettings(_ context.Context, body []byte) (any, int) {
	var req settings.PatchRequest
	if err := decodeStrictJSON(body, &req); err != nil {
		return map[string]any{"ok": false, "error": "invalid json: " + err.Error()}, http.StatusBadRequest
	}
	a.cfgMu.Lock()
	loaded := a.loaded
	a.cfgMu.Unlock()

	_, _, changed, fe, err := settings.ApplyPatch(loaded, req)
	if fe != nil {
		return map[string]any{"ok": false, "error": fe.Error(), "field_errors": fe.Fields}, http.StatusBadRequest
	}
	if err != nil {
		var conflict *settings.OverlayConflictError
		if errors.As(err, &conflict) {
			return map[string]any{"ok": false, "error": err.Error()}, http.StatusConflict
		}
		return map[string]any{"ok": false, "error": "validation failed"}, http.StatusBadRequest
	}
	return map[string]any{"ok": true, "changed_fields": changed}, http.StatusOK
}

// PatchSettings executes validate -> prepare (local, no MCP start) -> persist -> publish -> activate async.
func (a *App) PatchSettings(_ context.Context, body []byte) (any, int) {
	var req settings.PatchRequest
	if err := decodeStrictJSON(body, &req); err != nil {
		return map[string]any{"ok": false, "error": "invalid json: " + err.Error()}, http.StatusBadRequest
	}

	if strings.TrimSpace(req.ExpectedRevision) == "" {
		return map[string]any{
			"ok":           false,
			"error":        "expected_revision is required",
			"field_errors": map[string]string{"expected_revision": "expected_revision is required"},
		}, http.StatusBadRequest
	}

	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()

	currentLoaded, err := settings.Load(a.configPath)
	if err != nil {
		var conflict *settings.OverlayConflictError
		if errors.As(err, &conflict) {
			return map[string]any{"ok": false, "error": err.Error(), "current_revision": a.loaded.Revision}, http.StatusConflict
		}
		a.logger.Error("settings disk reload before patch failed", "err", err)
		return map[string]any{"ok": false, "error": "failed to load current configuration from disk"}, http.StatusInternalServerError
	}

	if req.ExpectedRevision != currentLoaded.Revision || req.ExpectedRevision != a.loaded.Revision {
		return map[string]any{
			"ok":               false,
			"error":            "settings or base YAML were modified concurrently; reload and review your changes",
			"current_revision": currentLoaded.Revision,
		}, http.StatusConflict
	}

	ov, mergedCfg, changed, fe, err := settings.ApplyPatch(currentLoaded, req)
	if fe != nil {
		return map[string]any{"ok": false, "error": fe.Error(), "field_errors": fe.Fields}, http.StatusBadRequest
	}
	if err != nil {
		var conflict *settings.OverlayConflictError
		if errors.As(err, &conflict) {
			return map[string]any{"ok": false, "error": err.Error(), "current_revision": a.loaded.Revision}, http.StatusConflict
		}
		return map[string]any{"ok": false, "error": "settings update failed"}, http.StatusBadRequest
	}

	// Prepare strictly locally (no MCP subprocess or HTTP connect before persist succeeds).
	deps, err := xruntime.Prepare(
		mergedCfg, a.logger, a.history, a.devices, a.sessions, a.metrics,
		xruntime.WithObservability(a.obs),
		xruntime.WithToolProviders(builtin.NewProvider(mergedCfg)),
		xruntime.WithVisionTokens(a.visionTokens),
		xruntime.WithOTA(a.otaMgr),
		xruntime.WithHTTPAddr(a.HTTPAddr),
	)
	if err != nil {
		a.logger.Warn("settings prepare failed", "err", err)
		return map[string]any{"ok": false, "error": "failed to prepare runtime dependencies"}, http.StatusBadRequest
	}

	// Persist overlay atomically (tmp + fsync + rename).
	ovRaw, err := settings.WriteOverlayBytes(currentLoaded.SettingsPath, ov)
	if err != nil {
		deps.Close()
		a.logger.Error("settings persist failed", "err", err)
		return map[string]any{"ok": false, "error": "failed to persist settings overlay"}, http.StatusInternalServerError
	}

	// Publish the exact prepared snapshot instead of re-reading base YAML from disk,
	// so API revision/settings and runtime deps can never diverge on concurrent edits.
	published := settings.BuildLoadedFrom(currentLoaded, ov, ovRaw, mergedCfg)
	deps.Revision = published.Revision
	a.prov.Swap(deps)
	a.loaded = published
	deps.ActivateAsync()
	a.obs.RecordConfigChange(published.Revision, "admin_patch", changed)
	a.logger.Info("settings updated via admin", "revision", published.Revision, "fields", changed)

	return map[string]any{
		"ok":             true,
		"revision":       published.Revision,
		"changed_fields": changed,
		"applicability":  "new_sessions",
		"settings":       settings.BuildView(published, a.startupSnapshot),
	}, http.StatusOK
}

type settingTestRequest struct {
	Type      string                          `json:"type"`      // news | radio | weather | search | mcp
	Name      string                          `json:"name"`      // optional existing MCP server name for secret keep
	Transport string                          `json:"transport"` // for mcp: must be http
	URL       string                          `json:"url"`
	City      string                          `json:"city"`
	Query     string                          `json:"query"`
	Provider  *string                         `json:"provider"`
	FolderID  *string                         `json:"folder_id"`
	BaseURL   *string                         `json:"base_url"`
	APIKey    *settings.SecretPatch           `json:"api_key"`
	Headers   map[string]settings.SecretPatch `json:"headers"`
}

// TestSetting diagnoses saved or unsaved draft settings without persisting or returning secrets.
func (a *App) TestSetting(ctx context.Context, body []byte) (any, int) {
	var req settingTestRequest
	if err := decodeStrictJSON(body, &req); err != nil {
		return map[string]any{"ok": false, "error": "invalid json: " + err.Error()}, http.StatusBadRequest
	}
	deps, release := a.prov.Acquire()
	defer release()
	cfg := deps.Cfg

	switch strings.ToLower(strings.TrimSpace(req.Type)) {
	case "news":
		return builtin.DiagnoseNewsFeed(ctx, req.URL, nil), http.StatusOK
	case "radio":
		return builtin.DiagnoseRadioStation(ctx, req.URL, cfg.Media.StreamTimeout.D(), cfg.Media.AllowPrivateStreams), http.StatusOK
	case "weather":
		return builtin.DiagnoseWeather(ctx, cfg, req.City), http.StatusOK
	case "search":
		stored := cfg.Tools.Search
		sc := stored
		if req.Provider != nil {
			sc.Provider = strings.ToLower(strings.TrimSpace(*req.Provider))
		}
		if req.BaseURL != nil {
			sc.BaseURL = strings.TrimSpace(*req.BaseURL)
		} else if req.Provider != nil && sc.Provider != strings.ToLower(strings.TrimSpace(stored.Provider)) {
			sc.BaseURL = ""
		}
		if req.FolderID != nil {
			sc.FolderID = strings.TrimSpace(*req.FolderID)
		}
		keyAction := "keep"
		if req.APIKey != nil {
			act := strings.ToLower(strings.TrimSpace(req.APIKey.Action))
			if act != "" {
				keyAction = act
			}
		}
		switch keyAction {
		case "keep":
			if stored.APIKey != "" {
				sameProv := strings.EqualFold(strings.TrimSpace(sc.Provider), strings.TrimSpace(stored.Provider))
				sameOrig := sameOriginURL(effectiveSearchEndpoint(stored), effectiveSearchEndpoint(sc))
				if !sameProv || !sameOrig {
					return map[string]any{
						"ok":    false,
						"error": "cannot reuse stored api_key for a different search provider or endpoint origin; provide a new api_key via action \"set\"",
					}, http.StatusBadRequest
				}
			}
		case "delete":
			sc.APIKey = ""
		case "set":
			if req.APIKey == nil || req.APIKey.Value == "" || strings.TrimSpace(req.APIKey.Value) == "***" {
				return map[string]any{"ok": false, "error": "invalid api_key draft value"}, http.StatusBadRequest
			}
			sc.APIKey = req.APIKey.Value
		default:
			return map[string]any{"ok": false, "error": "invalid api_key action"}, http.StatusBadRequest
		}
		return builtin.DiagnoseSearch(ctx, sc, req.Query), http.StatusOK
	case "mcp":
		tr := strings.ToLower(strings.TrimSpace(req.Transport))
		if tr == "" {
			tr = "http"
		}
		if tr != "http" {
			return map[string]any{"ok": false, "error": "only http MCP endpoints can be tested via panel"}, http.StatusBadRequest
		}
		rawURL := strings.TrimSpace(req.URL)
		var storedSrv *config.MCPServerConfig
		if name := strings.TrimSpace(req.Name); name != "" {
			for i := range cfg.MCP.Servers {
				s := &cfg.MCP.Servers[i]
				if s.Name == name && s.Transport == "http" {
					storedSrv = s
					break
				}
			}
		}
		if rawURL == "" && storedSrv != nil {
			rawURL = storedSrv.URL
		}
		sameOrig := storedSrv != nil && sameOriginURL(storedSrv.URL, rawURL)
		storedHeaders := map[string]string{}
		if storedSrv != nil {
			for k, v := range storedSrv.Headers {
				tk := strings.TrimSpace(k)
				if tk == "" {
					continue
				}
				storedHeaders[http.CanonicalHeaderKey(tk)] = v
			}
		}
		reqHeaders := make(map[string]settings.SecretPatch, len(req.Headers))
		for hk, hp := range req.Headers {
			tk := strings.TrimSpace(hk)
			if tk == "" {
				return map[string]any{"ok": false, "error": "header name must not be empty"}, http.StatusBadRequest
			}
			ck := http.CanonicalHeaderKey(tk)
			if _, dup := reqHeaders[ck]; dup {
				return map[string]any{"ok": false, "error": "duplicate header name (case-insensitive)"}, http.StatusBadRequest
			}
			reqHeaders[ck] = hp
		}
		headers := map[string]string{}
		if len(storedHeaders) > 0 {
			if sameOrig {
				for k, v := range storedHeaders {
					headers[k] = v
				}
			} else {
				for k := range storedHeaders {
					hp, provided := reqHeaders[k]
					act := ""
					if provided {
						act = strings.ToLower(strings.TrimSpace(hp.Action))
					}
					if act != "set" && act != "delete" {
						return map[string]any{
							"ok":    false,
							"error": "cannot reuse stored MCP headers for a different endpoint origin; replace or delete stored headers explicitly",
						}, http.StatusBadRequest
					}
				}
			}
		}
		for key, hp := range reqHeaders {
			act := strings.ToLower(strings.TrimSpace(hp.Action))
			switch act {
			case "", "keep":
				if storedSrv != nil && !sameOrig {
					if _, isStored := storedHeaders[key]; isStored {
						return map[string]any{
							"ok":    false,
							"error": "cannot reuse stored MCP headers for a different endpoint origin; replace or delete stored headers explicitly",
						}, http.StatusBadRequest
					}
				}
			case "delete":
				delete(headers, key)
			case "set":
				if hp.Value == "" || strings.TrimSpace(hp.Value) == "***" {
					return map[string]any{"ok": false, "error": "invalid header draft value"}, http.StatusBadRequest
				}
				headers[key] = hp.Value
			default:
				return map[string]any{"ok": false, "error": "invalid header action"}, http.StatusBadRequest
			}
		}
		policy := netguard.Policy{
			AllowPrivate:        cfg.MCP.AllowPrivateEndpoints,
			AllowedPrivateHosts: append([]string(nil), cfg.MCP.AllowedPrivateHosts...),
			DialTimeout:         cfg.MCP.ToolTimeout.D(),
			ClientTimeout:       cfg.MCP.ToolTimeout.D(),
			MaxRedirects:        3,
		}
		return mcp.ProbeHTTP(ctx, rawURL, headers, policy, cfg.MCP.ToolTimeout.D()), http.StatusOK
	default:
		return map[string]any{"ok": false, "error": "unsupported test type (expected news, radio, weather, search, or mcp)"}, http.StatusBadRequest
	}
}

func (a *App) Events(ctx context.Context, q admin.EventQuery) (any, int) {
	return a.obs.QueryEventsContext(ctx, observability.EventFilter{
		From:      q.From,
		To:        q.To,
		DeviceID:  q.DeviceID,
		SessionID: q.SessionID,
		Level:     q.Level,
		Kind:      q.Kind,
		Limit:     q.Limit,
		Cursor:    q.Cursor,
	}), http.StatusOK
}

func (a *App) Statistics(ctx context.Context, q admin.StatsQuery) (any, int) {
	return a.obs.QueryStatisticsContext(ctx, observability.StatsFilter{
		From:     q.From,
		To:       q.To,
		DeviceID: q.DeviceID,
	}), http.StatusOK
}
