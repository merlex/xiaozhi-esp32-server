package settings

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

func canonicalizeStringHeaders(server string, in map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(in))
	for k, v := range in {
		tk := strings.TrimSpace(k)
		if tk == "" {
			return nil, &OverlayConflictError{Server: server, Reason: "empty MCP header name"}
		}
		ck := http.CanonicalHeaderKey(tk)
		if _, dup := out[ck]; dup {
			return nil, &OverlayConflictError{Server: server, Reason: fmt.Sprintf("duplicate MCP header name %q (case-insensitive)", ck)}
		}
		out[ck] = v
	}
	return out, nil
}

func canonicalizeOverlayHeaders(server string, in map[string]*string) (map[string]*string, error) {
	out := make(map[string]*string, len(in))
	for k, vp := range in {
		tk := strings.TrimSpace(k)
		if tk == "" {
			return nil, &OverlayConflictError{Server: server, Reason: "empty MCP header name"}
		}
		ck := http.CanonicalHeaderKey(tk)
		if _, dup := out[ck]; dup {
			return nil, &OverlayConflictError{Server: server, Reason: fmt.Sprintf("duplicate MCP header name %q (case-insensitive)", ck)}
		}
		out[ck] = vp
	}
	return out, nil
}

func cloneStringSlice(s []string) []string {
	if s == nil {
		return nil
	}
	cp := make([]string, len(s))
	copy(cp, s)
	return cp
}

