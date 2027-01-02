package config

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/merlex/xiaozhi-esp32-server/internal/dialog"
	"github.com/merlex/xiaozhi-esp32-server/internal/netguard"
)

// Duration is a time.Duration that unmarshals from "120s" / "5m" or integer seconds.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err == nil {
		if s == "" {
			*d = 0
			return nil
		}
		v, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", s, err)
		}
		*d = Duration(v)
		return nil
	}
	var i int64
	if err := n.Decode(&i); err == nil {
		*d = Duration(time.Duration(i) * time.Second)
		return nil
	}
	return fmt.Errorf("invalid duration: %s", n.Value)
}

func (d Duration) D() time.Duration { return time.Duration(d) }

func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		if strings.TrimSpace(s) == "" {
			*d = 0
			return nil
		}
		v, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", s, err)
		}
		*d = Duration(v)
		return nil
	}
	var i int64
	if err := json.Unmarshal(b, &i); err == nil {
		*d = Duration(time.Duration(i) * time.Second)
		return nil
	}
	return fmt.Errorf("invalid duration: %s", string(b))
}

type AdminConfig struct {
	Enabled      bool   `yaml:"enabled"`
	Token        string `yaml:"token"`
	SettingsFile string `yaml:"settings_file"`
}

// AdminEnabled reports whether the built-in admin UI/API is enabled.
func (c *Config) AdminEnabled() bool {
	return c.Admin.Enabled && strings.TrimSpace(c.Admin.Token) != ""
}

type Config struct {
	Server        ServerConfig        `yaml:"server"`
	Admin         AdminConfig         `yaml:"admin"`
	Chat          ChatConfig          `yaml:"chat"`
	Audio         AudioConfig         `yaml:"audio"`
	VAD           VADConfig           `yaml:"vad"`
	ASR           ASRConfig           `yaml:"asr"`
	LLM           LLMConfig           `yaml:"llm"`
	TTS           TTSConfig           `yaml:"tts"`
	MCP           MCPConfig           `yaml:"mcp"`
	Vision        VisionConfig        `yaml:"vision"`
	Tools         ToolsConfig         `yaml:"tools"`
	Media         MediaConfig         `yaml:"media"`
	Observability ObservabilityConfig `yaml:"observability"`
	Notify        NotifyConfig        `yaml:"notify"`
	GlyphPush     GlyphPushConfig     `yaml:"glyph_push"`
	OTA           OTAConfig           `yaml:"ota"`
	MQTTUDP       MQTTUDPConfig       `yaml:"mqttudp"`
	Log           LogConfig           `yaml:"log"`
}

type ServerConfig struct {
	HTTPListen        string     `yaml:"http_listen"`
	WSListen          string     `yaml:"ws_listen"`
	PublicWSURL       string     `yaml:"public_ws_url"`
	PublicHTTPURL     string     `yaml:"public_http_url"`
	TimezoneOffset    int        `yaml:"timezone_offset"`
	WSProtocolVersion int        `yaml:"ws_protocol_version"` // 1 | 2 | 3
	Auth              AuthConfig `yaml:"auth"`
}

type AuthConfig struct {
	Enabled        bool     `yaml:"enabled"`
	Secret         string   `yaml:"secret"`
	ExpireSeconds  int      `yaml:"expire_seconds"`
	AllowedDevices []string `yaml:"allowed_devices"`
}

// HasAllowedDevice reports whether device is in the whitelist (normalizing ":" / "_" and case).
func (a AuthConfig) HasAllowedDevice(deviceID string) bool {
	want := normalizeAllowedDeviceID(deviceID)
	if want == "" {
		return false
	}
	for _, d := range a.AllowedDevices {
		if normalizeAllowedDeviceID(d) == want {
			return true
		}
	}
	return false
}

func normalizeAllowedDeviceID(id string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(id), ":", "_"))
}

type ChatConfig struct {
	SystemPrompt       string         `yaml:"system_prompt"`
	CleanTTSText       bool           `yaml:"clean_tts_text"` // strip emoji/markdown/stage directions before TTS and in assistant history
	BargeIn            string         `yaml:"barge_in"`       // asr | vad | none
	AbortLateWindow    Duration       `yaml:"abort_late_window"`
	Emotions           EmotionsConfig `yaml:"emotions"`
	WakeWord           WakeWordConfig `yaml:"wake_word"`
	IdleTimeout        Duration       `yaml:"idle_timeout"`
	ASRTimeout         Duration       `yaml:"asr_timeout"`
	LLMTimeout         Duration       `yaml:"llm_timeout"`
	TTSTimeout         Duration       `yaml:"tts_timeout"`
	MaxHistoryMessages int            `yaml:"max_history_messages"`
	MaxHistoryChars    int            `yaml:"max_history_chars"`
	HistoryDir         string         `yaml:"history_dir"`
	RegistryFile       string         `yaml:"registry_file"`
}

type EmotionsConfig struct {
	Enabled bool `yaml:"enabled"`
}

type WakeWordConfig struct {
	Mode      string   `yaml:"mode"`       // llm | reply | ignore
	Phrases   []string `yaml:"phrases"`    // empty = all detect messages
	ReplyText string   `yaml:"reply_text"` // used when mode == "reply"
	Emotion   string   `yaml:"emotion"`    // optional canonical emotion for reply/ignore
}

type NotifyConfig struct {
	Enabled      bool     `yaml:"enabled"`
	TTL          Duration `yaml:"ttl"`
	MaxClips     int      `yaml:"max_clips"`
	MaxBytes     int64    `yaml:"max_bytes"`
	MaxClipBytes int64    `yaml:"max_clip_bytes"`
	SampleRate   int      `yaml:"sample_rate"` // 16000 | 24000
}

type GlyphPushConfig struct {
	Enabled        bool     `yaml:"enabled"`
	Manifests      []string `yaml:"manifests"`
	MaxGlyphs      int      `yaml:"max_glyphs"`
	MaxBitmapBytes int      `yaml:"max_bitmap_bytes"`
}

type AudioConfig struct {
	OutputSampleRate int       `yaml:"output_sample_rate"` // 16000 | 24000
	FrameDurationMS  int       `yaml:"frame_duration_ms"`  // 20 | 40 | 60
	OpusBitrate      int       `yaml:"opus_bitrate"`       // 0 (auto) | 6000..128000
	AEC              AECConfig `yaml:"aec"`
}

type AECConfig struct {
	Enabled        bool    `yaml:"enabled"`
	FilterLengthMS int     `yaml:"filter_length_ms"` // 64..512
	StepSize       float64 `yaml:"step_size"`        // (0, 1.0]
	SuppressDB     float64 `yaml:"suppress_db"`      // 0..40
}

