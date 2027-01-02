package device

import "testing"

func TestObserveMCPInfoAndModernFlag(t *testing.T) {
	r := NewRegistry("")
	modern := true
	r.ObserveHelloPatch("AA:BB", HelloPatch{MCP: boolPtr(true), MCP20260728: &modern})
	r.ObserveMCPInfo("aa_bb", "2026-07-28", true)
	info, ok := r.Get("aa_bb")
	if !ok || info.Capabilities == nil {
		t.Fatalf("missing device: %+v", info)
	}
	caps := info.Capabilities
	if !caps.MCP || !caps.MCP20260728 || caps.MCPProtocolVersion != "2026-07-28" || !caps.VisionCapable {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	// Updating only protocol info preserves earlier hello flags.
	r.ObserveMCPInfo("aa_bb", "2024-11-05", false)
	info2, _ := r.Get("aa_bb")
	if info2.Capabilities.MCPProtocolVersion != "2024-11-05" || info2.Capabilities.VisionCapable || !info2.Capabilities.MCP20260728 {
		t.Fatalf("unexpected updated capabilities: %+v", info2.Capabilities)
	}
}

func boolPtr(v bool) *bool { return &v }
