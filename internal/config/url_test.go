package config

import (
	"strings"
	"testing"
)

func TestMCPURLCredentialsRejectedInBaseConfig(t *testing.T) {
	_, err := Load(writeTemp(t, `mcp:
  servers:
    - name: test
      transport: http
      url: "https://user:private-password@example.com/mcp"
      enabled: false
`))
	if err == nil || !strings.Contains(err.Error(), "URL credentials are not allowed") {
		t.Fatalf("expected URL credentials rejection, got %v", err)
	}
	if strings.Contains(err.Error(), "private-password") {
		t.Fatalf("password leaked in config validation: %v", err)
	}
}
