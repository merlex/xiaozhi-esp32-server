package netguard

import (
	"strings"
	"testing"
)

func TestParseURLRejectsCredentialsWithoutEchoingInput(t *testing.T) {
	for _, raw := range []string{
		"https://user:private-password@example.com/mcp",
		"https://private-user@example.com/mcp",
		"https://user:private-password@example.com:bad/mcp",
		"https://user:private%password@example.com/mcp",
		"file:///private-password",
	} {
		t.Run(raw, func(t *testing.T) {
			_, err := ParseURL(raw)
			if err == nil {
				t.Fatal("expected URL rejection")
			}
			if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "example.com") {
				t.Fatalf("URL leaked into validation error: %v", err)
			}
		})
	}
	for _, raw := range []string{"https://example.com/mcp", "http://localhost:8000/mcp", "https://example.com/a%40b"} {
		if _, err := ParseURL(raw); err != nil {
			t.Fatalf("valid endpoint %q rejected: %v", raw, err)
		}
	}
}