type VADConfig struct {
	Provider string          `yaml:"provider"`
	Energy   EnergyVADConfig `yaml:"energy"`
}

type EnergyVADConfig struct {
	Threshold      float64 `yaml:"threshold"`
	SpeechFrames   int     `yaml:"speech_frames"`
	SilenceFrames  int     `yaml:"silence_frames"`
	PreRollFrames  int     `yaml:"pre_roll_frames"`
	MinUtteranceMs int     `yaml:"min_utterance_ms"`
}

type ASRConfig struct {
	Provider   string          `yaml:"provider"` // openai_http | funasr_ws
	OpenAIHTTP OpenAIASRConfig `yaml:"openai_http"`
	FunASRWS   FunASRWSConfig  `yaml:"funasr_ws"`
}

type OpenAIASRConfig struct {
	BaseURL  string   `yaml:"base_url"`
	APIKey   string   `yaml:"api_key"`
	Model    string   `yaml:"model"`
	Language string   `yaml:"language"`
	Timeout  Duration `yaml:"timeout"`
}

type FunASRWSConfig struct {
	URL     string   `yaml:"url"`
	APIKey  string   `yaml:"api_key"`
	Timeout Duration `yaml:"timeout"`
}

type LLMConfig struct {
	Provider string       `yaml:"provider"` // openai
	OpenAI   OpenAIConfig `yaml:"openai"`
}

type OpenAIConfig struct {
	BaseURL         string            `yaml:"base_url"`
	APIKey          string            `yaml:"api_key"`
	Model           string            `yaml:"model"`
	Temperature     float64           `yaml:"temperature"`
	MaxTokens       int               `yaml:"max_tokens"`
	ReasoningEffort string            `yaml:"reasoning_effort"` // "", none, minimal, low, medium, high
	Timeout         Duration          `yaml:"timeout"`
	ExtraHeaders    map[string]string `yaml:"extra_headers"`
}

type TTSConfig struct {
	Provider         string          `yaml:"provider"`          // edge | openai
	FallbackProvider string          `yaml:"fallback_provider"` // optional: "" | edge | openai
	Edge             EdgeTTSConfig   `yaml:"edge"`
	OpenAI           OpenAITTSConfig `yaml:"openai"`
}

type EdgeTTSConfig struct {
	Voice          string   `yaml:"voice"`
	Rate           string   `yaml:"rate"`
	Volume         string   `yaml:"volume"`
	Pitch          string   `yaml:"pitch"`
	ConnectTimeout int      `yaml:"connect_timeout"`
	ReceiveTimeout int      `yaml:"receive_timeout"`
	MaxConcurrency int      `yaml:"max_concurrency"` // max concurrent Edge TTS websocket connections (process-wide)
	MaxRetries     int      `yaml:"max_retries"`     // retries per sentence on transient failures
	RetryBackoff   Duration `yaml:"retry_backoff"`   // initial retry delay, doubles on each retry
}

type OpenAITTSConfig struct {
	BaseURL        string   `yaml:"base_url"`
	APIKey         string   `yaml:"api_key"`
	Model          string   `yaml:"model"`
	Voice          string   `yaml:"voice"`
	ResponseFormat string   `yaml:"response_format"`
	Timeout        Duration `yaml:"timeout"`
}

type MQTTUDPConfig struct {
	Enabled          bool           `yaml:"enabled"`
	MQTTListen       string         `yaml:"mqtt_listen"`
	MQTTExternalHost string         `yaml:"mqtt_external_host"`
	MQTTExternalPort int            `yaml:"mqtt_external_port"`
	UDPListen        string         `yaml:"udp_listen"`
	UDPExternalHost  string         `yaml:"udp_external_host"`
	UDPExternalPort  int            `yaml:"udp_external_port"`
	SignatureKey     string         `yaml:"signature_key"`
	UDPTimeout       Duration       `yaml:"udp_timeout"`
	UDPProbe         UDPProbeConfig `yaml:"udp_probe"`
}

type UDPProbeConfig struct {
	Enabled bool `yaml:"enabled"`
}

type MCPConfig struct {
	Enabled               bool              `yaml:"enabled"`
	MaxRounds             int               `yaml:"max_rounds"`
	ToolTimeout           Duration          `yaml:"tool_timeout"`
	ConfirmTimeout        Duration          `yaml:"confirm_timeout"`
	ResultMaxBytes        int               `yaml:"result_max_bytes"`
	AllowedTools          []string          `yaml:"allowed_tools"`
	ConfirmTools          []string          `yaml:"confirm_tools"`
	Device                MCPDeviceConfig   `yaml:"device"`
	AllowPrivateEndpoints bool              `yaml:"allow_private_endpoints"`
	AllowedPrivateHosts   []string          `yaml:"allowed_private_hosts"`
	Servers               []MCPServerConfig `yaml:"servers"`
}

type MCPDeviceConfig struct {
	Enabled            bool     `yaml:"enabled"`
	Timeout            Duration `yaml:"timeout"`
	AllowFirmwareTools bool     `yaml:"allow_firmware_tools"`
}

type VisionConfig struct {
	Enabled               bool               `yaml:"enabled"`
	Provider              string             `yaml:"provider"` // openai | external
	PublicURL             string             `yaml:"public_url"`
	ExternalURL           string             `yaml:"external_url"`
	ExternalToken         string             `yaml:"external_token"`
	MaxImageBytes         int64              `yaml:"max_image_bytes"`
	MaxConcurrency        int                `yaml:"max_concurrency"`
	Timeout               Duration           `yaml:"timeout"`
	SystemPrompt          string             `yaml:"system_prompt"`
	AllowPrivateEndpoints bool               `yaml:"allow_private_endpoints"`
	AllowedPrivateHosts   []string           `yaml:"allowed_private_hosts"`
	OpenAI                VisionOpenAIConfig `yaml:"openai"`
}

type VisionOpenAIConfig struct {
	BaseURL      string            `yaml:"base_url"`
	APIKey       string            `yaml:"api_key"`
	Model        string            `yaml:"model"`
	MaxTokens    int               `yaml:"max_tokens"`
	Temperature  float64           `yaml:"temperature"`
	ExtraHeaders map[string]string `yaml:"extra_headers"`
}

type MCPServerConfig struct {
	Name         string            `yaml:"name"`
	Transport    string            `yaml:"transport"` // stdio | http
	Command      string            `yaml:"command"`
	Args         []string          `yaml:"args"`
	Env          map[string]string `yaml:"env"`
	Cwd          string            `yaml:"cwd"`
	URL          string            `yaml:"url"`
	Headers      map[string]string `yaml:"headers"`
	Enabled      bool              `yaml:"enabled"`
	ConfirmTools []string          `yaml:"confirm_tools"`
}