func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	cp := make(map[string]string, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

func cloneStations(s []config.RadioStationConfig) []config.RadioStationConfig {
	if s == nil {
		return nil
	}
	cp := make([]config.RadioStationConfig, len(s))
	for i, st := range s {
		cp[i] = st
		cp[i].Aliases = cloneStringSlice(st.Aliases)
	}
	return cp
}

func cloneConfig(src *config.Config) *config.Config {
	cp := *src
	cp.Server.Auth.AllowedDevices = cloneStringSlice(src.Server.Auth.AllowedDevices)
	cp.LLM.OpenAI.ExtraHeaders = cloneStringMap(src.LLM.OpenAI.ExtraHeaders)
	cp.MCP.AllowedTools = cloneStringSlice(src.MCP.AllowedTools)
	cp.MCP.ConfirmTools = cloneStringSlice(src.MCP.ConfirmTools)
	cp.MCP.AllowedPrivateHosts = cloneStringSlice(src.MCP.AllowedPrivateHosts)
	cp.MCP.Servers = make([]config.MCPServerConfig, len(src.MCP.Servers))
	for i, srv := range src.MCP.Servers {
		s := srv
		s.Args = cloneStringSlice(srv.Args)
		s.Env = cloneStringMap(srv.Env)
		s.Headers = cloneStringMap(srv.Headers)
		s.ConfirmTools = cloneStringSlice(srv.ConfirmTools)
		cp.MCP.Servers[i] = s
	}
	cp.Tools.News.Feeds = cloneStringSlice(src.Tools.News.Feeds)
	cp.Tools.Search.AllowedPrivateHosts = cloneStringSlice(src.Tools.Search.AllowedPrivateHosts)
	cp.Media.Stations = cloneStations(src.Media.Stations)
	return &cp
}

func cloneOverlay(src *Overlay) *Overlay {
	if src == nil {
		return &Overlay{Version: CurrentOverlayVersion}
	}
	out := &Overlay{Version: src.Version}
	if out.Version == 0 {
		out.Version = CurrentOverlayVersion
	}
	if src.MCP != nil {
		m := &MCPOverlay{}
		if src.MCP.Enabled != nil {
			v := *src.MCP.Enabled
			m.Enabled = &v
		}
		if src.MCP.MaxRounds != nil {
			v := *src.MCP.MaxRounds
			m.MaxRounds = &v
		}
		if src.MCP.ToolTimeout != nil {
			v := *src.MCP.ToolTimeout
			m.ToolTimeout = &v
		}
		if src.MCP.ConfirmTimeout != nil {
			v := *src.MCP.ConfirmTimeout
			m.ConfirmTimeout = &v
		}
		if src.MCP.ResultMaxBytes != nil {
			v := *src.MCP.ResultMaxBytes
			m.ResultMaxBytes = &v
		}
		if src.MCP.AllowedTools != nil {
			v := cloneStringSlice(*src.MCP.AllowedTools)
			m.AllowedTools = &v
		}
		if src.MCP.ConfirmTools != nil {
			v := cloneStringSlice(*src.MCP.ConfirmTools)
			m.ConfirmTools = &v
		}
		if src.MCP.Device != nil {
			d := &MCPDeviceOverlay{}
			if src.MCP.Device.Enabled != nil {
				v := *src.MCP.Device.Enabled
				d.Enabled = &v
			}
			if src.MCP.Device.Timeout != nil {
				v := *src.MCP.Device.Timeout
				d.Timeout = &v
			}
			m.Device = d
		}
		if len(src.MCP.Servers) > 0 {
			m.Servers = make(map[string]*MCPServerOverlay, len(src.MCP.Servers))
			for name, so := range src.MCP.Servers {
				if so == nil {
					continue
				}
				c := &MCPServerOverlay{
					Action:        so.Action,
					BaseTransport: so.BaseTransport,
					Transport:     so.Transport,
				}
				if so.Enabled != nil {
					v := *so.Enabled
					c.Enabled = &v
				}
				if so.URL != nil {
					v := *so.URL
					c.URL = &v
				}
				if so.Headers != nil {
					c.Headers = make(map[string]*string, len(so.Headers))
					for k, vp := range so.Headers {
						if vp == nil {
							c.Headers[k] = nil
						} else {
							val := *vp
							c.Headers[k] = &val
						}
					}
				}
				if so.ConfirmTools != nil {
					v := cloneStringSlice(*so.ConfirmTools)
					c.ConfirmTools = &v
				}
				m.Servers[name] = c
			}
		}
		out.MCP = m
	}
	if src.Tools != nil {
		t := &ToolsOverlay{}
		if src.Tools.Weather != nil {
			w := &WeatherOverlay{}
			if src.Tools.Weather.DefaultCity != nil {
				v := *src.Tools.Weather.DefaultCity
				w.DefaultCity = &v
			}
			t.Weather = w
		}
		if src.Tools.News != nil {
			n := &NewsOverlay{}
			if src.Tools.News.Feeds != nil {
				v := cloneStringSlice(*src.Tools.News.Feeds)
				n.Feeds = &v
			}
			if src.Tools.News.MaxItems != nil {
				v := *src.Tools.News.MaxItems
				n.MaxItems = &v
			}
			t.News = n
		}
		if src.Tools.Search != nil {
			s := &SearchOverlay{}
			if src.Tools.Search.Provider != nil {
				v := *src.Tools.Search.Provider
				s.Provider = &v
			}
			if src.Tools.Search.APIKey != nil {
				v := *src.Tools.Search.APIKey
				s.APIKey = &v
			}
			if src.Tools.Search.FolderID != nil {
				v := *src.Tools.Search.FolderID
				s.FolderID = &v
			}
			if src.Tools.Search.BaseURL != nil {
				v := *src.Tools.Search.BaseURL
				s.BaseURL = &v
			}
			t.Search = s
		}
		out.Tools = t
	}
	if src.Media != nil {
		md := &MediaOverlay{}
		if src.Media.Enabled != nil {
			v := *src.Media.Enabled
			md.Enabled = &v
		}
		if src.Media.MaxMinutes != nil {
			v := *src.Media.MaxMinutes
			md.MaxMinutes = &v
		}
		if src.Media.StreamTimeout != nil {
			v := *src.Media.StreamTimeout
			md.StreamTimeout = &v
		}
		if src.Media.RadioBrowserEnabled != nil {
			v := *src.Media.RadioBrowserEnabled
			md.RadioBrowserEnabled = &v
		}
		if src.Media.Stations != nil {
			v := cloneStations(*src.Media.Stations)
			md.Stations = &v
		}
		out.Media = md
	}
	return out
}

// mergeOverlay merges ov onto a clone of baseCfg, enforcing Q3 and overlay conflict rules.
// Returns merged config, map of server name -> source ("yaml"|"overlay"), and map of overlay-set field keys.
func mergeOverlay(baseCfg *config.Config, ov *Overlay) (*config.Config, map[string]string, map[string]bool, error) {
	cfg := cloneConfig(baseCfg)
	overlaid := map[string]bool{}
	serverSources := make(map[string]string, len(cfg.MCP.Servers))

	baseByName := make(map[string]config.MCPServerConfig, len(cfg.MCP.Servers))
	for _, s := range cfg.MCP.Servers {
		name := strings.TrimSpace(s.Name)
		baseByName[name] = s
		serverSources[name] = "yaml"
	}

	if ov == nil {
		return cfg, serverSources, overlaid, nil
	}
	if ov.Version != 0 && ov.Version != CurrentOverlayVersion {
		return nil, nil, nil, fmt.Errorf("unsupported overlay version %d", ov.Version)
	}

	if ov.MCP != nil {
		m := ov.MCP
		if m.Enabled != nil {
			cfg.MCP.Enabled = *m.Enabled
			overlaid["mcp.enabled"] = true
		}
		if m.MaxRounds != nil {
			cfg.MCP.MaxRounds = *m.MaxRounds
			overlaid["mcp.max_rounds"] = true
		}
		if m.ToolTimeout != nil {
			cfg.MCP.ToolTimeout = *m.ToolTimeout
			overlaid["mcp.tool_timeout"] = true
		}
		if m.ConfirmTimeout != nil {
			cfg.MCP.ConfirmTimeout = *m.ConfirmTimeout
			overlaid["mcp.confirm_timeout"] = true
		}
		if m.ResultMaxBytes != nil {
			cfg.MCP.ResultMaxBytes = *m.ResultMaxBytes
			overlaid["mcp.result_max_bytes"] = true
		}
		if m.AllowedTools != nil {
			cfg.MCP.AllowedTools = cloneStringSlice(*m.AllowedTools)
			overlaid["mcp.allowed_tools"] = true
		}
		if m.ConfirmTools != nil {
			cfg.MCP.ConfirmTools = cloneStringSlice(*m.ConfirmTools)
			overlaid["mcp.confirm_tools"] = true
		}
		if m.Device != nil {
			if m.Device.Enabled != nil {
				cfg.MCP.Device.Enabled = *m.Device.Enabled
				overlaid["mcp.device.enabled"] = true
			}
			if m.Device.Timeout != nil {
				cfg.MCP.Device.Timeout = *m.Device.Timeout
				overlaid["mcp.device.timeout"] = true
			}
		}

		if len(m.Servers) > 0 {
			// Deterministic ordering for error reporting and resulting slice.
			names := make([]string, 0, len(m.Servers))
			for n := range m.Servers {
				names = append(names, n)
			}
			sort.Strings(names)

			deleted := map[string]bool{}
			patched := map[string]*MCPServerOverlay{}
			var created []config.MCPServerConfig

			for _, name := range names {
				so := m.Servers[name]
				if so == nil {
					continue
				}
				trimmed := strings.TrimSpace(name)
				if trimmed == "" {
					return nil, nil, nil, &OverlayConflictError{Server: name, Reason: "empty server name"}
				}
				action := strings.ToLower(strings.TrimSpace(so.Action))
				baseSrv, inBase := baseByName[trimmed]
				baseTransport := strings.ToLower(strings.TrimSpace(baseSrv.Transport))
				if tr := strings.ToLower(strings.TrimSpace(so.Transport)); tr != "" && tr != "http" {
					return nil, nil, nil, &OverlayConflictError{Server: trimmed, Reason: "stdio transport cannot be managed via overlay"}
				}

				switch action {
				case "create":
					if inBase {
						return nil, nil, nil, &OverlayConflictError{Server: trimmed, Reason: "server already exists in base YAML"}
					}
					tr := strings.ToLower(strings.TrimSpace(so.Transport))
					if tr == "" {
						tr = "http"
					}
					if tr != "http" {
						return nil, nil, nil, &OverlayConflictError{Server: trimmed, Reason: "only http MCP servers can be created via admin"}
					}
					srv := config.MCPServerConfig{
						Name:      trimmed,
						Transport: "http",
					}
					if so.Enabled != nil {
						srv.Enabled = *so.Enabled
					}
					if so.URL != nil {
						srv.URL = strings.TrimSpace(*so.URL)
					}
					if len(so.Headers) > 0 {
						canon, err := canonicalizeOverlayHeaders(trimmed, so.Headers)
						if err != nil {
							return nil, nil, nil, err
						}
						srv.Headers = map[string]string{}
						for k, vp := range canon {
							if vp != nil && *vp != "" {
								srv.Headers[k] = *vp
							}
						}
					}
					if so.ConfirmTools != nil {
						srv.ConfirmTools = cloneStringSlice(*so.ConfirmTools)
					}
					created = append(created, srv)
					serverSources[trimmed] = "overlay"
					overlaid["mcp.servers."+trimmed] = true

				case "patch":
					if !inBase {
						return nil, nil, nil, &OverlayConflictError{Server: trimmed, Reason: "base YAML server was deleted or renamed"}
					}
					if baseTransport == "stdio" {
						return nil, nil, nil, &OverlayConflictError{Server: trimmed, Reason: "stdio server is read-only and controlled by base YAML"}
					}
					if so.BaseTransport != "" && strings.ToLower(strings.TrimSpace(so.BaseTransport)) != baseTransport {
						return nil, nil, nil, &OverlayConflictError{Server: trimmed, Reason: fmt.Sprintf("base YAML transport changed from %q to %q", so.BaseTransport, baseTransport)}
					}
					patched[trimmed] = so
					serverSources[trimmed] = "overlay"
					overlaid["mcp.servers."+trimmed] = true

				case "delete":
					if !inBase {
						return nil, nil, nil, &OverlayConflictError{Server: trimmed, Reason: "base YAML server was already deleted or renamed"}
					}
					if baseTransport == "stdio" {
						return nil, nil, nil, &OverlayConflictError{Server: trimmed, Reason: "stdio server cannot be deleted via overlay"}
					}
					if so.BaseTransport != "" && strings.ToLower(strings.TrimSpace(so.BaseTransport)) != baseTransport {
						return nil, nil, nil, &OverlayConflictError{Server: trimmed, Reason: fmt.Sprintf("base YAML transport changed from %q to %q", so.BaseTransport, baseTransport)}
					}
					deleted[trimmed] = true
					delete(serverSources, trimmed)
					overlaid["mcp.servers."+trimmed] = true

				default:
					return nil, nil, nil, &OverlayConflictError{Server: trimmed, Reason: fmt.Sprintf("unknown action %q", so.Action)}
				}
			}

			merged := make([]config.MCPServerConfig, 0, len(cfg.MCP.Servers)+len(created))
			for _, srv := range cfg.MCP.Servers {
				name := strings.TrimSpace(srv.Name)
				if deleted[name] {
					continue
				}
				if so, ok := patched[name]; ok {
					if so.Enabled != nil {
						srv.Enabled = *so.Enabled
					}
					if so.URL != nil {
						srv.URL = strings.TrimSpace(*so.URL)
					}
					if so.Headers != nil {
						canonBase, err := canonicalizeStringHeaders(name, srv.Headers)
						if err != nil {
							return nil, nil, nil, err
						}
						canonOv, err := canonicalizeOverlayHeaders(name, so.Headers)
						if err != nil {
							return nil, nil, nil, err
						}
						srv.Headers = canonBase
						for k, vp := range canonOv {
							if vp == nil {
								delete(srv.Headers, k)
							} else {
								srv.Headers[k] = *vp
							}
						}
					}
					if so.ConfirmTools != nil {
						srv.ConfirmTools = cloneStringSlice(*so.ConfirmTools)
					}
				}
				merged = append(merged, srv)
			}
			merged = append(merged, created...)
			cfg.MCP.Servers = merged
		}
	}

	if ov.Tools != nil {
		t := ov.Tools
		if t.Weather != nil && t.Weather.DefaultCity != nil {
			cfg.Tools.Weather.DefaultCity = *t.Weather.DefaultCity
			overlaid["tools.weather.default_city"] = true
		}
		if t.News != nil {
			if t.News.Feeds != nil {
				cfg.Tools.News.Feeds = cloneStringSlice(*t.News.Feeds)
				overlaid["tools.news.feeds"] = true
			}
			if t.News.MaxItems != nil {
				cfg.Tools.News.MaxItems = *t.News.MaxItems
				overlaid["tools.news.max_items"] = true
			}
		}
		if t.Search != nil {
			if t.Search.Provider != nil {
				cfg.Tools.Search.Provider = *t.Search.Provider
				overlaid["tools.search.provider"] = true
			}
			if t.Search.APIKey != nil {
				cfg.Tools.Search.APIKey = *t.Search.APIKey
				overlaid["tools.search.api_key"] = true
			}
			if t.Search.FolderID != nil {
				cfg.Tools.Search.FolderID = *t.Search.FolderID
				overlaid["tools.search.folder_id"] = true
			}
			if t.Search.BaseURL != nil {
				cfg.Tools.Search.BaseURL = *t.Search.BaseURL
				overlaid["tools.search.base_url"] = true
			}
		}
	}

	if ov.Media != nil {
		md := ov.Media
		if md.Enabled != nil {
			cfg.Media.Enabled = *md.Enabled
			overlaid["media.enabled"] = true
		}
		if md.MaxMinutes != nil {
			cfg.Media.MaxMinutes = *md.MaxMinutes
			overlaid["media.max_minutes"] = true
		}
		if md.StreamTimeout != nil {
			cfg.Media.StreamTimeout = *md.StreamTimeout
			overlaid["media.stream_timeout"] = true
		}
		if md.RadioBrowserEnabled != nil {
			cfg.Media.RadioBrowserEnabled = *md.RadioBrowserEnabled
			overlaid["media.radio_browser_enabled"] = true
		}
		if md.Stations != nil {
			cfg.Media.Stations = cloneStations(*md.Stations)
			overlaid["media.stations"] = true
		}
	}

	return cfg, serverSources, overlaid, nil
}
