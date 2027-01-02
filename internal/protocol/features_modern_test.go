package protocol

import (
	"encoding/json"
	"testing"
)

func TestParseMCP20260728Feature(t *testing.T) {
	mf, err := ParseMQTTFeatures(json.RawMessage(`{"mcp":true,"mcp_20260728":true}`))
	if err != nil || !mf.HasMCP20260728 || !mf.MCP20260728 || !mf.HasMCP || !mf.MCP {
		t.Fatalf("MQTT features: %+v err=%v", mf, err)
	}
	// Lenient like mcp/aec: invalid type is ignored rather than failing features parsing.
	mf2, err := ParseMQTTFeatures(json.RawMessage(`{"mcp_20260728":"yes"}`))
	if err != nil || mf2.HasMCP20260728 || mf2.MCP20260728 {
		t.Fatalf("invalid MQTT modern feature: %+v err=%v", mf2, err)
	}
	wf := ParseWSFeatures(json.RawMessage(`{"mcp":true,"mcp_20260728":false}`))
	if !wf.HasMCP20260728 || wf.MCP20260728 {
		t.Fatalf("WS features: %+v", wf)
	}
}
