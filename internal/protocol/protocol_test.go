package protocol

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestWSHelloGolden(t *testing.T) {
	reply := Hello{
		Type:        "hello",
		Version:     WSHelloVersion,
		Transport:   "websocket",
		SessionID:   "s1",
		AudioParams: DefaultAudioParams("opus"),
	}
	b, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"hello","version":1,"transport":"websocket","session_id":"s1","audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60}}`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
}

func TestMQTTHelloGolden(t *testing.T) {
	reply := Hello{
		Type:        "hello",
		Version:     MQTTHelloVersion,
		Transport:   "udp",
		SessionID:   "s1",
		AudioParams: DefaultAudioParams("opus"),
		UDP: &UDPInfo{
			Server: "1.2.3.4", Port: 8884, Encryption: "aes-128-ctr",
			Key: "00112233445566778899aabbccddeeff", Nonce: NonceHex(0x01020304),
		},
		Features: json.RawMessage(`{"udp_probe":true}`),
	}
	b, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"hello","version":3,"transport":"udp","session_id":"s1","audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60},"features":{"udp_probe":true},"udp":{"server":"1.2.3.4","port":8884,"encryption":"aes-128-ctr","key":"00112233445566778899aabbccddeeff","nonce":"01000000010203040000000000000000"}}`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
}

func TestParseMQTTFeatures(t *testing.T) {
	cases := []struct {
		raw     string
		wantErr bool
		has     bool
		probe   bool
	}{
		{``, false, false, false},
		{`{}`, false, false, false},
		{`{"udp_probe":true}`, false, true, true},
		{`{"udp_probe":false}`, false, true, false},
		{`{"udp_probe":"yes"}`, true, false, false},
		{`{"udp_probe":1}`, true, false, false},
		{`{"udp_probe":null}`, true, false, false},
		{`null`, true, false, false},
		{`[]`, true, false, false},
		{`"x"`, true, false, false},
		{`123`, true, false, false},
	}
	for _, tc := range cases {
		f, err := ParseMQTTFeatures(json.RawMessage(tc.raw))
		if tc.wantErr {
			if err == nil {
				t.Errorf("raw %q: expected error", tc.raw)
			}
			continue
		}
		if err != nil {
			t.Errorf("raw %q: unexpected error %v", tc.raw, err)
			continue
		}
		if f.HasUDPProbe != tc.has || f.UDPProbe != tc.probe {
			t.Errorf("raw %q: got has=%v probe=%v", tc.raw, f.HasUDPProbe, f.UDPProbe)
		}
	}
}

func TestUDPHeaderGolden(t *testing.T) {
	h := UDPHeader{Type: 1, Flags: 0, PayloadLen: 0x1234, ConnectionID: 0x01020304, Timestamp: 0x11223344, Sequence: 0x55667788}
	b := h.Marshal()
	want := "01001234010203041122334455667788"
	if hex.EncodeToString(b) != want {
		t.Fatalf("got %x want %s", b, want)
	}
	got, err := ParseUDPHeader(b)
	if err != nil || got != h {
		t.Fatalf("parse got %+v err %v", got, err)
	}
	if _, err := ParseUDPHeader(b[:15]); err == nil {
		t.Fatal("short header must fail")
	}
	if NonceHex(0x01020304) != "01000000010203040000000000000000" {
		t.Fatalf("nonce=%s", NonceHex(0x01020304))
	}
}

func TestIsNewerSequence(t *testing.T) {
	if !IsNewerSequence(2, 1) || IsNewerSequence(1, 2) || IsNewerSequence(5, 5) {
		t.Fatal("basic sequence comparison failed")
	}
	if !IsNewerSequence(0, 0xffffffff) {
		t.Fatal("wrap-around 0xffffffff -> 0 must be newer")
	}
	if IsNewerSequence(0xffffffff, 0) {
		t.Fatal("old packet before wrap must be rejected")
	}
	if !IsNewerSequence(5, 0xfffffffe) {
		t.Fatal("wrap +5 must be newer")
	}
}

func TestProbeBuildParse(t *testing.T) {
	key := []byte("0123456789abcdef")
	pkt, err := BuildProbePacket(UDPTypeProbePing, key, 0x01020304, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkt) != 32 {
		t.Fatalf("len=%d", len(pkt))
	}
	p, err := ParseProbePacket(pkt, key)
	if err != nil || p.Type != UDPTypeProbePing || p.SSRC != 0x01020304 || p.Seq != 7 {
		t.Fatalf("parse: %+v err=%v", p, err)
	}
	// wrong key
	if _, err := ParseProbePacket(pkt, []byte("fedcba9876543210")); err == nil {
		t.Fatal("wrong key must fail")
	}
	// tampered tag
	bad := append([]byte(nil), pkt...)
	bad[20] ^= 0xff
	if _, err := ParseProbePacket(bad, key); err == nil {
		t.Fatal("tampered tag must fail")
	}
	// tampered header
	bad2 := append([]byte(nil), pkt...)
	bad2[12] = 8
	if _, err := ParseProbePacket(bad2, key); err == nil {
		t.Fatal("tampered header must fail")
	}
	// invalid fields
	tests := []struct {
		name string
		mod  func([]byte)
	}{
		{"flags", func(b []byte) { b[1] = 1 }},
		{"payload_len", func(b []byte) { b[3] = 15 }},
		{"reserved", func(b []byte) { b[11] = 1 }},
		{"seq0", func(b []byte) { b[12], b[13], b[14], b[15] = 0, 0, 0, 0 }},
	}
	for _, tc := range tests {
		cp := append([]byte(nil), pkt...)
		tc.mod(cp)
		if _, err := ParseProbePacket(cp, key); err == nil {
			t.Errorf("%s: expected error", tc.name)
		}
	}
	if _, err := ParseProbePacket(pkt[:31], key); err == nil {
		t.Fatal("short packet must fail")
	}
	if _, err := BuildProbePacket(UDPTypeProbePing, key, 1, 0); err == nil {
		t.Fatal("seq=0 must fail")
	}
}

func TestParseHello(t *testing.T) {
	raw := `{"type":"hello","version":1,"transport":"websocket","audio_params":{"format":"pcm","sample_rate":16000,"channels":1,"frame_duration":60},"features":{"aec":false}}`
	h, err := ParseHello([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if h.AudioParams.Format != "pcm" || h.Version != 1 {
		t.Fatalf("unexpected %+v", h)
	}
	if _, err := ParseHello([]byte(`{"type":"listen"}`)); err == nil || !strings.Contains(err.Error(), "unexpected") {
		t.Fatalf("expected type error, got %v", err)
	}
}

func TestOTAResponseJSON(t *testing.T) {
	resp := OTAResponse{
		ServerTime: OTAServerTime{Timestamp: 123, TimezoneOffset: 480},
		Firmware:   OTAFirmware{Version: "1.0.0"},
		Websocket:  &OTAWebsocket{URL: "ws://h:8000/xiaozhi/v1/", Token: "t"},
	}
	b, _ := json.Marshal(resp)
	want := `{"server_time":{"timestamp":123,"timezone_offset":480},"firmware":{"version":"1.0.0","url":""},"websocket":{"url":"ws://h:8000/xiaozhi/v1/","token":"t"}}`
	if string(b) != want {
		t.Fatalf("got %s want %s", b, want)
	}
}
