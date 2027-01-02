package protocol

import (
	"encoding/json"
	"testing"
)

func TestAudioParamsHelpers(t *testing.T) {
	p := AudioParamsFor("opus", 24000, 40)
	if p.Format != "opus" || p.SampleRate != 24000 || p.Channels != 1 || p.FrameDuration != 40 {
		t.Fatalf("unexpected params: %+v", p)
	}
	if !ValidWSVersion(1) || !ValidWSVersion(2) || !ValidWSVersion(3) || ValidWSVersion(0) || ValidWSVersion(4) {
		t.Fatal("ValidWSVersion mismatch")
	}
	if !ValidSampleRate(16000) || !ValidSampleRate(24000) || ValidSampleRate(8000) {
		t.Fatal("ValidSampleRate mismatch")
	}
	if !ValidFrameDuration(20) || !ValidFrameDuration(40) || !ValidFrameDuration(60) || ValidFrameDuration(30) {
		t.Fatal("ValidFrameDuration mismatch")
	}
}

func TestParseFeaturesAndTextFont(t *testing.T) {
	// Strict MQTT rejects non-boolean glyph_push.
	if _, err := ParseMQTTFeatures(json.RawMessage(`{"glyph_push":"yes"}`)); err == nil {
		t.Fatal("expected error for string glyph_push in MQTT")
	}
	mf, err := ParseMQTTFeatures(json.RawMessage(`{"udp_probe":true,"glyph_push":true,"aec":false}`))
	if err != nil || !mf.HasGlyphPush || !mf.GlyphPush || !mf.HasUDPProbe || !mf.UDPProbe || !mf.HasAEC || mf.AEC {
		t.Fatalf("unexpected MQTT features: %+v err=%v", mf, err)
	}
	// Lenient WS ignores invalid glyph_push.
	wf := ParseWSFeatures(json.RawMessage(`{"glyph_push":"yes","mcp":true}`))
	if wf.HasGlyphPush || !wf.HasMCP || !wf.MCP {
		t.Fatalf("unexpected WS features: %+v", wf)
	}
	// Invalid text_font must not break ParseHello.
	h, err := ParseHello([]byte(`{"type":"hello","version":1,"text_font":"bad"}`))
	if err != nil {
		t.Fatalf("ParseHello failed on invalid text_font: %v", err)
	}
	if tf, ok := ParseTextFont(h.TextFont); ok || tf != nil {
		t.Fatalf("expected invalid text_font to be rejected, got %+v", tf)
	}
	h2, err := ParseHello([]byte(`{"type":"hello","version":1,"text_font":{"bundle":"noto-v1","charset":"common","size":20,"bpp":4}}`))
	if err != nil {
		t.Fatal(err)
	}
	tf, ok := ParseTextFont(h2.TextFont)
	if !ok || tf.Bundle != "noto-v1" || tf.Charset != "common" || tf.Size != 20 || tf.BPP != 4 {
		t.Fatalf("unexpected parsed text_font: %+v ok=%v", tf, ok)
	}
}
