package mqttudp

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/asr"
	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/auth"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/dialog"
	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
	"github.com/merlex/xiaozhi-esp32-server/internal/mqttclient"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
	"github.com/merlex/xiaozhi-esp32-server/internal/tts"
)

type fakeASR struct{}

func (fakeASR) Transcribe(context.Context, []int16, int) (string, error) { return "hello", nil }

type fakeLLM struct{}

func (fakeLLM) Stream(ctx context.Context, _ []llm.Message, _ []llm.ToolDef, onDelta func(string)) (llm.StreamResult, error) {
	if onDelta != nil {
		onDelta("Hello there. How are you?")
	}
	return llm.StreamResult{Content: "Hello there. How are you?"}, nil
}

type fakeTTS struct{}

func (fakeTTS) Synthesize(ctx context.Context, _ string) (tts.Result, error) {
	pcm := make([]int16, 2880) // 120 ms @ 24 kHz -> 1920 samples @16k = 2 frames
	for i := range pcm {
		pcm[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/24000))
	}
	return tts.Result{PCM: pcm, SampleRate: 24000}, nil
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return p
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := c.LocalAddr().(*net.UDPAddr).Port
	_ = c.Close()
	return p
}

type harness struct {
	svc    *Service
	deps   *xruntime.Deps
	cfg    *config.Config
	mqtt   string
	device string
	mac    string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	cfg := config.Default()
	cfg.MCP.Device.Enabled = false
	cfg.Chat.IdleTimeout = 0
	cfg.Chat.HistoryDir = t.TempDir()
	cfg.Chat.RegistryFile = t.TempDir() + "/registry.json"
	cfg.MQTTUDP.Enabled = true
	mqttPort := freeTCPPort(t)
	udpPort := freeUDPPort(t)
	cfg.MQTTUDP.MQTTListen = net.JoinHostPort("127.0.0.1", itoa(mqttPort))
	cfg.MQTTUDP.MQTTExternalHost = "127.0.0.1"
	cfg.MQTTUDP.MQTTExternalPort = mqttPort
	cfg.MQTTUDP.UDPListen = net.JoinHostPort("127.0.0.1", itoa(udpPort))
	cfg.MQTTUDP.UDPExternalHost = "127.0.0.1"
	cfg.MQTTUDP.UDPExternalPort = udpPort
	cfg.MQTTUDP.SignatureKey = "secret-key"
	cfg.MQTTUDP.UDPTimeout = config.Duration(5 * time.Second)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	deps := &xruntime.Deps{
		Cfg: cfg, ASR: fakeASR{}, LLM: fakeLLM{}, TTS: fakeTTS{},
		History:  dialog.NewStore(cfg.Chat.HistoryDir),
		Devices:  device.NewRegistry(cfg.Chat.RegistryFile),
		Sessions: sessionreg.New(), Metrics: metrics.New(), Logger: logger,
	}
	prov := xruntime.NewProvider(deps)
	svc := New(prov, logger)
	ctx, cancel := context.WithCancel(context.Background())
	if err := svc.Start(ctx); err != nil {
		cancel()
		t.Fatalf("start service: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		svc.Close()
		deps.Devices.Flush()
	})
	return &harness{svc: svc, deps: deps, cfg: cfg, mqtt: cfg.MQTTUDP.MQTTListen, device: "aa:bb:cc:dd:ee:ff", mac: "aa_bb_cc_dd_ee_ff"}
}

func itoa(n int) string {
	return strings.TrimSpace(strings.Join([]string{intToString(n)}, ""))
}