type ToolsConfig struct {
	Weather WeatherToolConfig `yaml:"weather"`
	News    NewsToolConfig    `yaml:"news"`
	Search  SearchToolConfig  `yaml:"search"`
}

type WeatherToolConfig struct {
	DefaultCity string `yaml:"default_city"`
}

type NewsToolConfig struct {
	Feeds    []string `yaml:"feeds"`
	MaxItems int      `yaml:"max_items"`
}

type SearchToolConfig struct {
	Provider              string   `yaml:"provider"`  // "" | tavily | yandex
	APIKey                string   `yaml:"api_key"`   // or XIAOZHI_TOOLS_SEARCH_API_KEY
	FolderID              string   `yaml:"folder_id"` // required for yandex Search API v2 (or XIAOZHI_TOOLS_SEARCH_FOLDER_ID)
	BaseURL               string   `yaml:"base_url"`
	AllowPrivateEndpoints bool     `yaml:"allow_private_endpoints"`
	AllowedPrivateHosts   []string `yaml:"allowed_private_hosts"`
}

type RadioStationConfig struct {
	ID      string   `yaml:"id" json:"id"`
	Name    string   `yaml:"name" json:"name"`
	URL     string   `yaml:"url" json:"url"`
	Aliases []string `yaml:"aliases,omitempty" json:"aliases,omitempty"`
	Enabled bool     `yaml:"enabled" json:"enabled"`
}

type MediaConfig struct {
	Enabled             bool                 `yaml:"enabled"`
	MaxMinutes          int                  `yaml:"max_minutes"`
	StreamTimeout       Duration             `yaml:"stream_timeout"`
	AllowPrivateStreams bool                 `yaml:"allow_private_streams"`
	RadioBrowserEnabled bool                 `yaml:"radio_browser_enabled"`
	Stations            []RadioStationConfig `yaml:"stations"`
}

type ObservabilityConfig struct {
	Enabled       bool     `yaml:"enabled"`
	Dir           string   `yaml:"dir"`
	RetentionDays int      `yaml:"retention_days"`
	MaxBytes      int64    `yaml:"max_bytes"`
	FlushInterval Duration `yaml:"flush_interval"`
	QueueSize     int      `yaml:"queue_size"`
}

// OTAConfig configures device activation, firmware release catalog, and asset hosting.
type OTAConfig struct {
	StorageDir       string              `yaml:"storage_dir"`
	MaxFirmwareBytes int64               `yaml:"max_firmware_bytes"`
	MaxAssetBytes    int64               `yaml:"max_asset_bytes"`
	MaxStorageBytes  int64               `yaml:"max_storage_bytes"`
	Activation       OTAActivationConfig `yaml:"activation"`
}

// OTAActivationConfig configures v1 (code) and v2 (eFuse HMAC-SHA256) device activation.
type OTAActivationConfig struct {
	Enabled          bool     `yaml:"enabled"`
	Mode             string   `yaml:"mode"` // code | hmac_auto | strict_v2
	CodeTTL          Duration `yaml:"code_ttl"`
	MaxPending       int      `yaml:"max_pending"`
	EnforceTransport bool     `yaml:"enforce_transport"`
	HMACMasterKey    string   `yaml:"hmac_master_key"`  // env: XIAOZHI_OTA_HMAC_MASTER_KEY
	MessageTemplate  string   `yaml:"message_template"` // optional; {code} placeholder
}

type LogConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"` // text | json
}

