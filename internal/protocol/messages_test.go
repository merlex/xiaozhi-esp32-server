package protocol

import "testing"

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