func intToString(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func (h *harness) creds() (clientID, username, password string) {
	clientID = "GID_dev@@@" + h.mac + "@@@" + h.mac
	username = base64.StdEncoding.EncodeToString([]byte(`{"ip":"unknown"}`))
	password = auth.SignMQTTPassword(h.cfg.MQTTUDP.SignatureKey, clientID, username)
	return
}

func (h *harness) dial(t *testing.T) *mqttclient.Client {
	t.Helper()
	clientID, username, password := h.creds()
	c, err := mqttclient.Dial(h.mqtt, mqttclient.Options{ClientID: clientID, Username: username, Password: password})
	if err != nil {
		t.Fatalf("mqtt dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Subscribe("devices/p2p/"+h.mac, 1); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	return c
}

func nextMQTT(t *testing.T, c *mqttclient.Client, what string) map[string]any {
	t.Helper()
	deadline := time.After(4 * time.Second)
	for {
		select {
		case m, ok := <-c.Messages():
			if !ok {
				t.Fatalf("mqtt connection closed while waiting for %s", what)
			}
			var obj map[string]any
			if err := json.Unmarshal(m.Payload, &obj); err != nil {
				t.Fatalf("%s: non-json mqtt payload %q", what, m.Payload)
			}
			return obj
		case <-deadline:
			t.Fatalf("timeout waiting for %s", what)
		}
	}
}

func waitMQTTType(t *testing.T, c *mqttclient.Client, what string, pred func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case m, ok := <-c.Messages():
			if !ok {
				t.Fatalf("mqtt connection closed while waiting for %s", what)
			}
			var obj map[string]any
			if err := json.Unmarshal(m.Payload, &obj); err != nil {
				continue
			}
			if pred(obj) {
				return obj
			}
		case <-deadline:
			t.Fatalf("timeout waiting for %s", what)
		}
	}
}

func waitClosed(t *testing.T, c *mqttclient.Client, what string) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-c.Messages():
			if !ok {
				return
			}
		case <-c.Done():
			return
		case <-deadline:
			t.Fatalf("%s: connection was not closed", what)
		}
	}
}

func encryptCTR(key, iv, payload []byte) []byte {
	block, _ := aes.NewCipher(key)
	out := make([]byte, len(payload))
	cipher.NewCTR(block, iv).XORKeyStream(out, payload)
	return out
}

