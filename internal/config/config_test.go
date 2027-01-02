package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadDefaultsAndPartialOverride(t *testing.T) {
	p := writeTemp(t, `
server:
  http_listen: "127.0.0.1:18003"
chat:
  idle_timeout: "45s"
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Server.HTTPListen != "127.0.0.1:18003" {
		t.Fatalf("http_listen=%q", cfg.Server.HTTPListen)
	}
	if cfg.Server.WSListen != "0.0.0.0:8000" {
		t.Fatalf("default ws_listen lost: %q", cfg.Server.WSListen)
	}
	if cfg.Chat.IdleTimeout.D() != 45*time.Second {
		t.Fatalf("idle_timeout=%v", cfg.Chat.IdleTimeout.D())
	}
	if cfg.Chat.BargeIn != "asr" {
		t.Fatalf("default barge_in=%q", cfg.Chat.BargeIn)
	}
	if cfg.Server.WSProtocolVersion != 1 {
		t.Fatalf("default ws_protocol_version=%d", cfg.Server.WSProtocolVersion)
	}
	if cfg.Audio.OutputSampleRate != 16000 || cfg.Audio.FrameDurationMS != 60 || cfg.Audio.OpusBitrate != 0 {
		t.Fatalf("unexpected audio defaults: %+v", cfg.Audio)
	}
	if cfg.Audio.AEC.Enabled || cfg.Audio.AEC.FilterLengthMS != 128 || cfg.Audio.AEC.StepSize != 0.4 || cfg.Audio.AEC.SuppressDB != 18 {
		t.Fatalf("unexpected audio.aec defaults: %+v", cfg.Audio.AEC)
	}
	if !cfg.MQTTUDP.UDPProbe.Enabled {
		t.Fatalf("default udp_probe.enabled must be true")
	}
	if cfg.TTS.Edge.MaxConcurrency != 2 || cfg.TTS.Edge.MaxRetries != 2 || cfg.TTS.Edge.RetryBackoff.D() != 500*time.Millisecond {
		t.Fatalf("unexpected edge tts defaults: %+v", cfg.TTS.Edge)
	}
	if cfg.AdminEnabled() {
		t.Fatalf("admin must be disabled by default")
	}
}

func TestValidateErrors(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{"barge_in", "chat:\n  barge_in: voice\n", "barge_in"},
		{"ws_protocol_version_zero", "server:\n  ws_protocol_version: 0\n", "ws_protocol_version"},
		{"ws_protocol_version_bad", "server:\n  ws_protocol_version: 4\n", "ws_protocol_version"},
		{"audio_rate_zero", "audio:\n  output_sample_rate: 0\n", "output_sample_rate"},
		{"audio_rate_bad", "audio:\n  output_sample_rate: 48000\n", "output_sample_rate"},
		{"audio_frame_zero", "audio:\n  frame_duration_ms: 0\n", "frame_duration_ms"},
		{"audio_frame_bad", "audio:\n  frame_duration_ms: 30\n", "frame_duration_ms"},
		{"audio_bitrate_bad", "audio:\n  opus_bitrate: 1000\n", "opus_bitrate"},
		{"audio_aec_filter_zero", "audio:\n  aec:\n    enabled: true\n    filter_length_ms: 0\n", "filter_length_ms"},
		{"audio_aec_step_zero", "audio:\n  aec:\n    enabled: true\n    step_size: 0\n", "step_size"},
		{"audio_aec_suppress_bad", "audio:\n  aec:\n    enabled: true\n    suppress_db: 41\n", "suppress_db"},
		{"auth_no_secret", "server:\n  auth:\n    enabled: true\n", "auth.secret"},
		{"vad_provider", "vad:\n  provider: silero\n", "vad.provider"},
		{"asr_provider", "asr:\n  provider: whisper\n", "asr.provider"},
		{"llm_url", "llm:\n  openai:\n    base_url: \"\"\n", "llm.openai"},
		{"tts_voice", "tts:\n  edge:\n    voice: \"\"\n", "tts.edge.voice"},
		{"tts_format", "tts:\n  provider: openai\n  openai:\n    response_format: opus\n", "response_format"},
		{"edge_concurrency", "tts:\n  edge:\n    max_concurrency: 0\n", "max_concurrency"},
		{"edge_retries", "tts:\n  edge:\n    max_retries: -1\n", "max_retries"},
		{"edge_backoff", "tts:\n  edge:\n    retry_backoff: \"-1s\"\n", "retry_backoff"},
		{"tts_fallback_same", "tts:\n  provider: edge\n  fallback_provider: edge\n", "fallback_provider"},
		{"tts_fallback_unknown", "tts:\n  provider: edge\n  fallback_provider: foo\n", "fallback_provider"},
		{"tts_fallback_openai_invalid", "tts:\n  provider: edge\n  fallback_provider: openai\n  openai:\n    base_url: \"\"\n", "tts.openai.base_url"},
		{"bad_duration", "chat:\n  idle_timeout: \"soon\"\n", "invalid duration"},
		{"mqtt_port", "mqttudp:\n  enabled: true\n  mqtt_listen: \"bad-addr\"\n", "mqtt_listen"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeTemp(t, tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestAdminEnabledAndMasking(t *testing.T) {
	p := writeTemp(t, `
admin:
  enabled: true
  token: "admin-secret"
server:
  auth:
    enabled: true
    secret: "ws-secret"
asr:
  openai_http:
    api_key: "asr-key"
llm:
  openai:
    api_key: "llm-key"
tts:
  openai:
    api_key: "tts-key"
mqttudp:
  enabled: true
  signature_key: "mqtt-key"
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AdminEnabled() {
		t.Fatal("admin should be enabled")
	}
	m := cfg.Masked()
	flat := strings.ToLower(strings.Join(flatten(m, ""), "|"))
	for _, secret := range []string{"admin-secret", "ws-secret", "asr-key", "llm-key", "tts-key", "mqtt-key"} {
		if strings.Contains(flat, secret) {
			t.Fatalf("secret %q leaked into masked config: %s", secret, flat)
		}
	}
	if !strings.Contains(flat, "***") {
		t.Fatalf("masked config should contain ***: %s", flat)
	}
}

func flatten(v any, prefix string) []string {
	var out []string
	switch tv := v.(type) {
	case map[string]any:
		for k, val := range tv {
			out = append(out, flatten(val, prefix+"."+k)...)
		}
	case []any:
		for i, val := range tv {
			out = append(out, flatten(val, prefix+"["+string(rune('0'+i))+"]")...)
		}
	case string:
		if tv != "" {
			out = append(out, prefix+"="+tv)
		}
	}
	return out
}

func TestEnvOverrides(t *testing.T) {
	t.Setenv("XIAOZHI_ADMIN_TOKEN", "env-token")
	t.Setenv("XIAOZHI_LLM_API_KEY", "env-llm")
	t.Setenv("XIAOZHI_ASR_BASE_URL", "http://whisper:8000/v1")
	t.Setenv("XIAOZHI_ASR_MODEL", "Systran/faster-whisper-small")
	t.Setenv("XIAOZHI_ASR_LANGUAGE", "en")
	cfg, err := Load(writeTemp(t, "admin:\n  enabled: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Admin.Token != "env-token" || cfg.LLM.OpenAI.APIKey != "env-llm" {
		t.Fatalf("env override failed: %q %q", cfg.Admin.Token, cfg.LLM.OpenAI.APIKey)
	}
	if cfg.ASR.OpenAIHTTP.BaseURL != "http://whisper:8000/v1" ||
		cfg.ASR.OpenAIHTTP.Model != "Systran/faster-whisper-small" ||
		cfg.ASR.OpenAIHTTP.Language != "en" {
		t.Fatalf("asr env override failed: %+v", cfg.ASR.OpenAIHTTP)
	}
}

func TestReasoningEffort(t *testing.T) {
	cfg, err := Load(writeTemp(t, "llm:\n  openai:\n    reasoning_effort: \" Minimal \"\n"))
	if err != nil {
		t.Fatalf("load with reasoning_effort: %v", err)
	}
	if cfg.LLM.OpenAI.ReasoningEffort != "minimal" {
		t.Fatalf("reasoning_effort = %q, want minimal", cfg.LLM.OpenAI.ReasoningEffort)
	}
	for _, v := range []string{"none", "low", "medium", "high"} {
		if _, err := Load(writeTemp(t, "llm:\n  openai:\n    reasoning_effort: "+v+"\n")); err != nil {
			t.Fatalf("reasoning_effort %q rejected: %v", v, err)
		}
	}
	if _, err := Load(writeTemp(t, "llm:\n  openai:\n    reasoning_effort: extreme\n")); err == nil || !strings.Contains(err.Error(), "reasoning_effort") {
		t.Fatalf("expected reasoning_effort validation error, got %v", err)
	}
}

func TestEdgeDefaultsWithPartialSection(t *testing.T) {
	cfg, err := Load(writeTemp(t, "tts:\n  edge:\n    voice: ru-RU-SvetlanaNeural\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TTS.Edge.MaxConcurrency != 2 || cfg.TTS.Edge.MaxRetries != 2 || cfg.TTS.Edge.RetryBackoff.D() != 500*time.Millisecond {
		t.Fatalf("edge defaults lost with partial section: %+v", cfg.TTS.Edge)
	}
	cfg2, err := Load(writeTemp(t, "tts:\n  edge:\n    max_concurrency: 3\n    max_retries: 0\n    retry_backoff: \"1s\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.TTS.Edge.MaxConcurrency != 3 || cfg2.TTS.Edge.MaxRetries != 0 || cfg2.TTS.Edge.RetryBackoff.D() != time.Second {
		t.Fatalf("edge overrides not applied: %+v", cfg2.TTS.Edge)
	}
}

func TestTTSFallbackProviderConfig(t *testing.T) {
	cfg, err := Load(writeTemp(t, "tts:\n  provider: edge\n  fallback_provider: \" OpenAI \"\n"))
	if err != nil {
		t.Fatalf("valid fallback rejected: %v", err)
	}
	if cfg.TTS.FallbackProvider != "openai" {
		t.Fatalf("fallback_provider = %q, want openai", cfg.TTS.FallbackProvider)
	}
	// Defaults keep fallback disabled.
	cfg2, err := Load(writeTemp(t, "admin:\n  enabled: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.TTS.FallbackProvider != "" {
		t.Fatalf("default fallback_provider = %q, want empty", cfg2.TTS.FallbackProvider)
	}
}

func TestCleanTTSTextConfig(t *testing.T) {
	cfg, err := Load(writeTemp(t, "admin:\n  enabled: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Chat.CleanTTSText {
		t.Fatal("clean_tts_text must default to true")
	}
	cfg2, err := Load(writeTemp(t, "chat:\n  clean_tts_text: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Chat.CleanTTSText {
		t.Fatal("clean_tts_text: false was not applied")
	}
}

func TestMCPToolsMediaConfigAndMasking(t *testing.T) {
	t.Setenv("XIAOZHI_TOOLS_SEARCH_API_KEY", "env-search-secret")
	t.Setenv("XIAOZHI_TOOLS_SEARCH_FOLDER_ID", "env-folder-id")
	p := writeTemp(t, `
chat:
  abort_late_window: "750ms"
mcp:
  enabled: true
  max_rounds: 3
  tool_timeout: "8s"
  confirm_timeout: "45s"
  result_max_bytes: 2048
  allowed_tools:
    - builtin__weather
    - device__*
    - mcp__search__*
  device:
    enabled: true
    timeout: "4s"
  servers:
    - name: fs
      transport: stdio
      command: npx
      args: ["-y", "server"]
      env:
        CUSTOM_KEY: "super-env-val"
      enabled: false
      confirm_tools: ["mcp__fs__write_file"]
    - name: search
      transport: http
      url: "https://mcp.example.com/mcp"
      headers:
        Authorization: "Bearer super-header-token"
      enabled: false
tools:
  weather:
    default_city: "Казань"
  news:
    feeds: ["https://example.com/rss"]
    max_items: 3
  search:
    provider: " Tavily "
media:
  enabled: true
  max_minutes: 15
  stream_timeout: "6s"
  allow_private_streams: false
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Chat.AbortLateWindow.D() != 750*time.Millisecond {
		t.Fatalf("abort_late_window=%v", cfg.Chat.AbortLateWindow.D())
	}
	if !cfg.MCP.Enabled || cfg.MCP.MaxRounds != 3 || cfg.MCP.ConfirmTimeout.D() != 45*time.Second || cfg.MCP.ResultMaxBytes != 2048 {
		t.Fatalf("unexpected mcp config: %+v", cfg.MCP)
	}
	if cfg.Tools.Search.Provider != "tavily" || cfg.Tools.Search.APIKey != "env-search-secret" || cfg.Tools.Search.FolderID != "env-folder-id" {
		t.Fatalf("unexpected search config: %+v", cfg.Tools.Search)
	}
	if !cfg.Media.Enabled || cfg.Media.MaxMinutes != 15 || cfg.Media.StreamTimeout.D() != 6*time.Second {
		t.Fatalf("unexpected media config: %+v", cfg.Media)
	}
	flat := strings.ToLower(strings.Join(flatten(cfg.Masked(), ""), "|"))
	for _, secret := range []string{"super-env-val", "super-header-token", "env-search-secret"} {
		if strings.Contains(flat, secret) {
			t.Fatalf("secret %q leaked in masked config: %s", secret, flat)
		}
	}
}

func TestMCPToolsMediaDefaultsAndValidation(t *testing.T) {
	def, err := Load(writeTemp(t, "admin:\n  enabled: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if def.Chat.AbortLateWindow.D() != 500*time.Millisecond {
		t.Fatalf("default abort_late_window=%v", def.Chat.AbortLateWindow.D())
	}
	if def.MCP.Enabled || def.MCP.MaxRounds != 4 || def.MCP.ToolTimeout.D() != 10*time.Second ||
		def.MCP.ConfirmTimeout.D() != 60*time.Second || def.MCP.ResultMaxBytes != 4096 ||
		!def.MCP.Device.Enabled || def.MCP.Device.Timeout.D() != 5*time.Second {
		t.Fatalf("unexpected mcp defaults: %+v", def.MCP)
	}
	if def.Tools.Weather.DefaultCity != "Москва" || def.Tools.News.MaxItems != 5 || len(def.Tools.News.Feeds) == 0 {
		t.Fatalf("unexpected tools defaults: %+v", def.Tools)
	}
	if def.Media.Enabled || def.Media.MaxMinutes != 30 || def.Media.StreamTimeout.D() != 10*time.Second || def.Media.AllowPrivateStreams {
		t.Fatalf("unexpected media defaults: %+v", def.Media)
	}
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{"abort_late_window_neg", "chat:\n  abort_late_window: \"-1s\"\n", "abort_late_window"},
		{"max_rounds_zero", "mcp:\n  max_rounds: 0\n", "max_rounds"},
		{"confirm_timeout_zero", "mcp:\n  confirm_timeout: \"0s\"\n", "confirm_timeout"},
		{"result_max_bytes_zero", "mcp:\n  result_max_bytes: 0\n", "result_max_bytes"},
		{"dup_server", "mcp:\n  servers:\n    - {name: s1, transport: stdio, command: echo}\n    - {name: s1, transport: stdio, command: echo}\n", "duplicate"},
		{"bad_transport", "mcp:\n  servers:\n    - {name: s1, transport: grpc}\n", "transport"},
		{"stdio_no_cmd", "mcp:\n  servers:\n    - {name: s1, transport: stdio}\n", "command"},
		{"http_no_url", "mcp:\n  servers:\n    - {name: s1, transport: http}\n", "url"},
		{"bad_search_provider", "tools:\n  search:\n    provider: google\n", "tools.search.provider"},
		{"yandex_no_api_key", "tools:\n  search:\n    provider: yandex\n    folder_id: b1g123\n", "tools.search.api_key"},
		{"yandex_no_folder_id", "tools:\n  search:\n    provider: yandex\n    api_key: secret\n", "tools.search.folder_id"},
		{"media_max_minutes_zero", "media:\n  enabled: true\n  max_minutes: 0\n", "media.max_minutes"},
		{"media_stream_timeout_zero", "media:\n  enabled: true\n  stream_timeout: \"0s\"\n", "media.stream_timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeTemp(t, tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestExampleConfigLoads(t *testing.T) {
	cfg, err := Load("../../configs/config.example.yaml")
	if err != nil {
		t.Fatalf("example config must load cleanly: %v", err)
	}
	if cfg.MCP.Enabled || cfg.Media.Enabled {
		t.Fatalf("example config must keep mcp/media disabled by default")
	}
	if !cfg.Media.RadioBrowserEnabled {
		t.Fatalf("radio_browser_enabled must default to true for backward compatibility")
	}
}

func TestDurationMarshalAndNewValidationRules(t *testing.T) {
	d := Duration(15 * time.Second)
	y, err := d.MarshalYAML()
	if err != nil || y != "15s" {
		t.Fatalf("MarshalYAML = %v, %v", y, err)
	}
	jb, err := d.MarshalJSON()
	if err != nil || string(jb) != `"15s"` {
		t.Fatalf("MarshalJSON = %s, %v", jb, err)
	}
	var d2 Duration
	if err := d2.UnmarshalJSON([]byte(`"2m30s"`)); err != nil || d2.D() != 150*time.Second {
		t.Fatalf("UnmarshalJSON string = %v, %v", d2, err)
	}
	if err := d2.UnmarshalJSON([]byte(`5`)); err != nil || d2.D() != 5*time.Second {
		t.Fatalf("UnmarshalJSON int = %v, %v", d2, err)
	}

	cases := []struct {
		name string
		yaml string
		want string
	}{
		{"dup_feed", "tools:\n  news:\n    feeds: [\"https://a.example/rss\", \"https://a.example/rss\"]\n", "duplicate news feed"},
		{"bad_feed_scheme", "tools:\n  news:\n    feeds: [\"ftp://a.example/rss\"]\n", "http or https"},
		{"bad_station_id", "media:\n  stations:\n    - {id: \"bad id!\", name: Jazz, url: \"https://a.example/s.mp3\"}\n", "media.stations[0].id"},
		{"dup_station_id", "media:\n  stations:\n    - {id: jazz, name: Jazz, url: \"https://a.example/1.mp3\"}\n    - {id: jazz, name: Rock, url: \"https://a.example/2.mp3\"}\n", "duplicate media station id"},
		{"station_no_name", "media:\n  stations:\n    - {id: jazz, url: \"https://a.example/1.mp3\"}\n", "name is required"},
		{"station_bad_url", "media:\n  stations:\n    - {id: jazz, name: Jazz, url: \"file:///tmp/a.mp3\"}\n", "http or https"},
		{"obs_bad_retention", "observability:\n  enabled: true\n  retention_days: 0\n", "retention_days"},
		{"obs_bad_max_bytes", "observability:\n  enabled: true\n  max_bytes: 100\n", "max_bytes"},
		{"obs_bad_flush", "observability:\n  enabled: true\n  flush_interval: \"10ms\"\n", "flush_interval"},
		{"obs_bad_queue", "observability:\n  enabled: true\n  queue_size: 4\n", "queue_size"},
		{"bad_search_base_url", "tools:\n  search:\n    base_url: \"not-a-url\"\n", "tools.search.base_url"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadBase(writeTemp(t, tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestDeviceMessagesConfigDefaultsAndValidation(t *testing.T) {
	cfg, err := Load(writeTemp(t, "admin:\n  enabled: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Chat.Emotions.Enabled {
		t.Fatal("chat.emotions.enabled must default to false")
	}
	if cfg.Chat.WakeWord.Mode != "llm" {
		t.Fatalf("chat.wake_word.mode=%q, want llm", cfg.Chat.WakeWord.Mode)
	}
	if !cfg.Notify.Enabled || cfg.Notify.TTL.D() != 120*time.Second || cfg.Notify.MaxClips != 16 ||
		cfg.Notify.MaxBytes != 8*1024*1024 || cfg.Notify.MaxClipBytes != 2*1024*1024 || cfg.Notify.SampleRate != 16000 {
		t.Fatalf("unexpected notify defaults: %+v", cfg.Notify)
	}
	if cfg.GlyphPush.Enabled || cfg.GlyphPush.MaxGlyphs != 64 || cfg.GlyphPush.MaxBitmapBytes != 65536 {
		t.Fatalf("unexpected glyph_push defaults: %+v", cfg.GlyphPush)
	}

	okCfg, err := Load(writeTemp(t, `
server:
  public_http_url: "http://192.168.1.10:8003"
chat:
  emotions:
    enabled: true
  wake_word:
    mode: "reply"
    phrases: ["привет джарвис"]
    reply_text: "Слушаю!"
    emotion: " Happy "
notify:
  enabled: true
  ttl: "60s"
  max_clips: 4
  max_bytes: 1048576
  max_clip_bytes: 262144
  sample_rate: 24000
glyph_push:
  enabled: true
  manifests: ["data/fonts/manifest.json"]
  max_glyphs: 32
  max_bitmap_bytes: 24576
`))
	if err != nil {
		t.Fatalf("valid device messages config rejected: %v", err)
	}
	if okCfg.Chat.WakeWord.Emotion != "happy" || okCfg.Notify.SampleRate != 24000 {
		t.Fatalf("unexpected normalized config: %+v %+v", okCfg.Chat.WakeWord, okCfg.Notify)
	}

	cases := []struct {
		name string
		yaml string
		want string
	}{
		{"public_http_url_userinfo", "server:\n  public_http_url: \"http://user:pass@host:8003\"\n", "public_http_url"},
		{"public_http_url_scheme", "server:\n  public_http_url: \"ftp://host:8003\"\n", "public_http_url"},
		{"wake_mode", "chat:\n  wake_word:\n    mode: \"custom\"\n", "chat.wake_word.mode"},
		{"wake_reply_empty", "chat:\n  wake_word:\n    mode: \"reply\"\n", "reply_text"},
		{"wake_emotion", "chat:\n  wake_word:\n    mode: \"ignore\"\n    emotion: \"bored\"\n", "emotion"},
		{"notify_ttl", "notify:\n  ttl: \"1s\"\n", "notify.ttl"},
		{"notify_clips", "notify:\n  max_clips: 0\n", "notify.max_clips"},
		{"notify_bytes", "notify:\n  max_bytes: 1024\n", "notify.max_bytes"},
		{"notify_clip_gt_total", "notify:\n  max_bytes: 65536\n  max_clip_bytes: 131072\n", "notify.max_clip_bytes"},
		{"notify_sr", "notify:\n  sample_rate: 8000\n", "notify.sample_rate"},
		{"glyph_max_glyphs", "glyph_push:\n  max_glyphs: 65\n", "glyph_push.max_glyphs"},
		{"glyph_max_bitmap", "glyph_push:\n  max_bitmap_bytes: 70000\n", "glyph_push.max_bitmap_bytes"},
		{"glyph_no_manifests", "glyph_push:\n  enabled: true\n", "glyph_push.manifests is required"},
		{"glyph_empty_manifest", "glyph_push:\n  enabled: true\n  manifests: [\"  \"]\n", "glyph_push.manifests[0]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeTemp(t, tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}