// Default returns a config with sane defaults (all-API providers).
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			HTTPListen:        "0.0.0.0:8003",
			WSListen:          "0.0.0.0:8000",
			TimezoneOffset:    8,
			WSProtocolVersion: 1,
			Auth:              AuthConfig{ExpireSeconds: 2592000},
		},
		Admin: AdminConfig{
			SettingsFile: "data/admin/settings.yaml",
		},
		Chat: ChatConfig{
			SystemPrompt:       "You are a friendly voice assistant. Reply briefly (1-2 sentences) in the user's language using plain speakable text only: no emojis, markdown, lists, asterisks, or action/emotion notes in parentheses. Never say you are a text model. If the question is unclear, ask a short clarifying question.",
			CleanTTSText:       true,
			BargeIn:            "asr",
			AbortLateWindow:    Duration(500 * time.Millisecond),
			Emotions:           EmotionsConfig{Enabled: false},
			WakeWord:           WakeWordConfig{Mode: "llm"},
			IdleTimeout:        Duration(120 * time.Second),
			ASRTimeout:         Duration(30 * time.Second),
			LLMTimeout:         Duration(60 * time.Second),
			TTSTimeout:         Duration(30 * time.Second),
			MaxHistoryMessages: 20,
			MaxHistoryChars:    4000,
			HistoryDir:         "data/devices",
			RegistryFile:       "data/devices/registry.json",
		},
		Audio: AudioConfig{
			OutputSampleRate: 16000,
			FrameDurationMS:  60,
			OpusBitrate:      0,
			AEC: AECConfig{
				Enabled:        false,
				FilterLengthMS: 128,
				StepSize:       0.4,
				SuppressDB:     18,
			},
		},
		VAD: VADConfig{
			Provider: "energy",
			Energy: EnergyVADConfig{
				Threshold:      500,
				SpeechFrames:   3,
				SilenceFrames:  8,
				PreRollFrames:  4,
				MinUtteranceMs: 200,
			},
		},
		ASR: ASRConfig{
			Provider: "openai_http",
			OpenAIHTTP: OpenAIASRConfig{
				BaseURL: "https://api.openai.com/v1",
				Model:   "whisper-1",
				Timeout: Duration(30 * time.Second),
			},
			FunASRWS: FunASRWSConfig{
				URL:     "ws://127.0.0.1:10095",
				APIKey:  "none",
				Timeout: Duration(30 * time.Second),
			},
		},
		LLM: LLMConfig{
			Provider: "openai",
			OpenAI: OpenAIConfig{
				BaseURL:     "https://api.openai.com/v1",
				Model:       "gpt-4o-mini",
				Temperature: 0.7,
				MaxTokens:   512,
				Timeout:     Duration(60 * time.Second),
			},
		},
		TTS: TTSConfig{
			Provider: "edge",
			Edge: EdgeTTSConfig{
				Voice:          "zh-CN-XiaoxiaoNeural",
				Rate:           "+0%",
				Volume:         "+0%",
				Pitch:          "+0Hz",
				ConnectTimeout: 10,
				ReceiveTimeout: 60,
				MaxConcurrency: 2,
				MaxRetries:     2,
				RetryBackoff:   Duration(500 * time.Millisecond),
			},
			OpenAI: OpenAITTSConfig{
				BaseURL:        "https://api.openai.com/v1",
				Model:          "tts-1",
				Voice:          "alloy",
				ResponseFormat: "pcm",
				Timeout:        Duration(30 * time.Second),
			},
		},
		MCP: MCPConfig{
			Enabled:        false,
			MaxRounds:      4,
			ToolTimeout:    Duration(10 * time.Second),
			ConfirmTimeout: Duration(60 * time.Second),
			ResultMaxBytes: 4096,
			Device: MCPDeviceConfig{
				Enabled:            true,
				Timeout:            Duration(5 * time.Second),
				AllowFirmwareTools: false,
			},
		},
		Vision: VisionConfig{
			Enabled:        false,
			Provider:       "openai",
			MaxImageBytes:  4 * 1024 * 1024,
			MaxConcurrency: 4,
			Timeout:        Duration(30 * time.Second),
			SystemPrompt:   "You are a helpful visual assistant. Answer the question about the image concisely.",
			OpenAI: VisionOpenAIConfig{
				MaxTokens: 512,
			},
		},
		Tools: ToolsConfig{
			Weather: WeatherToolConfig{
				DefaultCity: "Москва",
			},
			News: NewsToolConfig{
				Feeds:    []string{"https://lenta.ru/rss/news", "https://habr.com/ru/rss/news/"},
				MaxItems: 5,
			},
		},
		Media: MediaConfig{
			Enabled:             false,
			MaxMinutes:          30,
			StreamTimeout:       Duration(10 * time.Second),
			AllowPrivateStreams: false,
			RadioBrowserEnabled: true,
		},
		Observability: ObservabilityConfig{
			Enabled:       true,
			Dir:           "data/observability",
			RetentionDays: 7,
			MaxBytes:      100 * 1024 * 1024,
			FlushInterval: Duration(5 * time.Second),
			QueueSize:     2048,
		},
		Notify: NotifyConfig{
			Enabled:      true,
			TTL:          Duration(120 * time.Second),
			MaxClips:     16,
			MaxBytes:     8 * 1024 * 1024,
			MaxClipBytes: 2 * 1024 * 1024,
			SampleRate:   16000,
		},
		GlyphPush: GlyphPushConfig{
			Enabled:        false,
			MaxGlyphs:      64,
			MaxBitmapBytes: 65536,
		},
		OTA: OTAConfig{
			StorageDir:       "data/ota",
			MaxFirmwareBytes: 8 * 1024 * 1024,
			MaxAssetBytes:    8 * 1024 * 1024,
			MaxStorageBytes:  256 * 1024 * 1024,
			Activation: OTAActivationConfig{
				Enabled:          false,
				Mode:             "code",
				CodeTTL:          Duration(10 * time.Minute),
				MaxPending:       256,
				EnforceTransport: true,
			},
		},
		MQTTUDP: MQTTUDPConfig{
			MQTTListen:       "0.0.0.0:1883",
			MQTTExternalHost: "127.0.0.1",
			MQTTExternalPort: 1883,
			UDPListen:        "0.0.0.0:8884",
			UDPExternalHost:  "127.0.0.1",
			UDPExternalPort:  8884,
			UDPTimeout:       Duration(30 * time.Second),
			UDPProbe:         UDPProbeConfig{Enabled: true},
		},
		Log: LogConfig{Level: "info", Format: "text"},
	}
}

// Load reads config from path, applying defaults and env overrides.
func Load(path string) (*Config, error) {
	return LoadBase(path)
}

// LoadBase reads the base YAML config without applying any admin settings overlay.
func LoadBase(path string) (*Config, error) {
	cfg, _, err := ReadBase(path)
	if err != nil {
		return nil, err
	}
	ApplyEnv(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ReadBase reads defaults + base YAML from path without applying env overrides or validation.
// It returns the parsed config and the raw YAML bytes read from disk.
func ReadBase(path string) (*Config, []byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read config: %w", err)
	}
	cfg := Default()
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, nil, fmt.Errorf("parse config: %w", err)
	}
	return cfg, raw, nil
}

// ApplyEnv applies supported XIAOZHI_* environment variable overrides and returns
// the set of dotted config field names that were overridden.
func ApplyEnv(c *Config) map[string]bool {
	locked := map[string]bool{}
	set := func(dst *string, envKey, field string) {
		if v := os.Getenv(envKey); v != "" {
			*dst = v
			locked[field] = true
		}
	}
	set(&c.Server.Auth.Secret, "XIAOZHI_SERVER_AUTH_SECRET", "server.auth.secret")
	set(&c.ASR.OpenAIHTTP.BaseURL, "XIAOZHI_ASR_BASE_URL", "asr.openai_http.base_url")
	set(&c.ASR.OpenAIHTTP.APIKey, "XIAOZHI_ASR_API_KEY", "asr.openai_http.api_key")
	set(&c.ASR.OpenAIHTTP.Model, "XIAOZHI_ASR_MODEL", "asr.openai_http.model")
	set(&c.ASR.OpenAIHTTP.Language, "XIAOZHI_ASR_LANGUAGE", "asr.openai_http.language")
	set(&c.LLM.OpenAI.APIKey, "XIAOZHI_LLM_API_KEY", "llm.openai.api_key")
	set(&c.Vision.OpenAI.APIKey, "XIAOZHI_VISION_API_KEY", "vision.openai.api_key")
	set(&c.TTS.OpenAI.APIKey, "XIAOZHI_TTS_API_KEY", "tts.openai.api_key")
	set(&c.Tools.Search.APIKey, "XIAOZHI_TOOLS_SEARCH_API_KEY", "tools.search.api_key")
	set(&c.Tools.Search.FolderID, "XIAOZHI_TOOLS_SEARCH_FOLDER_ID", "tools.search.folder_id")
	set(&c.MQTTUDP.SignatureKey, "XIAOZHI_MQTT_SIGNATURE_KEY", "mqttudp.signature_key")
	set(&c.OTA.Activation.HMACMasterKey, "XIAOZHI_OTA_HMAC_MASTER_KEY", "ota.activation.hmac_master_key")
	set(&c.Admin.Token, "XIAOZHI_ADMIN_TOKEN", "admin.token")
	return locked
}

var stationIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func validateHTTPURL(raw string) error {
	_, err := netguard.ParseURL(raw)
	return err
}