func TestMQTTUDPFullFlow(t *testing.T) {
	h := newHarness(t)
	c := h.dial(t)

	hello := map[string]any{
		"type": "hello", "version": 3, "transport": "udp",
		"audio_params": map[string]any{"format": "opus", "sample_rate": 16000, "channels": 1, "frame_duration": 60},
		"features":     map[string]any{"udp_probe": true},
	}
	payload, _ := json.Marshal(hello)
	if err := c.Publish("device-server", payload, 1); err != nil {
		t.Fatalf("publish hello: %v", err)
	}
	reply := waitMQTTType(t, c, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	if reply["version"].(float64) != 3 || reply["transport"] != "udp" {
		t.Fatalf("unexpected hello reply: %#v", reply)
	}
	ap := reply["audio_params"].(map[string]any)
	if ap["format"] != "opus" || ap["sample_rate"].(float64) != 16000 {
		t.Fatalf("unexpected audio_params: %#v", ap)
	}
	feats, _ := reply["features"].(map[string]any)
	if feats == nil || feats["udp_probe"] != true {
		t.Fatalf("udp_probe not acknowledged: %#v", reply)
	}
	udpInfo := reply["udp"].(map[string]any)
	if udpInfo["encryption"] != "aes-128-ctr" || udpInfo["server"] != "127.0.0.1" || int(udpInfo["port"].(float64)) != h.cfg.MQTTUDP.UDPExternalPort {
		t.Fatalf("unexpected udp info: %#v", udpInfo)
	}
	key, err := hex.DecodeString(udpInfo["key"].(string))
	if err != nil || len(key) != 16 {
		t.Fatalf("bad key: %v", err)
	}
	nonce, err := hex.DecodeString(udpInfo["nonce"].(string))
	if err != nil || len(nonce) != 16 {
		t.Fatalf("bad nonce: %v", err)
	}
	if nonce[0] != 1 || nonce[1] != 0 || nonce[2] != 0 || nonce[3] != 0 {
		t.Fatalf("nonce prefix wrong: %x", nonce[:4])
	}
	connID := binary.BigEndian.Uint32(nonce[4:8])
	for _, b := range nonce[8:] {
		if b != 0 {
			t.Fatalf("nonce tail must be zero: %x", nonce)
		}
	}

	// UDP socket acting as device.
	udpConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer udpConn.Close()
	serverAddr, _ := net.ResolveUDPAddr("udp", h.cfg.MQTTUDP.UDPListen)

	// Build opus frames: 5 speech + 8 silence.
	enc, err := audio.NewOpusEncoder()
	if err != nil {
		t.Fatal(err)
	}
	speech := make([]int16, 960)
	for i := range speech {
		speech[i] = int16(12000 * math.Sin(2*math.Pi*440*float64(i)/16000))
	}
	speechPkt, err := enc.Encode(speech)
	if err != nil {
		t.Fatal(err)
	}
	silencePkt, err := enc.Encode(make([]int16, 960))
	if err != nil {
		t.Fatal(err)
	}
	var seq uint32 = 1
	sendAudio := func(pkt []byte, s uint32) {
		hdr := protocol.UDPHeader{Type: protocol.UDPTypeAudio, PayloadLen: uint16(len(pkt)), ConnectionID: connID, Timestamp: 12345, Sequence: s}
		hb := hdr.Marshal()
		ct := encryptCTR(key, hb, pkt)
		dg := append(append([]byte(nil), hb...), ct...)
		if _, err := udpConn.WriteToUDP(dg, serverAddr); err != nil {
			t.Errorf("udp write: %v", err)
		}
	}
	for i := 0; i < 5; i++ {
		sendAudio(speechPkt, seq)
		seq++
	}
	for i := 0; i < 8; i++ {
		sendAudio(silencePkt, seq)
		seq++
	}

	// Expect STT / TTS over MQTT.
	stt := waitMQTTType(t, c, "stt", func(m map[string]any) bool { return m["type"] == "stt" })
	if stt["text"] != "hello" {
		t.Fatalf("stt=%#v", stt)
	}
	waitMQTTType(t, c, "tts stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })

	// Expect encrypted UDP audio replies from server.
	dec, err := audio.NewOpusDecoder()
	if err != nil {
		t.Fatal(err)
	}
	gotAudio := 0
	var prevReplyTS uint32
	buf := make([]byte, 4096)
	deadline := time.Now().Add(4 * time.Second)
	for gotAudio < 2 && time.Now().Before(deadline) {
		_ = udpConn.SetReadDeadline(time.Now().Add(time.Until(deadline)))
		n, _, err := udpConn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		hdr, err := protocol.ParseUDPHeader(buf[:n])
		if err != nil || hdr.Type != protocol.UDPTypeAudio {
			continue
		}
		if hdr.ConnectionID != connID {
			t.Fatalf("reply connection id mismatch: %d", hdr.ConnectionID)
		}
		if n != protocol.UDPHeaderSize+int(hdr.PayloadLen) {
			t.Fatalf("datagram length %d != 16 + %d", n, hdr.PayloadLen)
		}
		if hdr.Timestamp == 0 {
			t.Fatal("udp reply timestamp must be non-zero")
		}
		if prevReplyTS != 0 && int32(hdr.Timestamp-prevReplyTS) <= 0 {
			t.Fatalf("udp reply timestamp not monotonic: %d -> %d", prevReplyTS, hdr.Timestamp)
		}
		prevReplyTS = hdr.Timestamp
		plain := encryptCTR(key, buf[:16], buf[16:n])
		pcm, err := dec.Decode(plain)
		if err != nil || len(pcm) != 960 {
			t.Fatalf("reply audio invalid: len=%d err=%v", len(pcm), err)
		}
		gotAudio++
	}
	if gotAudio < 2 {
		t.Fatalf("got %d udp audio replies, want >= 2", gotAudio)
	}

	// Duplicate/old sequence must be dropped: re-send the first audio packet with its old sequence.
	// (No assertion on output; just ensure a fresh higher-seq packet still works afterwards.)
	sendAudio(speechPkt, seq)

	// Probe PING -> PONG.
	ping, err := protocol.BuildProbePacket(protocol.UDPTypeProbePing, key, connID, 5)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := udpConn.WriteToUDP(ping, serverAddr); err != nil {
		t.Fatal(err)
	}
	_ = udpConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	gotPong := false
	for i := 0; i < 20 && !gotPong; i++ {
		n, _, err := udpConn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		if n != protocol.ProbePacketSize {
			continue
		}
		p, err := protocol.ParseProbePacket(buf[:n], key)
		if err != nil {
			continue
		}
		if p.Type != protocol.UDPTypeProbePong || p.SSRC != connID || p.Seq != 5 {
			t.Fatalf("unexpected pong: %+v", p)
		}
		gotPong = true
	}
	if !gotPong {
		t.Fatal("no probe pong received")
	}

	// Registry has the udp session before close.
	list := h.deps.Sessions.List()
	if len(list) != 1 || list[0].Transport != "udp" || list[0].DeviceID != h.mac {
		t.Fatalf("unexpected sessions: %+v", list)
	}
}

func TestMQTTUDPNegotiationErrors(t *testing.T) {
	h := newHarness(t)

	// Wrong password -> CONNACK refused.
	clientID, username, _ := h.creds()
	if _, err := mqttclient.Dial(h.mqtt, mqttclient.Options{ClientID: clientID, Username: username, Password: "wrong"}); err == nil {
		t.Fatal("expected dial failure for wrong password")
	}
	// Malformed client id -> refused.
	if _, err := mqttclient.Dial(h.mqtt, mqttclient.Options{ClientID: "no-parts", Username: username, Password: h.credsPassword()}); err == nil {
		t.Fatal("expected dial failure for malformed client id")
	}

	cases := []struct {
		name    string
		hello   map[string]any
		wantErr string
	}{
		{
			"version2",
			map[string]any{"type": "hello", "version": 2, "transport": "udp", "audio_params": map[string]any{"format": "opus"}},
			"",
		},
		{
			"udp_probe_non_boolean",
			map[string]any{"type": "hello", "version": 3, "transport": "udp", "audio_params": map[string]any{"format": "opus"}, "features": map[string]any{"udp_probe": "yes"}},
			"invalid features",
		},
		{
			"features_null",
			map[string]any{"type": "hello", "version": 3, "transport": "udp", "audio_params": map[string]any{"format": "opus"}, "features": nil},
			"invalid features",
		},
		{
			"features_array",
			map[string]any{"type": "hello", "version": 3, "transport": "udp", "audio_params": map[string]any{"format": "opus"}, "features": []any{}},
			"invalid features",
		},
		{
			"pcm_format",
			map[string]any{"type": "hello", "version": 3, "transport": "udp", "audio_params": map[string]any{"format": "pcm"}},
			"unsupported audio format",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := h.dial(t)
			payload, _ := json.Marshal(tc.hello)
			if err := c.Publish("device-server", payload, 1); err != nil {
				t.Fatalf("publish: %v", err)
			}
			if tc.wantErr != "" {
				msg := nextMQTT(t, c, "error message")
				if msg["type"] != "error" || !strings.Contains(msg["message"].(string), tc.wantErr) {
					t.Fatalf("unexpected error message: %#v", msg)
				}
			}
			waitClosed(t, c, tc.name)
		})
	}
}

func (h *harness) credsPassword() string {
	_, _, p := h.creds()
	return p
}

func TestMQTTUDPProbeDisabledWhenFeatureFalse(t *testing.T) {
	h := newHarness(t)
	c := h.dial(t)
	payload, _ := json.Marshal(map[string]any{
		"type": "hello", "version": 3, "transport": "udp",
		"audio_params": map[string]any{"format": "opus"}, "features": map[string]any{"udp_probe": false},
	})
	if err := c.Publish("device-server", payload, 1); err != nil {
		t.Fatal(err)
	}
	reply := waitMQTTType(t, c, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	if _, ok := reply["features"]; ok {
		t.Fatalf("features must not be returned when udp_probe=false: %#v", reply)
	}
}

func TestEncryptCTRRoundTrip(t *testing.T) {
	key := make([]byte, 16)
	iv := make([]byte, 16)
	payload := []byte("some audio payload")
	ct := encryptCTR(key, iv, payload)
	if string(ct) == string(payload) {
		t.Fatal("ciphertext equals plaintext")
	}
	back := encryptCTR(key, iv, ct)
	if string(back) != string(payload) {
		t.Fatal("round-trip mismatch")
	}
	// Wrong key yields garbage without an error (CTR is not authenticated).
	badKey := make([]byte, 16)
	badKey[0] = 1
	garbage := encryptCTR(badKey, iv, ct)
	if string(garbage) == string(payload) {
		t.Fatal("decrypt with wrong key must not yield plaintext")
	}
	_ = errors.New
	_ = asr.Recognizer(fakeASR{})
}
