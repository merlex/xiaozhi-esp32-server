package settings

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/netguard"
)

var mcpNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func removeEquivalentHeaderKeys(m map[string]*string, canonical string) {
	for ek := range m {
		if http.CanonicalHeaderKey(strings.TrimSpace(ek)) == canonical {
			delete(m, ek)
		}
	}
}

func validateHTTPURLString(raw string) error {
	_, err := netguard.ParseURL(raw)
	return err
}

func normalizeStringList(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func normalizeStationAliases(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		a := strings.TrimSpace(raw)
		if a == "" {
			continue
		}
		la := strings.ToLower(a)
		if _, dup := seen[la]; dup {
			continue
		}
		seen[la] = struct{}{}
		out = append(out, a)
	}
	return out
}

func containsString(list []string, target string) bool {
	return indexOfString(list, target) >= 0
}

func indexOfString(list []string, target string) int {
	for i, v := range list {
		if v == target {
			return i
		}
	}
	return -1
}

func indexOfStation(stations []config.RadioStationConfig, id string) int {
	for i := range stations {
		if strings.TrimSpace(stations[i].ID) == id {
			return i
		}
	}
	return -1
}

func validateSecretPatch(field string, sp *SecretPatch, fe *FieldErrors) (action string, val string, ok bool) {
	if sp == nil {
		return "keep", "", true
	}
	action = strings.ToLower(strings.TrimSpace(sp.Action))
	if action == "" {
		action = "keep"
	}
	switch action {
	case "keep":
		return "keep", "", true
	case "delete":
		return "delete", "", true
	case "set":
		if sp.Value == "" {
			fe.add(field, "value must not be empty when action is \"set\"")
			return "", "", false
		}
		if strings.TrimSpace(sp.Value) == "***" {
			fe.add(field, "masked placeholder \"***\" cannot be saved as a secret value")
			return "", "", false
		}
		return "set", sp.Value, true
	default:
		fe.add(field, fmt.Sprintf("unsupported secret action %q (expected keep, set, or delete)", sp.Action))
		return "", "", false
	}
}

func pruneEmptyOverlay(ov *Overlay) {
	if ov == nil {
		return
	}
	if ov.MCP != nil {
		if ov.MCP.Device != nil && ov.MCP.Device.Enabled == nil && ov.MCP.Device.Timeout == nil {
			ov.MCP.Device = nil
		}
		if len(ov.MCP.Servers) == 0 {
			ov.MCP.Servers = nil
		}
		if ov.MCP.Enabled == nil && ov.MCP.MaxRounds == nil && ov.MCP.ToolTimeout == nil &&
			ov.MCP.ConfirmTimeout == nil && ov.MCP.ResultMaxBytes == nil &&
			ov.MCP.AllowedTools == nil && ov.MCP.ConfirmTools == nil &&
			ov.MCP.Device == nil && ov.MCP.Servers == nil {
			ov.MCP = nil
		}
	}
	if ov.Tools != nil {
		if ov.Tools.Weather != nil && ov.Tools.Weather.DefaultCity == nil {
			ov.Tools.Weather = nil
		}
		if ov.Tools.News != nil && ov.Tools.News.Feeds == nil && ov.Tools.News.MaxItems == nil {
			ov.Tools.News = nil
		}
		if ov.Tools.Search != nil && ov.Tools.Search.Provider == nil && ov.Tools.Search.APIKey == nil &&
			ov.Tools.Search.FolderID == nil && ov.Tools.Search.BaseURL == nil {
			ov.Tools.Search = nil
		}
		if ov.Tools.Weather == nil && ov.Tools.News == nil && ov.Tools.Search == nil {
			ov.Tools = nil
		}
	}
	if ov.Media != nil {
		if ov.Media.Enabled == nil && ov.Media.MaxMinutes == nil && ov.Media.StreamTimeout == nil &&
			ov.Media.RadioBrowserEnabled == nil && ov.Media.Stations == nil {
			ov.Media = nil
		}
	}
}

func ensureMCP(ov *Overlay) *MCPOverlay {
	if ov.MCP == nil {
		ov.MCP = &MCPOverlay{}
	}
	return ov.MCP
}

