package settings

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"gopkg.in/yaml.v3"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

// Load reads defaults -> base YAML -> overlay -> env -> validate and computes revision and provenance.
func Load(basePath string) (*Loaded, error) {
	baseCfg, baseRaw, err := config.ReadBase(basePath)
	if err != nil {
		return nil, err
	}
	settingsPath := baseCfg.Admin.SettingsFile
	if settingsPath == "" {
		settingsPath = "data/admin/settings.yaml"
	}

	var ov *Overlay
	var ovRaw []byte
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, &CorruptOverlayError{Path: settingsPath, Err: err}
		}
		ov = &Overlay{Version: CurrentOverlayVersion}
	} else {
		ovRaw = raw
		var parsed Overlay
		if err := yaml.Unmarshal(raw, &parsed); err != nil {
			return nil, &CorruptOverlayError{Path: settingsPath, Err: err}
		}
		if parsed.Version == 0 {
			parsed.Version = CurrentOverlayVersion
		}
		if parsed.Version != CurrentOverlayVersion {
			return nil, &CorruptOverlayError{Path: settingsPath, Err: fmt.Errorf("unsupported version %d (expected %d)", parsed.Version, CurrentOverlayVersion)}
		}
		ov = &parsed
	}

	merged, serverSources, overlaid, err := mergeOverlay(baseCfg, ov)
	if err != nil {
		return nil, err
	}

	// Track which base YAML fields differ from defaults for provenance.
	def := config.Default()
	baseEffective := cloneConfig(baseCfg)
	config.ApplyEnv(baseEffective)

	envLocked := config.ApplyEnv(merged)
	if err := merged.Validate(); err != nil {
		return nil, err
	}

	prov := buildProvenance(def, baseCfg, merged, overlaid, envLocked)
	_ = serverSources

	rev := computeRevision(baseRaw, ovRaw, envLocked, merged)
	return &Loaded{
		BasePath:      basePath,
		SettingsPath:  settingsPath,
		BaseRaw:       baseRaw,
		OverlayRaw:    ovRaw,
		BaseCfg:       baseCfg,
		BaseEffective: baseEffective,
		Overlay:       ov,
		Cfg:           merged,
		EnvLocked:     envLocked,
		Provenance:    prov,
		Revision:      rev,
	}, nil
}

// WriteOverlay atomically writes the overlay YAML to path (0600, tmp+fsync+rename).
func WriteOverlay(path string, ov *Overlay) error {
	_, err := WriteOverlayBytes(path, ov)
	return err
}

