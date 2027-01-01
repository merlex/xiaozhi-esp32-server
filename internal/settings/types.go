// Package settings manages the versioned admin settings overlay, provenance,
// revisions, Q1/Q3 validation, and atomic persistence separate from the base YAML.
package settings

import (
	"fmt"
	"strings"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

const CurrentOverlayVersion = 1

// Overlay stores admin-managed overrides persisted to admin.settings_file.
// Only Q1-whitelisted sections (mcp, tools, media) are represented.
type Overlay struct {
	Version int           `yaml:"version"`
	MCP     *MCPOverlay   `yaml:"mcp,omitempty"`
	Tools   *ToolsOverlay `yaml:"tools,omitempty"`
	Media   *MediaOverlay `yaml:"media,omitempty"`
}

// MCPOverlay holds partial overrides for config.MCPConfig.
// Security flags (allow_private_endpoints, allowed_private_hosts) are intentionally excluded.
type MCPOverlay struct {
	Enabled        *bool                        `yaml:"enabled,omitempty"`
	MaxRounds      *int                         `yaml:"max_rounds,omitempty"`
	ToolTimeout    *config.Duration             `yaml:"tool_timeout,omitempty"`
	ConfirmTimeout *config.Duration             `yaml:"confirm_timeout,omitempty"`
	ResultMaxBytes *int                         `yaml:"result_max_bytes,omitempty"`
	AllowedTools   *[]string                    `yaml:"allowed_tools,omitempty"`
	ConfirmTools   *[]string                    `yaml:"confirm_tools,omitempty"`
	Device         *MCPDeviceOverlay            `yaml:"device,omitempty"`
	Servers        map[string]*MCPServerOverlay `yaml:"servers,omitempty"`
}

type MCPDeviceOverlay struct {
	Enabled *bool            `yaml:"enabled,omitempty"`
	Timeout *config.Duration `yaml:"timeout,omitempty"`
}

// MCPServerOverlay stores create/patch/delete overrides keyed by immutable server name.
// Per Q3, only HTTP servers may appear in overlay.
type MCPServerOverlay struct {
	Action        string             `yaml:"action"` // create | patch | delete
	BaseTransport string             `yaml:"base_transport,omitempty"`
	Transport     string             `yaml:"transport,omitempty"` // always "http" for create
	Enabled       *bool              `yaml:"enabled,omitempty"`
	URL           *string            `yaml:"url,omitempty"`
	Headers       map[string]*string `yaml:"headers,omitempty"` // non-nil=set, nil=delete
	ConfirmTools  *[]string          `yaml:"confirm_tools,omitempty"`
}

type ToolsOverlay struct {
	Weather *WeatherOverlay `yaml:"weather,omitempty"`
	News    *NewsOverlay    `yaml:"news,omitempty"`
	Search  *SearchOverlay  `yaml:"search,omitempty"`
}

type WeatherOverlay struct {
	DefaultCity *string `yaml:"default_city,omitempty"`
}

type NewsOverlay struct {
	Feeds    *[]string `yaml:"feeds,omitempty"`
	MaxItems *int      `yaml:"max_items,omitempty"`
}

// SearchOverlay excludes allow_private_endpoints / allowed_private_hosts (base YAML only).
type SearchOverlay struct {
	Provider *string `yaml:"provider,omitempty"`
	APIKey   *string `yaml:"api_key,omitempty"` // non-nil pointer; "" means explicitly deleted
	FolderID *string `yaml:"folder_id,omitempty"`
	BaseURL  *string `yaml:"base_url,omitempty"`
}

// MediaOverlay excludes allow_private_streams (base YAML only).
type MediaOverlay struct {
	Enabled             *bool                        `yaml:"enabled,omitempty"`
	MaxMinutes          *int                         `yaml:"max_minutes,omitempty"`
	StreamTimeout       *config.Duration             `yaml:"stream_timeout,omitempty"`
	RadioBrowserEnabled *bool                        `yaml:"radio_browser_enabled,omitempty"`
	Stations            *[]config.RadioStationConfig `yaml:"stations,omitempty"`
}

// FieldMeta describes provenance and applicability for a setting field.
type FieldMeta struct {
	Origin        string `json:"origin"`               // default | yaml | overlay | env
	EnvLocked     bool   `json:"env_locked"`           // true when overridden by XIAOZHI_* env var
	SecretSet     *bool  `json:"secret_set,omitempty"` // populated for secret fields
	Applicability string `json:"applicability"`        // new_sessions | immediate_global | restart_required
}

// Loaded is the complete loaded configuration state returned by Load.
type Loaded struct {
	BasePath      string
	SettingsPath  string
	BaseRaw       []byte
	OverlayRaw    []byte
	BaseCfg       *config.Config // defaults + base YAML (no overlay, no env)
	BaseEffective *config.Config // defaults + base YAML + env (for fallback display)
	Overlay       *Overlay
	Cfg           *config.Config // effective validated config (defaults + YAML + overlay + env)
	EnvLocked     map[string]bool
	Provenance    map[string]FieldMeta
	Revision      string
}

// CorruptOverlayError indicates an existing settings overlay file could not be read or parsed.
type CorruptOverlayError struct {
	Path string
	Err  error
}

func (e *CorruptOverlayError) Error() string {
	return fmt.Sprintf("corrupt settings overlay %q: %v (restore from backup or remove the broken file and reload)", e.Path, e.Err)
}

func (e *CorruptOverlayError) Unwrap() error { return e.Err }

// OverlayConflictError indicates an overlay MCP operation conflicts with the current base YAML.
type OverlayConflictError struct {
	Server string
	Reason string
}

func (e *OverlayConflictError) Error() string {
	return fmt.Sprintf("settings overlay conflict for mcp server %q: %s (remove or update the conflicting entry in settings overlay)", e.Server, e.Reason)
}

// FieldErrors holds structured field-level validation errors.
type FieldErrors struct {
	Fields map[string]string `json:"field_errors"`
}

func (e *FieldErrors) Error() string {
	parts := make([]string, 0, len(e.Fields))
	for k, v := range e.Fields {
		parts = append(parts, k+": "+v)
	}
	return "validation failed: " + strings.Join(parts, "; ")
}

func (e *FieldErrors) add(field, msg string) {
	if e.Fields == nil {
		e.Fields = map[string]string{}
	}
	e.Fields[field] = msg
}

func (e *FieldErrors) hasAny() bool { return len(e.Fields) > 0 }

// SecretPatch represents an explicit secret update action.
type SecretPatch struct {
	Action string `json:"action"` // keep | set | delete
	Value  string `json:"value,omitempty"`
}

// PatchRequest is the typed JSON body for PATCH /admin/api/settings and POST /admin/api/settings/validate.
type PatchRequest struct {
	ExpectedRevision string      `json:"expected_revision"`
	ResetFields      []string    `json:"reset_fields,omitempty"`
	MCP              *MCPPatch   `json:"mcp,omitempty"`
	Tools            *ToolsPatch `json:"tools,omitempty"`
	Media            *MediaPatch `json:"media,omitempty"`
}

type MCPPatch struct {
	Enabled        *bool            `json:"enabled,omitempty"`
	MaxRounds      *int             `json:"max_rounds,omitempty"`
	ToolTimeout    *config.Duration `json:"tool_timeout,omitempty"`
	ConfirmTimeout *config.Duration `json:"confirm_timeout,omitempty"`
	ResultMaxBytes *int             `json:"result_max_bytes,omitempty"`
	AllowedTools   *[]string        `json:"allowed_tools,omitempty"`
	ConfirmTools   *[]string        `json:"confirm_tools,omitempty"`
	Device         *MCPDevicePatch  `json:"device,omitempty"`
	Servers        []MCPServerPatch `json:"servers,omitempty"`
}

type MCPDevicePatch struct {
	Enabled *bool            `json:"enabled,omitempty"`
	Timeout *config.Duration `json:"timeout,omitempty"`
}

type MCPServerPatch struct {
	Op           string                 `json:"op"` // create | patch | delete
	Name         string                 `json:"name"`
	Transport    string                 `json:"transport,omitempty"`
	Enabled      *bool                  `json:"enabled,omitempty"`
	URL          *string                `json:"url,omitempty"`
	Headers      map[string]SecretPatch `json:"headers,omitempty"`
	ConfirmTools *[]string              `json:"confirm_tools,omitempty"`
}

type ToolsPatch struct {
	Weather *WeatherPatch `json:"weather,omitempty"`
	News    *NewsPatch    `json:"news,omitempty"`
	Search  *SearchPatch  `json:"search,omitempty"`
}

type WeatherPatch struct {
	DefaultCity *string `json:"default_city,omitempty"`
}

type NewsPatch struct {
	Feeds    *[]string    `json:"feeds,omitempty"`
	FeedOps  []NewsFeedOp `json:"feed_ops,omitempty"`
	MaxItems *int         `json:"max_items,omitempty"`
}

// NewsFeedOp performs a keyed feed-list operation on the resolved current feeds.
// Op is "add" or "remove"; URL is the stable feed identity.
type NewsFeedOp struct {
	Op  string `json:"op"`
	URL string `json:"url"`
}

type SearchPatch struct {
	Provider *string      `json:"provider,omitempty"`
	APIKey   *SecretPatch `json:"api_key,omitempty"`
	FolderID *string      `json:"folder_id,omitempty"`
	BaseURL  *string      `json:"base_url,omitempty"`
}

type MediaPatch struct {
	Enabled             *bool                        `json:"enabled,omitempty"`
	MaxMinutes          *int                         `json:"max_minutes,omitempty"`
	StreamTimeout       *config.Duration             `json:"stream_timeout,omitempty"`
	RadioBrowserEnabled *bool                        `json:"radio_browser_enabled,omitempty"`
	Stations            *[]config.RadioStationConfig `json:"stations,omitempty"`
	StationOps          []RadioStationOp             `json:"station_ops,omitempty"`
}

// RadioStationOp performs a keyed station operation on the resolved current stations.
// Op is "create", "update", or "delete"; ID is the stable station identity.
// For update only non-nil fields are applied.
type RadioStationOp struct {
	Op      string    `json:"op"`
	ID      string    `json:"id"`
	Name    *string   `json:"name,omitempty"`
	URL     *string   `json:"url,omitempty"`
	Aliases *[]string `json:"aliases,omitempty"`
	Enabled *bool     `json:"enabled,omitempty"`
}

// View is the safe GET /admin/api/settings response (zero secrets).
type View struct {
	Revision         string               `json:"revision"`
	SettingsFile     string               `json:"settings_file"`
	EditableSections []string             `json:"editable_sections"`
	MCP              MCPView              `json:"mcp"`
	Tools            ToolsView            `json:"tools"`
	Media            MediaView            `json:"media"`
	Provenance       map[string]FieldMeta `json:"provenance"`
	StartupSnapshot  map[string]any       `json:"startup_snapshot"`
}

type MCPView struct {
	Enabled               bool            `json:"enabled"`
	MaxRounds             int             `json:"max_rounds"`
	ToolTimeout           string          `json:"tool_timeout"`
	ConfirmTimeout        string          `json:"confirm_timeout"`
	ResultMaxBytes        int             `json:"result_max_bytes"`
	AllowedTools          []string        `json:"allowed_tools"`
	ConfirmTools          []string        `json:"confirm_tools"`
	Device                MCPDeviceView   `json:"device"`
	AllowPrivateEndpoints bool            `json:"allow_private_endpoints"`
	AllowedPrivateHosts   []string        `json:"allowed_private_hosts"`
	Servers               []MCPServerView `json:"servers"`
}

type MCPDeviceView struct {
	Enabled bool   `json:"enabled"`
	Timeout string `json:"timeout"`
}

type MCPServerView struct {
	Name         string   `json:"name"`
	Transport    string   `json:"transport"`
	Enabled      bool     `json:"enabled"`
	ReadOnly     bool     `json:"read_only"`
	Source       string   `json:"source"` // yaml | overlay
	Command      string   `json:"command,omitempty"`
	Args         []string `json:"args,omitempty"`
	Cwd          string   `json:"cwd,omitempty"`
	EnvKeys      []string `json:"env_keys,omitempty"`
	URL          string   `json:"url,omitempty"`
	HeaderKeys   []string `json:"header_keys,omitempty"`
	ConfirmTools []string `json:"confirm_tools"`
}

type ToolsView struct {
	Weather WeatherView `json:"weather"`
	News    NewsView    `json:"news"`
	Search  SearchView  `json:"search"`
}

type WeatherView struct {
	DefaultCity string `json:"default_city"`
}

type NewsView struct {
	Feeds    []string `json:"feeds"`
	MaxItems int      `json:"max_items"`
}

type SearchView struct {
	Provider              string   `json:"provider"`
	APIKeySet             bool     `json:"api_key_set"`
	FolderID              string   `json:"folder_id"`
	BaseURL               string   `json:"base_url"`
	AllowPrivateEndpoints bool     `json:"allow_private_endpoints"`
	AllowedPrivateHosts   []string `json:"allowed_private_hosts"`
}

type MediaView struct {
	Enabled             bool                        `json:"enabled"`
	MaxMinutes          int                         `json:"max_minutes"`
	StreamTimeout       string                      `json:"stream_timeout"`
	AllowPrivateStreams bool                        `json:"allow_private_streams"`
	RadioBrowserEnabled bool                        `json:"radio_browser_enabled"`
	Stations            []config.RadioStationConfig `json:"stations"`
}
