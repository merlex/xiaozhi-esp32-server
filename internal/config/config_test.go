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