// WriteOverlayBytes atomically writes the overlay YAML to path (0600, tmp+fsync+rename)
// and returns the exact serialized YAML bytes written to disk.
func WriteOverlayBytes(path string, ov *Overlay) ([]byte, error) {
	if ov == nil {
		ov = &Overlay{Version: CurrentOverlayVersion}
	}
	ov.Version = CurrentOverlayVersion
	pruneEmptyOverlay(ov)

	data, err := yaml.Marshal(ov)
	if err != nil {
		return nil, fmt.Errorf("marshal settings overlay: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create settings dir: %w", err)
	}
	f, err := os.CreateTemp(dir, ".settings-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("create temp settings file: %w", err)
	}
	tmp := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		return nil, fmt.Errorf("chmod temp settings file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return nil, fmt.Errorf("write temp settings file: %w", err)
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return nil, fmt.Errorf("sync temp settings file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("close temp settings file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("rename settings overlay: %w", err)
	}
	return data, nil
}

// BuildLoadedFrom constructs a consistent Loaded snapshot from an already-written overlay
// and prepared config so revision, provenance, and runtime dependencies always match.
func BuildLoadedFrom(base *Loaded, ov *Overlay, ovRaw []byte, mergedCfg *config.Config) *Loaded {
	cpOv := cloneOverlay(ov)
	pruneEmptyOverlay(cpOv)
	cpCfg := cloneConfig(mergedCfg)
	_, _, overlaid, _ := mergeOverlay(base.BaseCfg, cpOv)
	def := config.Default()
	envLocked := config.ApplyEnv(cpCfg)
	baseRaw := append([]byte(nil), base.BaseRaw...)
	ovRawCopy := append([]byte(nil), ovRaw...)
	prov := buildProvenance(def, base.BaseCfg, cpCfg, overlaid, envLocked)
	rev := computeRevision(baseRaw, ovRawCopy, envLocked, cpCfg)
	return &Loaded{
		BasePath:      base.BasePath,
		SettingsPath:  base.SettingsPath,
		BaseRaw:       baseRaw,
		OverlayRaw:    ovRawCopy,
		BaseCfg:       base.BaseCfg,
		BaseEffective: base.BaseEffective,
		Overlay:       cpOv,
		Cfg:           cpCfg,
		EnvLocked:     envLocked,
		Provenance:    prov,
		Revision:      rev,
	}
}

func computeRevision(baseRaw, ovRaw []byte, envLocked map[string]bool, cfg *config.Config) string {
	h := sha256.New()
	h.Write([]byte("base:"))
	h.Write(baseRaw)
	h.Write([]byte("\noverlay:"))
	h.Write(ovRaw)
	h.Write([]byte("\nenv:"))
	keys := make([]string, 0, len(envLocked))
	for k := range envLocked {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte("="))
		switch k {
		case "tools.search.api_key":
			h.Write([]byte(cfg.Tools.Search.APIKey))
		case "tools.search.folder_id":
			h.Write([]byte(cfg.Tools.Search.FolderID))
		case "admin.token":
			h.Write([]byte(cfg.Admin.Token))
		case "server.auth.secret":
			h.Write([]byte(cfg.Server.Auth.Secret))
		case "asr.openai_http.base_url":
			h.Write([]byte(cfg.ASR.OpenAIHTTP.BaseURL))
		case "asr.openai_http.api_key":
			h.Write([]byte(cfg.ASR.OpenAIHTTP.APIKey))
		case "asr.openai_http.model":
			h.Write([]byte(cfg.ASR.OpenAIHTTP.Model))
		case "asr.openai_http.language":
			h.Write([]byte(cfg.ASR.OpenAIHTTP.Language))
		case "llm.openai.api_key":
			h.Write([]byte(cfg.LLM.OpenAI.APIKey))
		case "vision.openai.api_key":
			h.Write([]byte(cfg.Vision.OpenAI.APIKey))
		case "tts.openai.api_key":
			h.Write([]byte(cfg.TTS.OpenAI.APIKey))
		case "mqttudp.signature_key":
			h.Write([]byte(cfg.MQTTUDP.SignatureKey))
		case "ota.activation.hmac_master_key":
			h.Write([]byte(cfg.OTA.Activation.HMACMasterKey))
		}
		h.Write([]byte(";"))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func buildProvenance(def, base, eff *config.Config, overlaid, envLocked map[string]bool) map[string]FieldMeta {
	p := map[string]FieldMeta{}
	add := func(field, applicability string, isSecret, secretSet, sameAsDefault bool) {
		origin := "default"
		if !sameAsDefault {
			origin = "yaml"
		}
		if overlaid[field] {
			origin = "overlay"
		}
		if envLocked[field] {
			origin = "env"
		}
		fm := FieldMeta{
			Origin:        origin,
			EnvLocked:     envLocked[field],
			Applicability: applicability,
		}
		if isSecret {
			ss := secretSet
			fm.SecretSet = &ss
		}
		p[field] = fm
	}

	// Editable Q1 fields (new_sessions)
	add("mcp.enabled", "new_sessions", false, false, base.MCP.Enabled == def.MCP.Enabled)
	add("mcp.max_rounds", "new_sessions", false, false, base.MCP.MaxRounds == def.MCP.MaxRounds)
	add("mcp.tool_timeout", "new_sessions", false, false, base.MCP.ToolTimeout == def.MCP.ToolTimeout)
	add("mcp.confirm_timeout", "new_sessions", false, false, base.MCP.ConfirmTimeout == def.MCP.ConfirmTimeout)
	add("mcp.result_max_bytes", "new_sessions", false, false, base.MCP.ResultMaxBytes == def.MCP.ResultMaxBytes)
	add("mcp.allowed_tools", "new_sessions", false, false, len(base.MCP.AllowedTools) == len(def.MCP.AllowedTools))
	add("mcp.confirm_tools", "new_sessions", false, false, len(base.MCP.ConfirmTools) == len(def.MCP.ConfirmTools))
	add("mcp.device.enabled", "new_sessions", false, false, base.MCP.Device.Enabled == def.MCP.Device.Enabled)
	add("mcp.device.timeout", "new_sessions", false, false, base.MCP.Device.Timeout == def.MCP.Device.Timeout)
	add("mcp.device.allow_firmware_tools", "new_sessions", false, false, base.MCP.Device.AllowFirmwareTools == def.MCP.Device.AllowFirmwareTools)
	add("vision.enabled", "new_sessions", false, false, base.Vision.Enabled == def.Vision.Enabled)
	add("vision.provider", "new_sessions", false, false, base.Vision.Provider == def.Vision.Provider)
	add("vision.public_url", "new_sessions", false, false, base.Vision.PublicURL == def.Vision.PublicURL)
	add("vision.external_url", "new_sessions", false, false, base.Vision.ExternalURL == def.Vision.ExternalURL)
	add("vision.external_token", "new_sessions", true, eff.Vision.ExternalToken != "", base.Vision.ExternalToken == def.Vision.ExternalToken)
	add("vision.max_image_bytes", "new_sessions", false, false, base.Vision.MaxImageBytes == def.Vision.MaxImageBytes)
	add("vision.max_concurrency", "new_sessions", false, false, base.Vision.MaxConcurrency == def.Vision.MaxConcurrency)
	add("vision.timeout", "new_sessions", false, false, base.Vision.Timeout == def.Vision.Timeout)
	add("vision.system_prompt", "new_sessions", false, false, base.Vision.SystemPrompt == def.Vision.SystemPrompt)
	add("vision.allow_private_endpoints", "new_sessions", false, false, base.Vision.AllowPrivateEndpoints == def.Vision.AllowPrivateEndpoints)
	add("vision.allowed_private_hosts", "new_sessions", false, false, len(base.Vision.AllowedPrivateHosts) == len(def.Vision.AllowedPrivateHosts))
	add("vision.openai.base_url", "new_sessions", false, false, base.Vision.OpenAI.BaseURL == def.Vision.OpenAI.BaseURL)
	add("vision.openai.api_key", "new_sessions", true, eff.Vision.OpenAI.APIKey != "", base.Vision.OpenAI.APIKey == def.Vision.OpenAI.APIKey)
	add("vision.openai.model", "new_sessions", false, false, base.Vision.OpenAI.Model == def.Vision.OpenAI.Model)
	add("vision.openai.max_tokens", "new_sessions", false, false, base.Vision.OpenAI.MaxTokens == def.Vision.OpenAI.MaxTokens)
	add("vision.openai.temperature", "new_sessions", false, false, base.Vision.OpenAI.Temperature == def.Vision.OpenAI.Temperature)
	add("vision.openai.extra_headers", "new_sessions", false, false, len(base.Vision.OpenAI.ExtraHeaders) == len(def.Vision.OpenAI.ExtraHeaders))
	add("mcp.allow_private_endpoints", "new_sessions", false, false, base.MCP.AllowPrivateEndpoints == def.MCP.AllowPrivateEndpoints)
	add("tools.weather.default_city", "new_sessions", false, false, base.Tools.Weather.DefaultCity == def.Tools.Weather.DefaultCity)
	add("tools.news.feeds", "new_sessions", false, false, len(base.Tools.News.Feeds) == len(def.Tools.News.Feeds))
	add("tools.news.max_items", "new_sessions", false, false, base.Tools.News.MaxItems == def.Tools.News.MaxItems)
	add("tools.search.provider", "new_sessions", false, false, base.Tools.Search.Provider == def.Tools.Search.Provider)
	add("tools.search.api_key", "new_sessions", true, eff.Tools.Search.APIKey != "", base.Tools.Search.APIKey == def.Tools.Search.APIKey)
	add("tools.search.folder_id", "new_sessions", false, false, base.Tools.Search.FolderID == def.Tools.Search.FolderID)
	add("tools.search.base_url", "new_sessions", false, false, base.Tools.Search.BaseURL == def.Tools.Search.BaseURL)
	add("tools.search.allow_private_endpoints", "new_sessions", false, false, base.Tools.Search.AllowPrivateEndpoints == def.Tools.Search.AllowPrivateEndpoints)
	add("media.enabled", "new_sessions", false, false, base.Media.Enabled == def.Media.Enabled)
	add("media.max_minutes", "new_sessions", false, false, base.Media.MaxMinutes == def.Media.MaxMinutes)
	add("media.stream_timeout", "new_sessions", false, false, base.Media.StreamTimeout == def.Media.StreamTimeout)
	add("media.allow_private_streams", "new_sessions", false, false, base.Media.AllowPrivateStreams == def.Media.AllowPrivateStreams)
	add("media.radio_browser_enabled", "new_sessions", false, false, base.Media.RadioBrowserEnabled == def.Media.RadioBrowserEnabled)
	add("media.stations", "new_sessions", false, false, len(base.Media.Stations) == len(def.Media.Stations))

	// Track MCP server overlay overrides so UI can offer Reset to YAML for patched YAML servers.
	for k := range overlaid {
		if len(k) > len("mcp.servers.") && k[:len("mcp.servers.")] == "mcp.servers." {
			add(k, "new_sessions", false, false, true)
		}
	}

	// Read-only sections metadata (server, admin, chat, vad, asr, llm, tts, mqttudp, observability, log)
	add("log.level", "immediate_global", false, false, base.Log.Level == def.Log.Level)
	add("log.format", "new_sessions", false, false, base.Log.Format == def.Log.Format)
	add("server.http_listen", "restart_required", false, false, base.Server.HTTPListen == def.Server.HTTPListen)
	add("server.ws_listen", "restart_required", false, false, base.Server.WSListen == def.Server.WSListen)
	add("server.public_ws_url", "restart_required", false, false, base.Server.PublicWSURL == def.Server.PublicWSURL)
	add("server.public_http_url", "immediate_global", false, false, base.Server.PublicHTTPURL == def.Server.PublicHTTPURL)
	add("server.timezone_offset", "new_sessions", false, false, base.Server.TimezoneOffset == def.Server.TimezoneOffset)
	add("server.ws_protocol_version", "new_sessions", false, false, base.Server.WSProtocolVersion == def.Server.WSProtocolVersion)
	add("server.auth.enabled", "new_sessions", false, false, base.Server.Auth.Enabled == def.Server.Auth.Enabled)
	add("server.auth.secret", "restart_required", true, eff.Server.Auth.Secret != "", base.Server.Auth.Secret == def.Server.Auth.Secret)
	add("server.auth.expire_seconds", "new_sessions", false, false, base.Server.Auth.ExpireSeconds == def.Server.Auth.ExpireSeconds)
	add("server.auth.allowed_devices", "new_sessions", false, false, len(base.Server.Auth.AllowedDevices) == len(def.Server.Auth.AllowedDevices))
	add("admin.enabled", "restart_required", false, false, base.Admin.Enabled == def.Admin.Enabled)
	add("admin.token", "restart_required", true, eff.Admin.Token != "", base.Admin.Token == def.Admin.Token)
	add("admin.settings_file", "restart_required", false, false, base.Admin.SettingsFile == def.Admin.SettingsFile)
	add("chat.system_prompt", "new_sessions", false, false, base.Chat.SystemPrompt == def.Chat.SystemPrompt)
	add("chat.clean_tts_text", "new_sessions", false, false, base.Chat.CleanTTSText == def.Chat.CleanTTSText)
	add("chat.barge_in", "new_sessions", false, false, base.Chat.BargeIn == def.Chat.BargeIn)
	add("chat.abort_late_window", "new_sessions", false, false, base.Chat.AbortLateWindow == def.Chat.AbortLateWindow)
	add("chat.emotions.enabled", "new_sessions", false, false, base.Chat.Emotions.Enabled == def.Chat.Emotions.Enabled)
	add("chat.wake_word.mode", "new_sessions", false, false, base.Chat.WakeWord.Mode == def.Chat.WakeWord.Mode)
	add("chat.wake_word.phrases", "new_sessions", false, false, len(base.Chat.WakeWord.Phrases) == len(def.Chat.WakeWord.Phrases))
	add("chat.wake_word.reply_text", "new_sessions", false, false, base.Chat.WakeWord.ReplyText == def.Chat.WakeWord.ReplyText)
	add("chat.wake_word.emotion", "new_sessions", false, false, base.Chat.WakeWord.Emotion == def.Chat.WakeWord.Emotion)
	add("chat.idle_timeout", "new_sessions", false, false, base.Chat.IdleTimeout == def.Chat.IdleTimeout)
	add("chat.asr_timeout", "new_sessions", false, false, base.Chat.ASRTimeout == def.Chat.ASRTimeout)
	add("chat.llm_timeout", "new_sessions", false, false, base.Chat.LLMTimeout == def.Chat.LLMTimeout)
	add("chat.tts_timeout", "new_sessions", false, false, base.Chat.TTSTimeout == def.Chat.TTSTimeout)
	add("chat.max_history_messages", "new_sessions", false, false, base.Chat.MaxHistoryMessages == def.Chat.MaxHistoryMessages)
	add("chat.max_history_chars", "new_sessions", false, false, base.Chat.MaxHistoryChars == def.Chat.MaxHistoryChars)
	add("chat.history_dir", "restart_required", false, false, base.Chat.HistoryDir == def.Chat.HistoryDir)
	add("chat.registry_file", "restart_required", false, false, base.Chat.RegistryFile == def.Chat.RegistryFile)
	add("audio.output_sample_rate", "new_sessions", false, false, base.Audio.OutputSampleRate == def.Audio.OutputSampleRate)
	add("audio.frame_duration_ms", "new_sessions", false, false, base.Audio.FrameDurationMS == def.Audio.FrameDurationMS)
	add("audio.opus_bitrate", "new_sessions", false, false, base.Audio.OpusBitrate == def.Audio.OpusBitrate)
	add("audio.aec.enabled", "new_sessions", false, false, base.Audio.AEC.Enabled == def.Audio.AEC.Enabled)
	add("audio.aec.filter_length_ms", "new_sessions", false, false, base.Audio.AEC.FilterLengthMS == def.Audio.AEC.FilterLengthMS)
	add("audio.aec.step_size", "new_sessions", false, false, base.Audio.AEC.StepSize == def.Audio.AEC.StepSize)
	add("audio.aec.suppress_db", "new_sessions", false, false, base.Audio.AEC.SuppressDB == def.Audio.AEC.SuppressDB)
	add("vad.provider", "new_sessions", false, false, base.VAD.Provider == def.VAD.Provider)
	add("vad.energy.threshold", "new_sessions", false, false, base.VAD.Energy.Threshold == def.VAD.Energy.Threshold)
	add("vad.energy.speech_frames", "new_sessions", false, false, base.VAD.Energy.SpeechFrames == def.VAD.Energy.SpeechFrames)
	add("vad.energy.silence_frames", "new_sessions", false, false, base.VAD.Energy.SilenceFrames == def.VAD.Energy.SilenceFrames)
	add("vad.energy.pre_roll_frames", "new_sessions", false, false, base.VAD.Energy.PreRollFrames == def.VAD.Energy.PreRollFrames)
	add("vad.energy.min_utterance_ms", "new_sessions", false, false, base.VAD.Energy.MinUtteranceMs == def.VAD.Energy.MinUtteranceMs)
	add("asr.provider", "new_sessions", false, false, base.ASR.Provider == def.ASR.Provider)
	add("asr.openai_http.base_url", "new_sessions", false, false, base.ASR.OpenAIHTTP.BaseURL == def.ASR.OpenAIHTTP.BaseURL)
	add("asr.openai_http.api_key", "new_sessions", true, eff.ASR.OpenAIHTTP.APIKey != "", base.ASR.OpenAIHTTP.APIKey == def.ASR.OpenAIHTTP.APIKey)
	add("asr.openai_http.model", "new_sessions", false, false, base.ASR.OpenAIHTTP.Model == def.ASR.OpenAIHTTP.Model)
	add("asr.openai_http.language", "new_sessions", false, false, base.ASR.OpenAIHTTP.Language == def.ASR.OpenAIHTTP.Language)
	add("asr.openai_http.timeout", "new_sessions", false, false, base.ASR.OpenAIHTTP.Timeout == def.ASR.OpenAIHTTP.Timeout)
	add("asr.funasr_ws.url", "new_sessions", false, false, base.ASR.FunASRWS.URL == def.ASR.FunASRWS.URL)
	add("asr.funasr_ws.api_key", "new_sessions", true, eff.ASR.FunASRWS.APIKey != "", base.ASR.FunASRWS.APIKey == def.ASR.FunASRWS.APIKey)
	add("asr.funasr_ws.timeout", "new_sessions", false, false, base.ASR.FunASRWS.Timeout == def.ASR.FunASRWS.Timeout)
	add("llm.provider", "new_sessions", false, false, base.LLM.Provider == def.LLM.Provider)
	add("llm.openai.base_url", "new_sessions", false, false, base.LLM.OpenAI.BaseURL == def.LLM.OpenAI.BaseURL)
	add("llm.openai.api_key", "new_sessions", true, eff.LLM.OpenAI.APIKey != "", base.LLM.OpenAI.APIKey == def.LLM.OpenAI.APIKey)
	add("llm.openai.model", "new_sessions", false, false, base.LLM.OpenAI.Model == def.LLM.OpenAI.Model)
	add("llm.openai.temperature", "new_sessions", false, false, base.LLM.OpenAI.Temperature == def.LLM.OpenAI.Temperature)
	add("llm.openai.max_tokens", "new_sessions", false, false, base.LLM.OpenAI.MaxTokens == def.LLM.OpenAI.MaxTokens)
	add("llm.openai.reasoning_effort", "new_sessions", false, false, base.LLM.OpenAI.ReasoningEffort == def.LLM.OpenAI.ReasoningEffort)
	add("llm.openai.timeout", "new_sessions", false, false, base.LLM.OpenAI.Timeout == def.LLM.OpenAI.Timeout)
	add("tts.provider", "new_sessions", false, false, base.TTS.Provider == def.TTS.Provider)
	add("tts.fallback_provider", "new_sessions", false, false, base.TTS.FallbackProvider == def.TTS.FallbackProvider)
	add("tts.edge.voice", "new_sessions", false, false, base.TTS.Edge.Voice == def.TTS.Edge.Voice)
	add("tts.edge.rate", "new_sessions", false, false, base.TTS.Edge.Rate == def.TTS.Edge.Rate)
	add("tts.edge.volume", "new_sessions", false, false, base.TTS.Edge.Volume == def.TTS.Edge.Volume)
	add("tts.edge.pitch", "new_sessions", false, false, base.TTS.Edge.Pitch == def.TTS.Edge.Pitch)
	add("tts.edge.connect_timeout", "new_sessions", false, false, base.TTS.Edge.ConnectTimeout == def.TTS.Edge.ConnectTimeout)
	add("tts.edge.receive_timeout", "new_sessions", false, false, base.TTS.Edge.ReceiveTimeout == def.TTS.Edge.ReceiveTimeout)
	add("tts.edge.max_concurrency", "new_sessions", false, false, base.TTS.Edge.MaxConcurrency == def.TTS.Edge.MaxConcurrency)
	add("tts.edge.max_retries", "new_sessions", false, false, base.TTS.Edge.MaxRetries == def.TTS.Edge.MaxRetries)
	add("tts.edge.retry_backoff", "new_sessions", false, false, base.TTS.Edge.RetryBackoff == def.TTS.Edge.RetryBackoff)
	add("tts.openai.base_url", "new_sessions", false, false, base.TTS.OpenAI.BaseURL == def.TTS.OpenAI.BaseURL)
	add("tts.openai.api_key", "new_sessions", true, eff.TTS.OpenAI.APIKey != "", base.TTS.OpenAI.APIKey == def.TTS.OpenAI.APIKey)
	add("tts.openai.model", "new_sessions", false, false, base.TTS.OpenAI.Model == def.TTS.OpenAI.Model)
	add("tts.openai.voice", "new_sessions", false, false, base.TTS.OpenAI.Voice == def.TTS.OpenAI.Voice)
	add("tts.openai.response_format", "new_sessions", false, false, base.TTS.OpenAI.ResponseFormat == def.TTS.OpenAI.ResponseFormat)
	add("tts.openai.timeout", "new_sessions", false, false, base.TTS.OpenAI.Timeout == def.TTS.OpenAI.Timeout)
	add("mqttudp.enabled", "restart_required", false, false, base.MQTTUDP.Enabled == def.MQTTUDP.Enabled)
	add("mqttudp.mqtt_listen", "restart_required", false, false, base.MQTTUDP.MQTTListen == def.MQTTUDP.MQTTListen)
	add("mqttudp.mqtt_external_host", "restart_required", false, false, base.MQTTUDP.MQTTExternalHost == def.MQTTUDP.MQTTExternalHost)
	add("mqttudp.mqtt_external_port", "restart_required", false, false, base.MQTTUDP.MQTTExternalPort == def.MQTTUDP.MQTTExternalPort)
	add("mqttudp.udp_listen", "restart_required", false, false, base.MQTTUDP.UDPListen == def.MQTTUDP.UDPListen)
	add("mqttudp.udp_external_host", "restart_required", false, false, base.MQTTUDP.UDPExternalHost == def.MQTTUDP.UDPExternalHost)
	add("mqttudp.udp_external_port", "restart_required", false, false, base.MQTTUDP.UDPExternalPort == def.MQTTUDP.UDPExternalPort)
	add("mqttudp.signature_key", "restart_required", true, eff.MQTTUDP.SignatureKey != "", base.MQTTUDP.SignatureKey == def.MQTTUDP.SignatureKey)
	add("mqttudp.udp_timeout", "new_sessions", false, false, base.MQTTUDP.UDPTimeout == def.MQTTUDP.UDPTimeout)
	add("mqttudp.udp_probe.enabled", "new_sessions", false, false, base.MQTTUDP.UDPProbe.Enabled == def.MQTTUDP.UDPProbe.Enabled)
	add("observability.enabled", "restart_required", false, false, base.Observability.Enabled == def.Observability.Enabled)
	add("observability.dir", "restart_required", false, false, base.Observability.Dir == def.Observability.Dir)
	add("observability.retention_days", "restart_required", false, false, base.Observability.RetentionDays == def.Observability.RetentionDays)
	add("observability.max_bytes", "restart_required", false, false, base.Observability.MaxBytes == def.Observability.MaxBytes)
	add("observability.flush_interval", "restart_required", false, false, base.Observability.FlushInterval == def.Observability.FlushInterval)
	add("observability.queue_size", "restart_required", false, false, base.Observability.QueueSize == def.Observability.QueueSize)
	add("notify.enabled", "immediate_global", false, false, base.Notify.Enabled == def.Notify.Enabled)
	add("notify.ttl", "immediate_global", false, false, base.Notify.TTL == def.Notify.TTL)
	add("notify.max_clips", "immediate_global", false, false, base.Notify.MaxClips == def.Notify.MaxClips)
	add("notify.max_bytes", "immediate_global", false, false, base.Notify.MaxBytes == def.Notify.MaxBytes)
	add("notify.max_clip_bytes", "immediate_global", false, false, base.Notify.MaxClipBytes == def.Notify.MaxClipBytes)
	add("notify.sample_rate", "immediate_global", false, false, base.Notify.SampleRate == def.Notify.SampleRate)
	add("glyph_push.enabled", "new_sessions", false, false, base.GlyphPush.Enabled == def.GlyphPush.Enabled)
	add("glyph_push.manifests", "new_sessions", false, false, len(base.GlyphPush.Manifests) == len(def.GlyphPush.Manifests))
	add("glyph_push.max_glyphs", "new_sessions", false, false, base.GlyphPush.MaxGlyphs == def.GlyphPush.MaxGlyphs)
	add("glyph_push.max_bitmap_bytes", "new_sessions", false, false, base.GlyphPush.MaxBitmapBytes == def.GlyphPush.MaxBitmapBytes)
	add("ota.storage_dir", "restart_required", false, false, base.OTA.StorageDir == def.OTA.StorageDir)
	add("ota.max_firmware_bytes", "immediate_global", false, false, base.OTA.MaxFirmwareBytes == def.OTA.MaxFirmwareBytes)
	add("ota.max_asset_bytes", "immediate_global", false, false, base.OTA.MaxAssetBytes == def.OTA.MaxAssetBytes)
	add("ota.max_storage_bytes", "immediate_global", false, false, base.OTA.MaxStorageBytes == def.OTA.MaxStorageBytes)
	add("ota.activation.enabled", "immediate_global", false, false, base.OTA.Activation.Enabled == def.OTA.Activation.Enabled)
	add("ota.activation.mode", "immediate_global", false, false, base.OTA.Activation.Mode == def.OTA.Activation.Mode)
	add("ota.activation.code_ttl", "immediate_global", false, false, base.OTA.Activation.CodeTTL == def.OTA.Activation.CodeTTL)
	add("ota.activation.max_pending", "immediate_global", false, false, base.OTA.Activation.MaxPending == def.OTA.Activation.MaxPending)
	add("ota.activation.enforce_transport", "immediate_global", false, false, base.OTA.Activation.EnforceTransport == def.OTA.Activation.EnforceTransport)
	add("ota.activation.hmac_master_key", "immediate_global", true, eff.OTA.Activation.HMACMasterKey != "", base.OTA.Activation.HMACMasterKey == def.OTA.Activation.HMACMasterKey)
	add("ota.activation.message_template", "immediate_global", false, false, base.OTA.Activation.MessageTemplate == def.OTA.Activation.MessageTemplate)
	return p
}

// BuildView builds a secret-free View DTO for GET /admin/api/settings.
func BuildView(loaded *Loaded, startupSnapshot map[string]any) View {
	c := loaded.Cfg
	_, serverSources, _, _ := mergeOverlay(loaded.BaseCfg, loaded.Overlay)

	servers := make([]MCPServerView, 0, len(c.MCP.Servers))
	for _, s := range c.MCP.Servers {
		src := serverSources[s.Name]
		if src == "" {
			src = "yaml"
		}
		envKeys := make([]string, 0, len(s.Env))
		for k := range s.Env {
			envKeys = append(envKeys, k)
		}
		sort.Strings(envKeys)
		hdrKeys := make([]string, 0, len(s.Headers))
		for k := range s.Headers {
			hdrKeys = append(hdrKeys, k)
		}
		sort.Strings(hdrKeys)
		ct := cloneStringSlice(s.ConfirmTools)
		if ct == nil {
			ct = []string{}
		}
		sv := MCPServerView{
			Name:         s.Name,
			Transport:    s.Transport,
			Enabled:      s.Enabled,
			ReadOnly:     s.Transport == "stdio",
			Source:       src,
			ConfirmTools: ct,
		}
		if s.Transport == "stdio" {
			sv.Command = s.Command
			sv.Args = cloneStringSlice(s.Args)
			sv.Cwd = s.Cwd
			sv.EnvKeys = envKeys
		} else {
			sv.URL = s.URL
			sv.HeaderKeys = hdrKeys
		}
		servers = append(servers, sv)
	}

	allowed := cloneStringSlice(c.MCP.AllowedTools)
	if allowed == nil {
		allowed = []string{}
	}
	confirm := cloneStringSlice(c.MCP.ConfirmTools)
	if confirm == nil {
		confirm = []string{}
	}
	privHosts := cloneStringSlice(c.MCP.AllowedPrivateHosts)
	if privHosts == nil {
		privHosts = []string{}
	}
	searchPrivHosts := cloneStringSlice(c.Tools.Search.AllowedPrivateHosts)
	if searchPrivHosts == nil {
		searchPrivHosts = []string{}
	}
	feeds := cloneStringSlice(c.Tools.News.Feeds)
	if feeds == nil {
		feeds = []string{}
	}
	stations := cloneStations(c.Media.Stations)
	if stations == nil {
		stations = []config.RadioStationConfig{}
	}

	return View{
		Revision:         loaded.Revision,
		SettingsFile:     loaded.SettingsPath,
		EditableSections: []string{"mcp", "tools", "media"},
		MCP: MCPView{
			Enabled:               c.MCP.Enabled,
			MaxRounds:             c.MCP.MaxRounds,
			ToolTimeout:           c.MCP.ToolTimeout.D().String(),
			ConfirmTimeout:        c.MCP.ConfirmTimeout.D().String(),
			ResultMaxBytes:        c.MCP.ResultMaxBytes,
			AllowedTools:          allowed,
			ConfirmTools:          confirm,
			Device:                MCPDeviceView{Enabled: c.MCP.Device.Enabled, Timeout: c.MCP.Device.Timeout.D().String()},
			AllowPrivateEndpoints: c.MCP.AllowPrivateEndpoints,
			AllowedPrivateHosts:   privHosts,
			Servers:               servers,
		},
		Tools: ToolsView{
			Weather: WeatherView{DefaultCity: c.Tools.Weather.DefaultCity},
			News:    NewsView{Feeds: feeds, MaxItems: c.Tools.News.MaxItems},
			Search: SearchView{
				Provider:              c.Tools.Search.Provider,
				APIKeySet:             c.Tools.Search.APIKey != "",
				FolderID:              c.Tools.Search.FolderID,
				BaseURL:               c.Tools.Search.BaseURL,
				AllowPrivateEndpoints: c.Tools.Search.AllowPrivateEndpoints,
				AllowedPrivateHosts:   searchPrivHosts,
			},
		},
		Media: MediaView{
			Enabled:             c.Media.Enabled,
			MaxMinutes:          c.Media.MaxMinutes,
			StreamTimeout:       c.Media.StreamTimeout.D().String(),
			AllowPrivateStreams: c.Media.AllowPrivateStreams,
			RadioBrowserEnabled: c.Media.RadioBrowserEnabled,
			Stations:            stations,
		},
		Provenance:      loaded.Provenance,
		StartupSnapshot: startupSnapshot,
	}
}