func hasSpaceOrControl(raw string) bool {
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// ValidateStrictHTTPURL validates an HTTP(S) URL and rejects ASCII whitespace/control characters.
func ValidateStrictHTTPURL(raw string) error {
	if hasSpaceOrControl(raw) {
		return fmt.Errorf("URL must not contain whitespace or control characters")
	}
	return validateHTTPURL(raw)
}

// Validate checks configuration invariants.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.Server.HTTPListen) == "" {
		return fmt.Errorf("server.http_listen is required")
	}
	if strings.TrimSpace(c.Server.WSListen) == "" {
		return fmt.Errorf("server.ws_listen is required")
	}
	if pu := strings.TrimSpace(c.Server.PublicHTTPURL); pu != "" {
		if err := validateHTTPURL(pu); err != nil {
			return fmt.Errorf("server.public_http_url: %w", err)
		}
		c.Server.PublicHTTPURL = pu
	}
	if c.Server.Auth.Enabled && strings.TrimSpace(c.Server.Auth.Secret) == "" {
		return fmt.Errorf("server.auth.secret is required when server.auth.enabled is true")
	}
	if c.Chat.BargeIn != "asr" && c.Chat.BargeIn != "vad" && c.Chat.BargeIn != "none" {
		return fmt.Errorf("chat.barge_in must be \"asr\", \"vad\" or \"none\", got %q", c.Chat.BargeIn)
	}
	c.Chat.WakeWord.Mode = strings.ToLower(strings.TrimSpace(c.Chat.WakeWord.Mode))
	if c.Chat.WakeWord.Mode == "" {
		c.Chat.WakeWord.Mode = "llm"
	}
	switch c.Chat.WakeWord.Mode {
	case "llm", "ignore":
	case "reply":
		if strings.TrimSpace(c.Chat.WakeWord.ReplyText) == "" {
			return fmt.Errorf("chat.wake_word.reply_text is required when chat.wake_word.mode is \"reply\"")
		}
	default:
		return fmt.Errorf("chat.wake_word.mode must be \"llm\", \"reply\" or \"ignore\", got %q", c.Chat.WakeWord.Mode)
	}
	if em := strings.TrimSpace(c.Chat.WakeWord.Emotion); em != "" {
		norm, ok := dialog.NormalizeEmotion(em)
		if !ok {
			return fmt.Errorf("chat.wake_word.emotion %q is not a valid canonical emotion", c.Chat.WakeWord.Emotion)
		}
		c.Chat.WakeWord.Emotion = norm
	}
	if c.Server.WSProtocolVersion != 1 && c.Server.WSProtocolVersion != 2 && c.Server.WSProtocolVersion != 3 {
		return fmt.Errorf("server.ws_protocol_version must be 1, 2 or 3, got %d", c.Server.WSProtocolVersion)
	}
	if c.Audio.OutputSampleRate != 16000 && c.Audio.OutputSampleRate != 24000 {
		return fmt.Errorf("audio.output_sample_rate must be 16000 or 24000, got %d", c.Audio.OutputSampleRate)
	}
	if c.Audio.FrameDurationMS != 20 && c.Audio.FrameDurationMS != 40 && c.Audio.FrameDurationMS != 60 {
		return fmt.Errorf("audio.frame_duration_ms must be 20, 40 or 60, got %d", c.Audio.FrameDurationMS)
	}
	if c.Audio.OpusBitrate != 0 && (c.Audio.OpusBitrate < 6000 || c.Audio.OpusBitrate > 128000) {
		return fmt.Errorf("audio.opus_bitrate must be 0 or 6000..128000, got %d", c.Audio.OpusBitrate)
	}
	if c.Audio.AEC.Enabled {
		if c.Audio.AEC.FilterLengthMS < 64 || c.Audio.AEC.FilterLengthMS > 512 {
			return fmt.Errorf("audio.aec.filter_length_ms must be 64..512, got %d", c.Audio.AEC.FilterLengthMS)
		}
		if c.Audio.AEC.StepSize <= 0 || c.Audio.AEC.StepSize > 1.0 {
			return fmt.Errorf("audio.aec.step_size must be in (0, 1.0], got %v", c.Audio.AEC.StepSize)
		}
		if c.Audio.AEC.SuppressDB < 0 || c.Audio.AEC.SuppressDB > 40 {
			return fmt.Errorf("audio.aec.suppress_db must be 0..40, got %v", c.Audio.AEC.SuppressDB)
		}
	}
	if c.Chat.AbortLateWindow.D() < 0 {
		return fmt.Errorf("chat.abort_late_window must be non-negative")
	}
	if c.Chat.IdleTimeout.D() < 0 || c.Chat.ASRTimeout.D() < 0 || c.Chat.LLMTimeout.D() < 0 || c.Chat.TTSTimeout.D() < 0 {
		return fmt.Errorf("chat timeouts must be non-negative")
	}
	if c.Chat.MaxHistoryMessages < 0 || c.Chat.MaxHistoryChars < 0 {
		return fmt.Errorf("chat history limits must be non-negative")
	}
	if c.VAD.Provider != "energy" {
		return fmt.Errorf("unsupported vad.provider %q (only \"energy\" is available)", c.VAD.Provider)
	}
	if c.VAD.Energy.SpeechFrames < 1 || c.VAD.Energy.SilenceFrames < 1 {
		return fmt.Errorf("vad.energy.speech_frames and silence_frames must be >= 1")
	}
	if c.VAD.Energy.PreRollFrames < 0 {
		return fmt.Errorf("vad.energy.pre_roll_frames must be >= 0")
	}
	switch c.ASR.Provider {
	case "openai_http":
		if strings.TrimSpace(c.ASR.OpenAIHTTP.BaseURL) == "" || strings.TrimSpace(c.ASR.OpenAIHTTP.Model) == "" {
			return fmt.Errorf("asr.openai_http.base_url and model are required")
		}
	case "funasr_ws":
		if strings.TrimSpace(c.ASR.FunASRWS.URL) == "" {
			return fmt.Errorf("asr.funasr_ws.url is required")
		}
	default:
		return fmt.Errorf("unsupported asr.provider %q", c.ASR.Provider)
	}
	if c.LLM.Provider != "openai" {
		return fmt.Errorf("unsupported llm.provider %q", c.LLM.Provider)
	}
	if strings.TrimSpace(c.LLM.OpenAI.BaseURL) == "" || strings.TrimSpace(c.LLM.OpenAI.Model) == "" {
		return fmt.Errorf("llm.openai.base_url and model are required")
	}
	c.LLM.OpenAI.ReasoningEffort = strings.ToLower(strings.TrimSpace(c.LLM.OpenAI.ReasoningEffort))
	switch c.LLM.OpenAI.ReasoningEffort {
	case "", "none", "minimal", "low", "medium", "high":
	default:
		return fmt.Errorf("llm.openai.reasoning_effort must be one of none, minimal, low, medium, high")
	}
	validateTTS := func(name, provider string) error {
		switch provider {
		case "edge":
			if strings.TrimSpace(c.TTS.Edge.Voice) == "" {
				return fmt.Errorf("tts.edge.voice is required")
			}
			if c.TTS.Edge.MaxConcurrency < 1 {
				return fmt.Errorf("tts.edge.max_concurrency must be >= 1")
			}
			if c.TTS.Edge.MaxRetries < 0 {
				return fmt.Errorf("tts.edge.max_retries must be >= 0")
			}
			if c.TTS.Edge.RetryBackoff.D() < 0 {
				return fmt.Errorf("tts.edge.retry_backoff must be non-negative")
			}
		case "openai":
			if strings.TrimSpace(c.TTS.OpenAI.BaseURL) == "" || strings.TrimSpace(c.TTS.OpenAI.Model) == "" || strings.TrimSpace(c.TTS.OpenAI.Voice) == "" {
				return fmt.Errorf("tts.openai.base_url, model and voice are required")
			}
			if c.TTS.OpenAI.ResponseFormat != "" && c.TTS.OpenAI.ResponseFormat != "pcm" {
				return fmt.Errorf("tts.openai.response_format must be \"pcm\"")
			}
		default:
			return fmt.Errorf("unsupported %s %q", name, provider)
		}
		return nil
	}
	if err := validateTTS("tts.provider", c.TTS.Provider); err != nil {
		return err
	}
	c.TTS.FallbackProvider = strings.ToLower(strings.TrimSpace(c.TTS.FallbackProvider))
	if fp := c.TTS.FallbackProvider; fp != "" {
		if fp == c.TTS.Provider {
			return fmt.Errorf("tts.fallback_provider must differ from tts.provider")
		}
		if err := validateTTS("tts.fallback_provider", fp); err != nil {
			return err
		}
	}
	if c.MCP.MaxRounds < 1 {
		return fmt.Errorf("mcp.max_rounds must be >= 1")
	}
	if c.MCP.ToolTimeout.D() <= 0 {
		return fmt.Errorf("mcp.tool_timeout must be > 0")
	}
	if c.MCP.ConfirmTimeout.D() <= 0 {
		return fmt.Errorf("mcp.confirm_timeout must be > 0")
	}
	if c.MCP.ResultMaxBytes < 1 {
		return fmt.Errorf("mcp.result_max_bytes must be >= 1")
	}
	if c.MCP.Device.Timeout.D() <= 0 {
		return fmt.Errorf("mcp.device.timeout must be > 0")
	}
	c.Vision.Provider = strings.ToLower(strings.TrimSpace(c.Vision.Provider))
	if c.Vision.Provider == "" {
		c.Vision.Provider = "openai"
	}
	if c.Vision.Provider != "openai" && c.Vision.Provider != "external" {
		return fmt.Errorf("vision.provider must be \"openai\" or \"external\", got %q", c.Vision.Provider)
	}
	if pu := strings.TrimSpace(c.Vision.PublicURL); pu != "" {
		if err := ValidateStrictHTTPURL(pu); err != nil {
			return fmt.Errorf("vision.public_url: %w", err)
		}
		c.Vision.PublicURL = pu
	}
	if strings.ContainsAny(c.Vision.ExternalToken, "\r\n") {
		return fmt.Errorf("vision.external_token must not contain newlines")
	}
	if c.Vision.Enabled {
		if c.Vision.MaxImageBytes < 64*1024 || c.Vision.MaxImageBytes > 16*1024*1024 {
			return fmt.Errorf("vision.max_image_bytes must be in [65536, 16777216], got %d", c.Vision.MaxImageBytes)
		}
		if c.Vision.MaxConcurrency < 1 {
			return fmt.Errorf("vision.max_concurrency must be >= 1")
		}
		if c.Vision.Timeout.D() <= 0 {
			return fmt.Errorf("vision.timeout must be > 0")
		}
		if c.Vision.Provider == "external" {
			extURL := strings.TrimSpace(c.Vision.ExternalURL)
			if extURL == "" {
				return fmt.Errorf("vision.external_url is required when vision.provider is \"external\"")
			}
			if err := ValidateStrictHTTPURL(extURL); err != nil {
				return fmt.Errorf("vision.external_url: %w", err)
			}
			c.Vision.ExternalURL = extURL
		}
	}
	if c.Vision.Provider == "openai" {
		if strings.TrimSpace(c.Vision.OpenAI.BaseURL) == "" {
			c.Vision.OpenAI.BaseURL = c.LLM.OpenAI.BaseURL
		}
		if strings.TrimSpace(c.Vision.OpenAI.APIKey) == "" {
			c.Vision.OpenAI.APIKey = c.LLM.OpenAI.APIKey
		}
		if strings.TrimSpace(c.Vision.OpenAI.Model) == "" {
			c.Vision.OpenAI.Model = c.LLM.OpenAI.Model
		}
		if c.Vision.OpenAI.MaxTokens <= 0 {
			c.Vision.OpenAI.MaxTokens = 512
		}
		if c.Vision.Enabled {
			bu := strings.TrimSpace(c.Vision.OpenAI.BaseURL)
			model := strings.TrimSpace(c.Vision.OpenAI.Model)
			if bu == "" || model == "" {
				return fmt.Errorf("vision.openai.base_url and model are required")
			}
			if err := ValidateStrictHTTPURL(bu); err != nil {
				return fmt.Errorf("vision.openai.base_url: %w", err)
			}
			c.Vision.OpenAI.BaseURL = bu
			c.Vision.OpenAI.Model = model
		} else if bu := strings.TrimSpace(c.Vision.OpenAI.BaseURL); bu != "" {
			if err := ValidateStrictHTTPURL(bu); err != nil {
				return fmt.Errorf("vision.openai.base_url: %w", err)
			}
			c.Vision.OpenAI.BaseURL = bu
		}
		if len(c.Vision.OpenAI.ExtraHeaders) > 0 {
			canon := make(map[string]string, len(c.Vision.OpenAI.ExtraHeaders))
			for k, v := range c.Vision.OpenAI.ExtraHeaders {
				tk := strings.TrimSpace(k)
				if tk == "" {
					return fmt.Errorf("vision.openai.extra_headers: header name must not be empty")
				}
				if strings.ContainsAny(v, "\r\n") {
					return fmt.Errorf("vision.openai.extra_headers[%s]: value must not contain newlines", tk)
				}
				ck := http.CanonicalHeaderKey(tk)
				if _, dup := canon[ck]; dup {
					return fmt.Errorf("vision.openai.extra_headers: duplicate header name %q (case-insensitive)", ck)
				}
				canon[ck] = v
			}
			c.Vision.OpenAI.ExtraHeaders = canon
		}
	}
	seenServers := make(map[string]struct{}, len(c.MCP.Servers))
	for i := range c.MCP.Servers {
		s := &c.MCP.Servers[i]
		s.Name = strings.TrimSpace(s.Name)
		s.Transport = strings.ToLower(strings.TrimSpace(s.Transport))
		if s.Name == "" {
			return fmt.Errorf("mcp.servers[%d].name is required", i)
		}
		if _, dup := seenServers[s.Name]; dup {
			return fmt.Errorf("duplicate mcp server name %q", s.Name)
		}
		seenServers[s.Name] = struct{}{}
		switch s.Transport {
		case "stdio":
			if strings.TrimSpace(s.Command) == "" {
				return fmt.Errorf("mcp.servers[%s].command is required for stdio transport", s.Name)
			}
		case "http":
			if strings.TrimSpace(s.URL) == "" {
				return fmt.Errorf("mcp.servers[%s].url is required for http transport", s.Name)
			}
			if err := validateHTTPURL(s.URL); err != nil {
				return fmt.Errorf("mcp.servers[%s].url: %w", s.Name, err)
			}
			if len(s.Headers) > 0 {
				canonHeaders := make(map[string]string, len(s.Headers))
				for k, v := range s.Headers {
					tk := strings.TrimSpace(k)
					if tk == "" {
						return fmt.Errorf("mcp.servers[%s].headers: header name must not be empty", s.Name)
					}
					ck := http.CanonicalHeaderKey(tk)
					if _, dup := canonHeaders[ck]; dup {
						return fmt.Errorf("mcp.servers[%s].headers: duplicate header name %q (case-insensitive)", s.Name, ck)
					}
					canonHeaders[ck] = v
				}
				s.Headers = canonHeaders
			}
		default:
			return fmt.Errorf("mcp.servers[%s].transport must be \"stdio\" or \"http\", got %q", s.Name, s.Transport)
		}
	}
	if c.Tools.News.MaxItems < 1 {
		return fmt.Errorf("tools.news.max_items must be >= 1")
	}
	seenFeeds := make(map[string]struct{}, len(c.Tools.News.Feeds))
	for i := range c.Tools.News.Feeds {
		f := strings.TrimSpace(c.Tools.News.Feeds[i])
		if f == "" {
			return fmt.Errorf("tools.news.feeds[%d] must not be empty", i)
		}
		if err := validateHTTPURL(f); err != nil {
			return fmt.Errorf("tools.news.feeds[%d]: %w", i, err)
		}
		if _, dup := seenFeeds[f]; dup {
			return fmt.Errorf("duplicate news feed URL %q", f)
		}
		seenFeeds[f] = struct{}{}
		c.Tools.News.Feeds[i] = f
	}
	c.Tools.Search.Provider = strings.ToLower(strings.TrimSpace(c.Tools.Search.Provider))
	switch c.Tools.Search.Provider {
	case "", "tavily":
	case "yandex":
		if strings.TrimSpace(c.Tools.Search.APIKey) == "" {
			return fmt.Errorf("tools.search.api_key is required when tools.search.provider is \"yandex\"")
		}
		if strings.TrimSpace(c.Tools.Search.FolderID) == "" {
			return fmt.Errorf("tools.search.folder_id is required when tools.search.provider is \"yandex\"")
		}
	default:
		return fmt.Errorf("tools.search.provider must be \"\", \"tavily\" or \"yandex\", got %q", c.Tools.Search.Provider)
	}
	if bu := strings.TrimSpace(c.Tools.Search.BaseURL); bu != "" {
		if err := validateHTTPURL(bu); err != nil {
			return fmt.Errorf("tools.search.base_url: %w", err)
		}
		c.Tools.Search.BaseURL = bu
	}
	if c.Media.MaxMinutes < 0 || c.Media.StreamTimeout.D() < 0 {
		return fmt.Errorf("media limits must be non-negative")
	}
	if c.Media.Enabled {
		if c.Media.MaxMinutes <= 0 {
			return fmt.Errorf("media.max_minutes must be > 0 when media.enabled is true")
		}
		if c.Media.StreamTimeout.D() <= 0 {
			return fmt.Errorf("media.stream_timeout must be > 0 when media.enabled is true")
		}
	}
	seenStations := make(map[string]struct{}, len(c.Media.Stations))
	for i := range c.Media.Stations {
		st := &c.Media.Stations[i]
		st.ID = strings.TrimSpace(st.ID)
		st.Name = strings.TrimSpace(st.Name)
		st.URL = strings.TrimSpace(st.URL)
		if !stationIDRe.MatchString(st.ID) {
			return fmt.Errorf("media.stations[%d].id must match ^[a-zA-Z0-9_-]{1,64}$", i)
		}
		if _, dup := seenStations[st.ID]; dup {
			return fmt.Errorf("duplicate media station id %q", st.ID)
		}
		seenStations[st.ID] = struct{}{}
		if st.Name == "" {
			return fmt.Errorf("media.stations[%s].name is required", st.ID)
		}
		if err := validateHTTPURL(st.URL); err != nil {
			return fmt.Errorf("media.stations[%s].url: %w", st.ID, err)
		}
		if len(st.Aliases) > 0 {
			cleaned := make([]string, 0, len(st.Aliases))
			seenAlias := make(map[string]struct{}, len(st.Aliases))
			for _, a := range st.Aliases {
				a = strings.TrimSpace(a)
				if a == "" {
					continue
				}
				la := strings.ToLower(a)
				if _, dup := seenAlias[la]; dup {
					continue
				}
				seenAlias[la] = struct{}{}
				cleaned = append(cleaned, a)
			}
			st.Aliases = cleaned
		}
	}
	if c.Observability.Enabled {
		if c.Observability.RetentionDays < 1 {
			return fmt.Errorf("observability.retention_days must be >= 1")
		}
		if c.Observability.MaxBytes < 1024*1024 {
			return fmt.Errorf("observability.max_bytes must be >= 1048576")
		}
		if c.Observability.FlushInterval.D() < 100*time.Millisecond {
			return fmt.Errorf("observability.flush_interval must be >= 100ms")
		}
		if c.Observability.QueueSize < 64 {
			return fmt.Errorf("observability.queue_size must be >= 64")
		}
	}
	if c.Notify.TTL.D() < 5*time.Second {
		return fmt.Errorf("notify.ttl must be >= 5s")
	}
	if c.Notify.MaxClips < 1 {
		return fmt.Errorf("notify.max_clips must be >= 1")
	}
	if c.Notify.MaxBytes < 65536 {
		return fmt.Errorf("notify.max_bytes must be >= 65536")
	}
	if c.Notify.MaxClipBytes < 4096 || c.Notify.MaxClipBytes > c.Notify.MaxBytes {
		return fmt.Errorf("notify.max_clip_bytes must be in [4096, notify.max_bytes]")
	}
	if c.Notify.SampleRate != 16000 && c.Notify.SampleRate != 24000 {
		return fmt.Errorf("notify.sample_rate must be 16000 or 24000, got %d", c.Notify.SampleRate)
	}
	if c.GlyphPush.MaxGlyphs < 1 || c.GlyphPush.MaxGlyphs > 64 {
		return fmt.Errorf("glyph_push.max_glyphs must be in [1, 64], got %d", c.GlyphPush.MaxGlyphs)
	}
	if c.GlyphPush.MaxBitmapBytes < 1 || c.GlyphPush.MaxBitmapBytes > 65536 {
		return fmt.Errorf("glyph_push.max_bitmap_bytes must be in [1, 65536], got %d", c.GlyphPush.MaxBitmapBytes)
	}
	if c.GlyphPush.Enabled {
		if len(c.GlyphPush.Manifests) == 0 {
			return fmt.Errorf("glyph_push.manifests is required when glyph_push.enabled is true")
		}
		for i, m := range c.GlyphPush.Manifests {
			m = strings.TrimSpace(m)
			if m == "" {
				return fmt.Errorf("glyph_push.manifests[%d] must not be empty", i)
			}
			c.GlyphPush.Manifests[i] = m
		}
	}
	c.OTA.StorageDir = strings.TrimSpace(c.OTA.StorageDir)
	if c.OTA.StorageDir == "" {
		return fmt.Errorf("ota.storage_dir is required")
	}
	const (
		minOTABinBytes = 64 * 1024
		maxOTABinBytes = 32 * 1024 * 1024
	)
	if c.OTA.MaxFirmwareBytes < minOTABinBytes || c.OTA.MaxFirmwareBytes > maxOTABinBytes {
		return fmt.Errorf("ota.max_firmware_bytes must be in [%d, %d], got %d", minOTABinBytes, maxOTABinBytes, c.OTA.MaxFirmwareBytes)
	}
	if c.OTA.MaxAssetBytes < minOTABinBytes || c.OTA.MaxAssetBytes > maxOTABinBytes {
		return fmt.Errorf("ota.max_asset_bytes must be in [%d, %d], got %d", minOTABinBytes, maxOTABinBytes, c.OTA.MaxAssetBytes)
	}
	minStorage := c.OTA.MaxFirmwareBytes
	if c.OTA.MaxAssetBytes > minStorage {
		minStorage = c.OTA.MaxAssetBytes
	}
	if c.OTA.MaxStorageBytes < minStorage {
		return fmt.Errorf("ota.max_storage_bytes must be >= max(ota.max_firmware_bytes, ota.max_asset_bytes) (%d), got %d", minStorage, c.OTA.MaxStorageBytes)
	}
	c.OTA.Activation.Mode = strings.ToLower(strings.TrimSpace(c.OTA.Activation.Mode))
	if c.OTA.Activation.Mode == "" {
		c.OTA.Activation.Mode = "code"
	}
	switch c.OTA.Activation.Mode {
	case "code", "hmac_auto", "strict_v2":
	default:
		return fmt.Errorf("ota.activation.mode must be \"code\", \"hmac_auto\" or \"strict_v2\", got %q", c.OTA.Activation.Mode)
	}
	if c.OTA.Activation.CodeTTL.D() < 30*time.Second {
		return fmt.Errorf("ota.activation.code_ttl must be >= 30s, got %s", c.OTA.Activation.CodeTTL.D())
	}
	if c.OTA.Activation.MaxPending < 1 {
		return fmt.Errorf("ota.activation.max_pending must be >= 1, got %d", c.OTA.Activation.MaxPending)
	}
	if c.MQTTUDP.Enabled {
		for name, addr := range map[string]string{"mqttudp.mqtt_listen": c.MQTTUDP.MQTTListen, "mqttudp.udp_listen": c.MQTTUDP.UDPListen} {
			if _, _, err := net.SplitHostPort(addr); err != nil {
				return fmt.Errorf("%s: invalid address %q: %w", name, addr, err)
			}
		}
		if c.MQTTUDP.MQTTExternalPort <= 0 || c.MQTTUDP.UDPExternalPort <= 0 {
			return fmt.Errorf("mqttudp external ports must be > 0")
		}
	}
	if c.Log.Level == "" {
		c.Log.Level = "info"
	}
	if c.Log.Format != "text" && c.Log.Format != "json" {
		return fmt.Errorf("log.format must be \"text\" or \"json\"")
	}
	return nil
}

