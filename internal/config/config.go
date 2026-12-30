package config

import (
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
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

type AdminConfig struct {
	Enabled bool   `yaml:"enabled"`
	Token   string `yaml:"token"`
}

// AdminEnabled reports whether the built-in admin UI/API is enabled.
func (c *Config) AdminEnabled() bool {
	return c.Admin.Enabled && strings.TrimSpace(c.Admin.Token) != ""
}

type Config struct {
	Server  ServerConfig  `yaml:"server"`
	Admin   AdminConfig   `yaml:"admin"`
	Chat    ChatConfig    `yaml:"chat"`
	VAD     VADConfig     `yaml:"vad"`
	ASR     ASRConfig     `yaml:"asr"`
	LLM     LLMConfig     `yaml:"llm"`
	TTS     TTSConfig     `yaml:"tts"`
	MQTTUDP MQTTUDPConfig `yaml:"mqttudp"`
	Log     LogConfig     `yaml:"log"`
}

type ServerConfig struct {
	HTTPListen     string     `yaml:"http_listen"`
	WSListen       string     `yaml:"ws_listen"`
	PublicWSURL    string     `yaml:"public_ws_url"`
	TimezoneOffset int        `yaml:"timezone_offset"`
	Auth           AuthConfig `yaml:"auth"`
}

type AuthConfig struct {
	Enabled        bool     `yaml:"enabled"`
	Secret         string   `yaml:"secret"`
	ExpireSeconds  int      `yaml:"expire_seconds"`
	AllowedDevices []string `yaml:"allowed_devices"`
}

// HasAllowedDevice reports whether device is in the whitelist.
func (a AuthConfig) HasAllowedDevice(deviceID string) bool {
	for _, d := range a.AllowedDevices {
		if d == deviceID {
			return true
		}
	}
	return false
}

type ChatConfig struct {
	SystemPrompt       string   `yaml:"system_prompt"`
	CleanTTSText       bool     `yaml:"clean_tts_text"` // strip emoji/markdown/stage directions before TTS and in assistant history
	BargeIn            string   `yaml:"barge_in"`       // asr | none
	IdleTimeout        Duration `yaml:"idle_timeout"`
	ASRTimeout         Duration `yaml:"asr_timeout"`
	LLMTimeout         Duration `yaml:"llm_timeout"`
	TTSTimeout         Duration `yaml:"tts_timeout"`
	MaxHistoryMessages int      `yaml:"max_history_messages"`
	MaxHistoryChars    int      `yaml:"max_history_chars"`
	HistoryDir         string   `yaml:"history_dir"`
	RegistryFile       string   `yaml:"registry_file"`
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

type LogConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"` // text | json
}

// Default returns a config with sane defaults (all-API providers).
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			HTTPListen:     "0.0.0.0:8003",
			WSListen:       "0.0.0.0:8000",
			TimezoneOffset: 8,
			Auth:           AuthConfig{ExpireSeconds: 2592000},
		},
		Chat: ChatConfig{
			SystemPrompt:       "You are a friendly voice assistant. Reply briefly (1-2 sentences) in the user's language using plain speakable text only: no emojis, markdown, lists, asterisks, or action/emotion notes in parentheses. Never say you are a text model. If the question is unclear, ask a short clarifying question.",
			CleanTTSText:       true,
			BargeIn:            "asr",
			IdleTimeout:        Duration(120 * time.Second),
			ASRTimeout:         Duration(30 * time.Second),
			LLMTimeout:         Duration(60 * time.Second),
			TTSTimeout:         Duration(30 * time.Second),
			MaxHistoryMessages: 20,
			MaxHistoryChars:    4000,
			HistoryDir:         "data/devices",
			RegistryFile:       "data/devices/registry.json",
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
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg := Default()
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	applyEnv(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func applyEnv(c *Config) {
	set := func(dst *string, key string) {
		if v := os.Getenv(key); v != "" {
			*dst = v
		}
	}
	set(&c.Server.Auth.Secret, "XIAOZHI_SERVER_AUTH_SECRET")
	set(&c.ASR.OpenAIHTTP.BaseURL, "XIAOZHI_ASR_BASE_URL")
	set(&c.ASR.OpenAIHTTP.APIKey, "XIAOZHI_ASR_API_KEY")
	set(&c.ASR.OpenAIHTTP.Model, "XIAOZHI_ASR_MODEL")
	set(&c.ASR.OpenAIHTTP.Language, "XIAOZHI_ASR_LANGUAGE")
	set(&c.LLM.OpenAI.APIKey, "XIAOZHI_LLM_API_KEY")
	set(&c.TTS.OpenAI.APIKey, "XIAOZHI_TTS_API_KEY")
	set(&c.MQTTUDP.SignatureKey, "XIAOZHI_MQTT_SIGNATURE_KEY")
	set(&c.Admin.Token, "XIAOZHI_ADMIN_TOKEN")
}

// Validate checks configuration invariants.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.Server.HTTPListen) == "" {
		return fmt.Errorf("server.http_listen is required")
	}
	if strings.TrimSpace(c.Server.WSListen) == "" {
		return fmt.Errorf("server.ws_listen is required")
	}
	if c.Server.Auth.Enabled && strings.TrimSpace(c.Server.Auth.Secret) == "" {
		return fmt.Errorf("server.auth.secret is required when server.auth.enabled is true")
	}
	if c.Chat.BargeIn != "asr" && c.Chat.BargeIn != "none" {
		return fmt.Errorf("chat.barge_in must be \"asr\" or \"none\", got %q", c.Chat.BargeIn)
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
			strings.Contains(lk, "api_key") || strings.Contains(lk, "signature_key") || strings.Contains(lk, "password")
		switch tv := v.(type) {
		case map[string]any:
			maskMap(tv)
		case string:
			if isSecret && tv != "" {
				m[k] = "***"
			}
		}
	}
}
