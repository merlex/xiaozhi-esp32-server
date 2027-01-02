package config

import (
	"strings"
	"testing"
)

func TestVisionConfigValidateDefaultsAndFallback(t *testing.T) {
	cfg := Default()
	cfg.Vision.Provider = ""
	cfg.Vision.Enabled = true
	cfg.LLM.OpenAI.BaseURL = "https://llm.example/v1"
	cfg.LLM.OpenAI.APIKey = "llm-key"
	cfg.LLM.OpenAI.Model = "gpt-4o-mini"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.Vision.Provider != "openai" {
		t.Fatalf("provider=%q", cfg.Vision.Provider)
	}
	if cfg.Vision.OpenAI.BaseURL != "https://llm.example/v1" || cfg.Vision.OpenAI.APIKey != "llm-key" || cfg.Vision.OpenAI.Model != "gpt-4o-mini" {
		t.Fatalf("fallback not applied: %+v", cfg.Vision.OpenAI)
	}
	if cfg.Vision.OpenAI.MaxTokens != 512 {
		t.Fatalf("max_tokens=%d", cfg.Vision.OpenAI.MaxTokens)
	}
}

func TestVisionConfigValidateRejectsBadValues(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"provider", func(c *Config) { c.Vision.Provider = "bogus" }, "vision.provider"},
		{"public-url-space", func(c *Config) { c.Vision.PublicURL = "http://host/a b" }, "vision.public_url"},
		{"max-bytes-low", func(c *Config) { c.Vision.Enabled = true; c.Vision.MaxImageBytes = 1024 }, "vision.max_image_bytes"},
		{"max-bytes-high", func(c *Config) { c.Vision.Enabled = true; c.Vision.MaxImageBytes = 32 << 20 }, "vision.max_image_bytes"},
		{"concurrency", func(c *Config) { c.Vision.Enabled = true; c.Vision.MaxConcurrency = 0 }, "vision.max_concurrency"},
		{"timeout", func(c *Config) { c.Vision.Enabled = true; c.Vision.Timeout = 0 }, "vision.timeout"},
		{"external-url-required", func(c *Config) {
			c.Vision.Enabled = true
			c.Vision.Provider = "external"
		}, "vision.external_url"},
		{"external-url-strict", func(c *Config) {
			c.Vision.Enabled = true
			c.Vision.Provider = "external"
			c.Vision.ExternalURL = "https://host/a\tb"
		}, "vision.external_url"},
		{"external-token-newline", func(c *Config) {
			c.Vision.Enabled = true
			c.Vision.Provider = "external"
			c.Vision.ExternalURL = "https://vision.example/explain"
			c.Vision.ExternalToken = "a\nb"
		}, "vision.external_token"},
		{"openai-base-url", func(c *Config) {
			c.Vision.Enabled = true
			c.Vision.OpenAI.BaseURL = "ftp://bad"
		}, "vision.openai.base_url"},
		{"extra-headers-dup", func(c *Config) {
			c.Vision.Enabled = true
			c.Vision.OpenAI.ExtraHeaders = map[string]string{"X-Test": "1", "x-test": "2"}
		}, "duplicate header"},
		{"extra-headers-empty-name", func(c *Config) {
			c.Vision.Enabled = true
			c.Vision.OpenAI.ExtraHeaders = map[string]string{" ": "1"}
		}, "header name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			tc.mutate(cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate error=%v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestVisionConfigExternalValidAndHeadersCanonical(t *testing.T) {
	cfg := Default()
	cfg.Vision.Enabled = true
	cfg.Vision.Provider = "EXTERNAL"
	cfg.Vision.ExternalURL = "https://vision.example/explain"
	cfg.Vision.ExternalToken = "secret-token"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if cfg.Vision.Provider != "external" {
		t.Fatalf("provider=%q", cfg.Vision.Provider)
	}
	cfg2 := Default()
	cfg2.Vision.Enabled = true
	cfg2.Vision.OpenAI.ExtraHeaders = map[string]string{"x-api-token": "abc", "X-Custom": "def"}
	if err := cfg2.Validate(); err != nil {
		t.Fatalf("Validate headers: %v", err)
	}
	if cfg2.Vision.OpenAI.ExtraHeaders["X-Api-Token"] != "abc" || cfg2.Vision.OpenAI.ExtraHeaders["X-Custom"] != "def" {
		t.Fatalf("headers not canonicalized: %+v", cfg2.Vision.OpenAI.ExtraHeaders)
	}
}

func TestApplyEnvVisionKeyAndMaskedConfig(t *testing.T) {
	t.Setenv("XIAOZHI_VISION_API_KEY", "vision-secret")
	cfg := Default()
	cfg.Vision.Enabled = true
	cfg.Vision.ExternalToken = "external-secret"
	cfg.Vision.OpenAI.ExtraHeaders = map[string]string{"Authorization": "Bearer hdr-secret"}
	locked := ApplyEnv(cfg)
	if !locked["vision.openai.api_key"] || cfg.Vision.OpenAI.APIKey != "vision-secret" {
		t.Fatalf("env override not applied: locked=%v key=%q", locked, cfg.Vision.OpenAI.APIKey)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	m := cfg.Masked()
	vis, _ := m["vision"].(map[string]any)
	if vis == nil {
		t.Fatalf("missing vision in masked config: %#v", m)
	}
	if vis["external_token"] != "***" {
		t.Fatalf("external_token not masked: %#v", vis["external_token"])
	}
	oa, _ := vis["openai"].(map[string]any)
	if oa == nil || oa["api_key"] != "***" {
		t.Fatalf("vision.openai.api_key not masked: %#v", oa)
	}
	hdrs, _ := oa["extra_headers"].(map[string]any)
	if hdrs == nil || hdrs["Authorization"] != "***" {
		t.Fatalf("extra_headers not masked: %#v", hdrs)
	}
}