// Masked returns a YAML-map representation with secrets replaced by "***".
func (c *Config) Masked() map[string]any {
	raw, _ := yaml.Marshal(c)
	var m map[string]any
	_ = yaml.Unmarshal(raw, &m)
	maskMap(m)
	return m
}

func maskMap(m map[string]any) {
	for k, v := range m {
		lk := strings.ToLower(k)
		isSecret := strings.Contains(lk, "secret") || strings.Contains(lk, "token") ||
			strings.Contains(lk, "api_key") || strings.Contains(lk, "signature_key") ||
			strings.Contains(lk, "master_key") || strings.Contains(lk, "hmac_key") || strings.Contains(lk, "password")
		maskAllValues := lk == "env" || lk == "headers" || lk == "extra_headers"
		switch tv := v.(type) {
		case map[string]any:
			if maskAllValues {
				maskAllStrings(tv)
			} else {
				maskMap(tv)
			}
		case []any:
			maskSlice(tv)
		case string:
			if isSecret && tv != "" {
				m[k] = "***"
			}
		}
	}
}

func maskAllStrings(m map[string]any) {
	for k, v := range m {
		switch tv := v.(type) {
		case map[string]any:
			maskAllStrings(tv)
		case []any:
			maskSlice(tv)
		case string:
			if tv != "" {
				m[k] = "***"
			}
		}
	}
}

func maskSlice(s []any) {
	for _, elem := range s {
		switch tv := elem.(type) {
		case map[string]any:
			maskMap(tv)
		case []any:
			maskSlice(tv)
		}
	}
}