func ensureTools(ov *Overlay) *ToolsOverlay {
	if ov.Tools == nil {
		ov.Tools = &ToolsOverlay{}
	}
	return ov.Tools
}

func ensureMedia(ov *Overlay) *MediaOverlay {
	if ov.Media == nil {
		ov.Media = &MediaOverlay{}
	}
	return ov.Media
}

// ApplyPatch applies a PatchRequest onto loaded state without mutating loaded or writing disk.
// It returns the candidate Overlay, the merged+env+validated Config, changed field keys,
// structured FieldErrors (if any), and any fatal/conflict error.
func ApplyPatch(loaded *Loaded, patch PatchRequest) (*Overlay, *config.Config, []string, *FieldErrors, error) {
	ov := cloneOverlay(loaded.Overlay)
	ov.Version = CurrentOverlayVersion
	fe := &FieldErrors{}
	changed := []string{}
	record := func(f string) {
		for _, existing := range changed {
			if existing == f {
				return
			}
		}
		changed = append(changed, f)
	}

	// 1. Handle explicit resets to base YAML first.
	for _, rawField := range patch.ResetFields {
		f := strings.TrimSpace(rawField)
		if f == "" {
			continue
		}
		if loaded.EnvLocked[f] {
			fe.add(f, "field is overridden by an environment variable and cannot be reset via panel")
			continue
		}
		switch f {
		case "mcp.enabled":
			if ov.MCP != nil {
				ov.MCP.Enabled = nil
			}
		case "mcp.max_rounds":
			if ov.MCP != nil {
				ov.MCP.MaxRounds = nil
			}
		case "mcp.tool_timeout":
			if ov.MCP != nil {
				ov.MCP.ToolTimeout = nil
			}
		case "mcp.confirm_timeout":
			if ov.MCP != nil {
				ov.MCP.ConfirmTimeout = nil
			}
		case "mcp.result_max_bytes":
			if ov.MCP != nil {
				ov.MCP.ResultMaxBytes = nil
			}
		case "mcp.allowed_tools":
			if ov.MCP != nil {
				ov.MCP.AllowedTools = nil
			}
		case "mcp.confirm_tools":
			if ov.MCP != nil {
				ov.MCP.ConfirmTools = nil
			}
		case "mcp.device.enabled":
			if ov.MCP != nil && ov.MCP.Device != nil {
				ov.MCP.Device.Enabled = nil
			}
		case "mcp.device.timeout":
			if ov.MCP != nil && ov.MCP.Device != nil {
				ov.MCP.Device.Timeout = nil
			}
		case "tools.weather.default_city":
			if ov.Tools != nil && ov.Tools.Weather != nil {
				ov.Tools.Weather.DefaultCity = nil
			}
		case "tools.news.feeds":
			if ov.Tools != nil && ov.Tools.News != nil {
				ov.Tools.News.Feeds = nil
			}
		case "tools.news.max_items":
			if ov.Tools != nil && ov.Tools.News != nil {
				ov.Tools.News.MaxItems = nil
			}
		case "tools.search.provider":
			if ov.Tools != nil && ov.Tools.Search != nil {
				ov.Tools.Search.Provider = nil
			}
		case "tools.search.api_key":
			if ov.Tools != nil && ov.Tools.Search != nil {
				ov.Tools.Search.APIKey = nil
			}
		case "tools.search.folder_id":
			if ov.Tools != nil && ov.Tools.Search != nil {
				ov.Tools.Search.FolderID = nil
			}
		case "tools.search.base_url":
			if ov.Tools != nil && ov.Tools.Search != nil {
				ov.Tools.Search.BaseURL = nil
			}
		case "media.enabled":
			if ov.Media != nil {
				ov.Media.Enabled = nil
			}
		case "media.max_minutes":
			if ov.Media != nil {
				ov.Media.MaxMinutes = nil
			}
		case "media.stream_timeout":
			if ov.Media != nil {
				ov.Media.StreamTimeout = nil
			}
		case "media.radio_browser_enabled":
			if ov.Media != nil {
				ov.Media.RadioBrowserEnabled = nil
			}
		case "media.stations":
			if ov.Media != nil {
				ov.Media.Stations = nil
			}
		default:
			if strings.HasPrefix(f, "mcp.servers.") {
				srvName := strings.TrimPrefix(f, "mcp.servers.")
				if ov.MCP != nil && ov.MCP.Servers != nil {
					delete(ov.MCP.Servers, srvName)
				}
			} else {
				fe.add("reset_fields", fmt.Sprintf("field %q is not editable or resettable", f))
				continue
			}
		}
		record(f)
	}

	// 2. Apply MCP patches.
	if patch.MCP != nil {
		mp := patch.MCP
		m := ensureMCP(ov)
		if mp.Enabled != nil {
			v := *mp.Enabled
			m.Enabled = &v
			record("mcp.enabled")
		}
		if mp.MaxRounds != nil {
			if *mp.MaxRounds < 1 || *mp.MaxRounds > 32 {
				fe.add("mcp.max_rounds", "must be between 1 and 32")
			} else {
				v := *mp.MaxRounds
				m.MaxRounds = &v
				record("mcp.max_rounds")
			}
		}
		if mp.ToolTimeout != nil {
			if mp.ToolTimeout.D() <= 0 {
				fe.add("mcp.tool_timeout", "must be greater than 0")
			} else {
				v := *mp.ToolTimeout
				m.ToolTimeout = &v
				record("mcp.tool_timeout")
			}
		}
		if mp.ConfirmTimeout != nil {
			if mp.ConfirmTimeout.D() <= 0 {
				fe.add("mcp.confirm_timeout", "must be greater than 0")
			} else {
				v := *mp.ConfirmTimeout
				m.ConfirmTimeout = &v
				record("mcp.confirm_timeout")
			}
		}
		if mp.ResultMaxBytes != nil {
			if *mp.ResultMaxBytes < 64 || *mp.ResultMaxBytes > 1024*1024 {
				fe.add("mcp.result_max_bytes", "must be between 64 and 1048576")
			} else {
				v := *mp.ResultMaxBytes
				m.ResultMaxBytes = &v
				record("mcp.result_max_bytes")
			}
		}
		if mp.AllowedTools != nil {
			v := normalizeStringList(*mp.AllowedTools)
			m.AllowedTools = &v
			record("mcp.allowed_tools")
		}
		if mp.ConfirmTools != nil {
			v := normalizeStringList(*mp.ConfirmTools)
			m.ConfirmTools = &v
			record("mcp.confirm_tools")
		}
		if mp.Device != nil {
			if m.Device == nil {
				m.Device = &MCPDeviceOverlay{}
			}
			if mp.Device.Enabled != nil {
				v := *mp.Device.Enabled
				m.Device.Enabled = &v
				record("mcp.device.enabled")
			}
			if mp.Device.Timeout != nil {
				if mp.Device.Timeout.D() <= 0 {
					fe.add("mcp.device.timeout", "must be greater than 0")
				} else {
					v := *mp.Device.Timeout
					m.Device.Timeout = &v
					record("mcp.device.timeout")
				}
			}
		}

		// MCP server operations keyed by immutable unique name (Q3: HTTP only).
		if len(mp.Servers) > 0 {
			if m.Servers == nil {
				m.Servers = map[string]*MCPServerOverlay{}
			}
			baseByName := make(map[string]config.MCPServerConfig, len(loaded.BaseCfg.MCP.Servers))
			for _, bs := range loaded.BaseCfg.MCP.Servers {
				baseByName[strings.TrimSpace(bs.Name)] = bs
			}

			for i, sp := range mp.Servers {
				name := strings.TrimSpace(sp.Name)
				prefix := fmt.Sprintf("mcp.servers[%d]", i)
				if name == "" || !mcpNameRe.MatchString(name) {
					fe.add(prefix+".name", "must match ^[a-zA-Z0-9_-]{1,64}$")
					continue
				}
				prefix = "mcp.servers." + name
				op := strings.ToLower(strings.TrimSpace(sp.Op))
				reqTr := strings.ToLower(strings.TrimSpace(sp.Transport))
				if reqTr != "" && reqTr != "http" {
					fe.add(prefix+".transport", "only http MCP servers can be managed via panel (stdio is read-only)")
					continue
				}
				baseSrv, inBase := baseByName[name]
				baseTr := strings.ToLower(strings.TrimSpace(baseSrv.Transport))
				existingOv, inOv := m.Servers[name]

				if inBase && baseTr == "stdio" {
					fe.add(prefix, "stdio MCP server is read-only and controlled by base YAML")
					continue
				}

				switch op {
				case "create":
					if inBase {
						fe.add(prefix+".name", "MCP server with this name already exists in base YAML")
						continue
					}
					if inOv && existingOv != nil && existingOv.Action == "create" {
						fe.add(prefix+".name", "MCP server with this name already exists")
						continue
					}
					if sp.URL == nil || strings.TrimSpace(*sp.URL) == "" {
						fe.add(prefix+".url", "url is required for HTTP MCP server")
						continue
					}
					u := strings.TrimSpace(*sp.URL)
					if err := validateHTTPURLString(u); err != nil {
						fe.add(prefix+".url", err.Error())
						continue
					}
					en := true
					if sp.Enabled != nil {
						en = *sp.Enabled
					}
					so := &MCPServerOverlay{
						Action:    "create",
						Transport: "http",
						Enabled:   &en,
						URL:       &u,
					}
					if len(sp.Headers) > 0 {
						so.Headers = map[string]*string{}
						seenHdr := make(map[string]struct{}, len(sp.Headers))
						for hk, hp := range sp.Headers {
							hkey := strings.TrimSpace(hk)
							if hkey == "" {
								fe.add(prefix+".headers", "header name must not be empty")
								continue
							}
							ck := http.CanonicalHeaderKey(hkey)
							if _, dup := seenHdr[ck]; dup {
								fe.add(prefix+".headers."+ck, "duplicate header name (case-insensitive)")
								continue
							}
							seenHdr[ck] = struct{}{}
							act, val, ok := validateSecretPatch(prefix+".headers."+ck, &hp, fe)
							if !ok {
								continue
							}
							if act == "set" {
								v := val
								so.Headers[ck] = &v
							}
						}
					}
					if sp.ConfirmTools != nil {
						ct := normalizeStringList(*sp.ConfirmTools)
						so.ConfirmTools = &ct
					}
					m.Servers[name] = so
					record(prefix)

				case "patch":
					if !inBase && (!inOv || existingOv == nil || existingOv.Action != "create") {
						fe.add(prefix+".name", "MCP server not found")
						continue
					}
					if inOv && existingOv != nil && existingOv.Action == "delete" {
						fe.add(prefix+".name", "MCP server is deleted")
						continue
					}
					var so *MCPServerOverlay
					if inOv && existingOv != nil {
						so = existingOv
					} else {
						so = &MCPServerOverlay{
							Action:        "patch",
							BaseTransport: baseTr,
						}
						m.Servers[name] = so
					}
					if sp.Enabled != nil {
						v := *sp.Enabled
						so.Enabled = &v
					}
					if sp.URL != nil {
						u := strings.TrimSpace(*sp.URL)
						if err := validateHTTPURLString(u); err != nil {
							fe.add(prefix+".url", err.Error())
							continue
						}
						so.URL = &u
					}
					if len(sp.Headers) > 0 {
						if so.Headers == nil {
							so.Headers = map[string]*string{}
						}
						seenHdr := make(map[string]struct{}, len(sp.Headers))
						for hk, hp := range sp.Headers {
							hkey := strings.TrimSpace(hk)
							if hkey == "" {
								fe.add(prefix+".headers", "header name must not be empty")
								continue
							}
							ck := http.CanonicalHeaderKey(hkey)
							if _, dup := seenHdr[ck]; dup {
								fe.add(prefix+".headers."+ck, "duplicate header name (case-insensitive)")
								continue
							}
							seenHdr[ck] = struct{}{}
							act, val, ok := validateSecretPatch(prefix+".headers."+ck, &hp, fe)
							if !ok {
								continue
							}
							switch act {
							case "set":
								removeEquivalentHeaderKeys(so.Headers, ck)
								v := val
								so.Headers[ck] = &v
							case "delete":
								removeEquivalentHeaderKeys(so.Headers, ck)
								if so.Action != "create" {
									so.Headers[ck] = nil
								}
							}
						}
					}
					if sp.ConfirmTools != nil {
						ct := normalizeStringList(*sp.ConfirmTools)
						so.ConfirmTools = &ct
					}
					record(prefix)

				case "delete":
					if inOv && existingOv != nil && existingOv.Action == "create" {
						delete(m.Servers, name)
						record(prefix)
					} else if inBase {
						m.Servers[name] = &MCPServerOverlay{
							Action:        "delete",
							BaseTransport: baseTr,
						}
						record(prefix)
					} else {
						fe.add(prefix+".name", "MCP server not found")
					}

				default:
					fe.add(prefix+".op", fmt.Sprintf("unsupported op %q (expected create, patch, or delete)", sp.Op))
				}
			}
		}
	}

	// 3. Apply Tools patches.
	if patch.Tools != nil {
		tp := patch.Tools
		t := ensureTools(ov)
		if tp.Weather != nil && tp.Weather.DefaultCity != nil {
			if t.Weather == nil {
				t.Weather = &WeatherOverlay{}
			}
			v := strings.TrimSpace(*tp.Weather.DefaultCity)
			t.Weather.DefaultCity = &v
			record("tools.weather.default_city")
		}
		if tp.News != nil {
			if t.News == nil {
				t.News = &NewsOverlay{}
			}
			var feedsCandidate []string
			if tp.News.Feeds != nil {
				cleaned := make([]string, 0, len(*tp.News.Feeds))
				seen := map[string]struct{}{}
				for i, raw := range *tp.News.Feeds {
					u := strings.TrimSpace(raw)
					if u == "" {
						fe.add(fmt.Sprintf("tools.news.feeds[%d]", i), "feed URL must not be empty")
						continue
					}
					if err := validateHTTPURLString(u); err != nil {
						fe.add(fmt.Sprintf("tools.news.feeds[%d]", i), err.Error())
						continue
					}
					if _, dup := seen[u]; dup {
						fe.add(fmt.Sprintf("tools.news.feeds[%d]", i), "duplicate feed URL")
						continue
					}
					seen[u] = struct{}{}
					cleaned = append(cleaned, u)
				}
				feedsCandidate = cleaned
				t.News.Feeds = &cleaned
				record("tools.news.feeds")
			}
			if len(tp.News.FeedOps) > 0 {
				if tp.News.Feeds == nil {
					if t.News.Feeds != nil {
						feedsCandidate = cloneStringSlice(*t.News.Feeds)
					} else {
						feedsCandidate = normalizeStringList(loaded.BaseCfg.Tools.News.Feeds)
					}
				}
				opsOK := true
				for i, op := range tp.News.FeedOps {
					prefix := fmt.Sprintf("tools.news.feed_ops[%d]", i)
					action := strings.ToLower(strings.TrimSpace(op.Op))
					u := strings.TrimSpace(op.URL)
					if err := validateHTTPURLString(u); err != nil {
						fe.add(prefix+".url", err.Error())
						opsOK = false
						continue
					}
					switch action {
					case "add":
						if containsString(feedsCandidate, u) {
							fe.add(prefix+".url", "feed URL already exists")
							opsOK = false
							continue
						}
						feedsCandidate = append(feedsCandidate, u)
					case "remove":
						idx := indexOfString(feedsCandidate, u)
						if idx < 0 {
							fe.add(prefix+".url", "feed URL not found")
							opsOK = false
							continue
						}
						feedsCandidate = append(feedsCandidate[:idx], feedsCandidate[idx+1:]...)
					default:
						fe.add(prefix+".op", fmt.Sprintf("unsupported op %q (expected add or remove)", op.Op))
						opsOK = false
					}
				}
				if opsOK {
					if feedsCandidate == nil {
						feedsCandidate = []string{}
					}
					t.News.Feeds = &feedsCandidate
					record("tools.news.feeds")
				}
			}
			if tp.News.MaxItems != nil {
				if *tp.News.MaxItems < 1 || *tp.News.MaxItems > 50 {
					fe.add("tools.news.max_items", "must be between 1 and 50")
				} else {
					v := *tp.News.MaxItems
					t.News.MaxItems = &v
					record("tools.news.max_items")
				}
			}
		}
		if tp.Search != nil {
			if t.Search == nil {
				t.Search = &SearchOverlay{}
			}
			if tp.Search.Provider != nil {
				v := strings.ToLower(strings.TrimSpace(*tp.Search.Provider))
				switch v {
				case "", "tavily", "yandex":
					t.Search.Provider = &v
					record("tools.search.provider")
				default:
					fe.add("tools.search.provider", "must be \"\", \"tavily\", or \"yandex\"")
				}
			}
			if tp.Search.APIKey != nil {
				act, val, ok := validateSecretPatch("tools.search.api_key", tp.Search.APIKey, fe)
				if ok && act != "keep" {
					if loaded.EnvLocked["tools.search.api_key"] {
						fe.add("tools.search.api_key", "field is overridden by XIAOZHI_TOOLS_SEARCH_API_KEY")
					} else {
						if act == "set" {
							v := val
							t.Search.APIKey = &v
						} else {
							empty := ""
							t.Search.APIKey = &empty
						}
						record("tools.search.api_key")
					}
				}
			}
			if tp.Search.FolderID != nil {
				if loaded.EnvLocked["tools.search.folder_id"] {
					fe.add("tools.search.folder_id", "field is overridden by XIAOZHI_TOOLS_SEARCH_FOLDER_ID")
				} else {
					v := strings.TrimSpace(*tp.Search.FolderID)
					t.Search.FolderID = &v
					record("tools.search.folder_id")
				}
			}
			if tp.Search.BaseURL != nil {
				v := strings.TrimSpace(*tp.Search.BaseURL)
				if v != "" {
					if err := validateHTTPURLString(v); err != nil {
						fe.add("tools.search.base_url", err.Error())
					} else {
						t.Search.BaseURL = &v
						record("tools.search.base_url")
					}
				} else {
					t.Search.BaseURL = &v
					record("tools.search.base_url")
				}
			}
		}
	}

	// 4. Apply Media patches.
	if patch.Media != nil {
		mp := patch.Media
		md := ensureMedia(ov)
		if mp.Enabled != nil {
			v := *mp.Enabled
			md.Enabled = &v
			record("media.enabled")
		}
		if mp.MaxMinutes != nil {
			if *mp.MaxMinutes < 0 || *mp.MaxMinutes > 1440 {
				fe.add("media.max_minutes", "must be between 0 and 1440")
			} else {
				v := *mp.MaxMinutes
				md.MaxMinutes = &v
				record("media.max_minutes")
			}
		}
		if mp.StreamTimeout != nil {
			if mp.StreamTimeout.D() < 0 {
				fe.add("media.stream_timeout", "must be non-negative")
			} else {
				v := *mp.StreamTimeout
				md.StreamTimeout = &v
				record("media.stream_timeout")
			}
		}
		if mp.RadioBrowserEnabled != nil {
			v := *mp.RadioBrowserEnabled
			md.RadioBrowserEnabled = &v
			record("media.radio_browser_enabled")
		}
		if mp.Stations != nil {
			cleaned := make([]config.RadioStationConfig, 0, len(*mp.Stations))
			seen := map[string]struct{}{}
			for i, st := range *mp.Stations {
				st.ID = strings.TrimSpace(st.ID)
				st.Name = strings.TrimSpace(st.Name)
				st.URL = strings.TrimSpace(st.URL)
				st.Aliases = normalizeStationAliases(st.Aliases)
				if !mcpNameRe.MatchString(st.ID) {
					fe.add(fmt.Sprintf("media.stations[%d].id", i), "must match ^[a-zA-Z0-9_-]{1,64}$")
					continue
				}
				if _, dup := seen[st.ID]; dup {
					fe.add(fmt.Sprintf("media.stations[%d].id", i), "duplicate station id")
					continue
				}
				seen[st.ID] = struct{}{}
				if st.Name == "" {
					fe.add(fmt.Sprintf("media.stations[%d].name", i), "station name is required")
					continue
				}
				if err := validateHTTPURLString(st.URL); err != nil {
					fe.add(fmt.Sprintf("media.stations[%d].url", i), err.Error())
					continue
				}
				cleaned = append(cleaned, st)
			}
			md.Stations = &cleaned
			record("media.stations")
		}
		if len(mp.StationOps) > 0 {
			var stationsCandidate []config.RadioStationConfig
			if mp.Stations != nil {
				stationsCandidate = cloneStations(*md.Stations)
			} else if md.Stations != nil {
				stationsCandidate = cloneStations(*md.Stations)
			} else {
				stationsCandidate = cloneStations(loaded.BaseCfg.Media.Stations)
			}
			opsOK := true
			for i, op := range mp.StationOps {
				prefix := fmt.Sprintf("media.station_ops[%d]", i)
				id := strings.TrimSpace(op.ID)
				if !mcpNameRe.MatchString(id) {
					fe.add(prefix+".id", "must match ^[a-zA-Z0-9_-]{1,64}$")
					opsOK = false
					continue
				}
				action := strings.ToLower(strings.TrimSpace(op.Op))
				idx := indexOfStation(stationsCandidate, id)
				switch action {
				case "create":
					if idx >= 0 {
						fe.add(prefix+".id", "station id already exists")
						opsOK = false
						continue
					}
					if op.Name == nil || strings.TrimSpace(*op.Name) == "" {
						fe.add(prefix+".name", "station name is required")
						opsOK = false
						continue
					}
					if op.URL == nil {
						fe.add(prefix+".url", "station URL is required")
						opsOK = false
						continue
					}
					u := strings.TrimSpace(*op.URL)
					if err := validateHTTPURLString(u); err != nil {
						fe.add(prefix+".url", err.Error())
						opsOK = false
						continue
					}
					st := config.RadioStationConfig{
						ID:      id,
						Name:    strings.TrimSpace(*op.Name),
						URL:     u,
						Enabled: true,
					}
					if op.Enabled != nil {
						st.Enabled = *op.Enabled
					}
					if op.Aliases != nil {
						st.Aliases = normalizeStationAliases(*op.Aliases)
					}
					stationsCandidate = append(stationsCandidate, st)
				case "update":
					if idx < 0 {
						fe.add(prefix+".id", "station not found")
						opsOK = false
						continue
					}
					st := stationsCandidate[idx]
					if op.Name != nil {
						name := strings.TrimSpace(*op.Name)
						if name == "" {
							fe.add(prefix+".name", "station name is required")
							opsOK = false
							continue
						}
						st.Name = name
					}
					if op.URL != nil {
						u := strings.TrimSpace(*op.URL)
						if err := validateHTTPURLString(u); err != nil {
							fe.add(prefix+".url", err.Error())
							opsOK = false
							continue
						}
						st.URL = u
					}
					if op.Aliases != nil {
						st.Aliases = normalizeStationAliases(*op.Aliases)
					}
					if op.Enabled != nil {
						st.Enabled = *op.Enabled
					}
					stationsCandidate[idx] = st
				case "delete":
					if idx < 0 {
						fe.add(prefix+".id", "station not found")
						opsOK = false
						continue
					}
					stationsCandidate = append(stationsCandidate[:idx], stationsCandidate[idx+1:]...)
				default:
					fe.add(prefix+".op", fmt.Sprintf("unsupported op %q (expected create, update, or delete)", op.Op))
					opsOK = false
				}
			}
			if opsOK {
				if stationsCandidate == nil {
					stationsCandidate = []config.RadioStationConfig{}
				}
				md.Stations = &stationsCandidate
				record("media.stations")
			}
		}
	}

	if fe.hasAny() {
		return nil, nil, nil, fe, fe
	}

	pruneEmptyOverlay(ov)

	mergedCfg, _, _, err := mergeOverlay(loaded.BaseCfg, ov)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	config.ApplyEnv(mergedCfg)
	if err := mergedCfg.Validate(); err != nil {
		fe.add("config", err.Error())
		return nil, nil, nil, fe, fe
	}
	return ov, mergedCfg, changed, nil, nil
}
