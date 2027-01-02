package settings

import "testing"

func TestVisionProvenanceAndEnvRevision(t *testing.T) {
	basePath, _ := setupBase(t, `
mcp:
  device:
    allow_firmware_tools: true
vision:
  enabled: true
  provider: openai
  openai:
    model: "vlm"
`)
	t.Setenv("XIAOZHI_VISION_API_KEY", "key-1")
	l1, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := l1.Provenance["mcp.device.allow_firmware_tools"]; !ok {
		t.Fatal("missing allow_firmware_tools provenance")
	}
	if l1.Provenance["mcp.device.allow_firmware_tools"].Origin != "yaml" {
		t.Fatalf("allow_firmware_tools origin=%q", l1.Provenance["mcp.device.allow_firmware_tools"].Origin)
	}
	vk, ok := l1.Provenance["vision.openai.api_key"]
	if !ok || vk.Origin != "env" || !vk.EnvLocked || vk.SecretSet == nil || !*vk.SecretSet {
		t.Fatalf("vision api key provenance=%+v ok=%v", vk, ok)
	}
	if l1.Provenance["vision.enabled"].Origin != "yaml" {
		t.Fatalf("vision.enabled origin=%q", l1.Provenance["vision.enabled"].Origin)
	}
	for _, key := range []string{"vision.provider", "vision.public_url", "vision.max_image_bytes", "vision.max_concurrency", "vision.timeout", "vision.external_token", "vision.openai.base_url", "vision.openai.model", "vision.openai.extra_headers"} {
		if _, ok := l1.Provenance[key]; !ok {
			t.Fatalf("missing provenance %q", key)
		}
	}

	t.Setenv("XIAOZHI_VISION_API_KEY", "key-2")
	l2, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if l1.Revision == l2.Revision {
		t.Fatalf("vision API key env change did not update revision (%q)", l1.Revision)
	}
}
