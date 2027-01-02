// Command simdevice simulates a xiaozhi-esp32 device: OTA -> WebSocket or MQTT+UDP voice turn.
package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/mqttclient"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
)

func main() {
	otaURL := flag.String("ota", "http://127.0.0.1:8003/xiaozhi/ota/", "OTA endpoint URL")
	deviceID := flag.String("device-id", "aa:bb:cc:dd:ee:ff", "device id")
	clientID := flag.String("client-id", "sim-device", "client id")
	wavPath := flag.String("wav", "", "16-bit PCM WAV file to stream (optional; a generated tone is used if empty)")
	text := flag.String("text", "", "if set, send listen/detect text instead of audio")
	transport := flag.String("transport", "auto", "auto | ws | mqtt")
	timeout := flag.Duration("timeout", 30*time.Second, "overall timeout")
	repeats := flag.Int("repeats", 1, "number of turns")
	mcpEnabled := flag.Bool("mcp", false, "advertise features.mcp and answer mock device MCP requests")
	abortAfter := flag.Duration("abort-after", 0, "if > 0, send abort after this duration during streaming")
	abortReason := flag.String("abort-reason", "", "optional abort.reason (e.g. wake_word_detected)")
	wsVersion := flag.Int("ws-version", 0, "WebSocket binary protocol version (0 = from OTA websocket.version, else 1 | 2 | 3)")
	listenMode := flag.String("listen-mode", "auto", "listen mode: auto | manual | realtime")
	aecEnabled := flag.Bool("aec", false, "advertise features.aec in hello")
	glyphPush := flag.Bool("glyph-push", false, "advertise features.glyph_push in hello")
	textFontBundle := flag.String("text-font-bundle", "", "optional hello.text_font.bundle (e.g. noto-v1)")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	ota, err := fetchOTA(ctx, *otaURL, *deviceID, *clientID)
	if err != nil {
		fatal("ota: %v", err)
	}
	tr := *transport
	if tr == "auto" {
		if ota.MQTT != nil {
			tr = "mqtt"
		} else {
			tr = "ws"
		}
	}
	pcm, sampleRate, err := loadAudio(*wavPath)
	if err != nil {
		fatal("audio: %v", err)
	}
	if sampleRate != 16000 {
		pcm = audio.Resample(pcm, sampleRate, 16000)
	}

	wsVer := *wsVersion
	if wsVer == 0 && ota.Websocket != nil {
		wsVer = ota.Websocket.Version
	}
	if wsVer == 0 {
		wsVer = 1
	}
	for i := 0; i < *repeats; i++ {
		switch tr {
		case "ws":
			if ota.Websocket == nil {
				fatal("OTA response has no websocket block")
			}
			if err := runWS(ctx, ota.Websocket.URL, *deviceID, *clientID, ota.Websocket.Token, *text, pcm, *mcpEnabled, *abortAfter, *abortReason, wsVer, *listenMode, *aecEnabled, *glyphPush, *textFontBundle); err != nil {
				fatal("ws turn %d: %v", i+1, err)
			}
		case "mqtt":
			if ota.MQTT == nil {
				fatal("OTA response has no mqtt block")
			}
			if err := runMQTT(ctx, ota.MQTT, *text, pcm, *mcpEnabled, *abortAfter, *abortReason, *listenMode, *aecEnabled, *glyphPush, *textFontBundle); err != nil {
				fatal("mqtt turn %d: %v", i+1, err)
			}
		default:
			fatal("unknown transport %q", tr)
		}
	}
	fmt.Println("done: all turns completed")
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

func fetchOTA(ctx context.Context, url, deviceID, clientID string) (*protocol.OTAResponse, error) {
	body := `{"application":{"version":"1.0.0"}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("device-id", deviceID)
	req.Header.Set("client-id", clientID)
	req.Header.Set("device-model", "simdevice")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, raw)
	}
	var out protocol.OTAResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func loadAudio(path string) ([]int16, int, error) {
	if path == "" {
		pcm := make([]int16, 16000)
		for i := range pcm {
			pcm[i] = int16(12000 * math.Sin(2*math.Pi*440*float64(i)/16000))
		}
		return pcm, 16000, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	// Minimal RIFF/WAVE parser: 16-bit PCM mono/stereo.
	if len(raw) < 12 || string(raw[:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		return nil, 0, fmt.Errorf("not a wav file")
	}
	var sampleRate, channels, bits int
	var data []byte
	for i := 12; i+8 <= len(raw); {
		id := string(raw[i : i+4])
		size := int(binary.LittleEndian.Uint32(raw[i+4 : i+8]))
		body := raw[i+8:]
		if size > len(body) {
			size = len(body)
		}
		switch id {
		case "fmt ":
			if size >= 16 {
				format := binary.LittleEndian.Uint16(body[0:2])
				channels = int(binary.LittleEndian.Uint16(body[2:4]))
				sampleRate = int(binary.LittleEndian.Uint32(body[4:8]))
				bits = int(binary.LittleEndian.Uint16(body[14:16]))
				if format != 1 {
					return nil, 0, fmt.Errorf("only PCM wav supported")
				}
			}
		case "data":
			data = body[:size]
		}
		i += 8 + size + size%2
	}
	if data == nil || bits != 16 || channels < 1 {
		return nil, 0, fmt.Errorf("unsupported wav (bits=%d channels=%d)", bits, channels)
	}
	n := len(data) / 2 / channels
	pcm := make([]int16, n)
	for i := 0; i < n; i++ {
		var sum int32
		for c := 0; c < channels; c++ {
			off := (i*channels + c) * 2
			sum += int32(int16(binary.LittleEndian.Uint16(data[off:])))
		}
		pcm[i] = int16(sum / int32(channels))
	}
	return pcm, sampleRate, nil
}

func encodeFrames(pcm []int16) ([][]byte, error) {
	enc, err := audio.NewOpusEncoder()
	if err != nil {
		return nil, err
	}
	// Pad to 60ms frames.
	if rem := len(pcm) % 960; rem != 0 {
		padded := make([]int16, len(pcm)+(960-rem))
		copy(padded, pcm)
		pcm = padded
	}
	var frames [][]byte
	for i := 0; i+960 <= len(pcm); i += 960 {
		b, err := enc.Encode(pcm[i : i+960])
		if err != nil {
			return nil, err
		}
		frames = append(frames, b)
	}
	// Append 8 silence frames to trigger end-of-speech.
	silence, _ := enc.Encode(make([]int16, 960))
	for i := 0; i < 8; i++ {
		frames = append(frames, silence)
	}
	return frames, nil
}

func handleMockDeviceMCP(sessionID string, payload json.RawMessage) *protocol.MCPMessage {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(payload, &req); err != nil || len(req.ID) == 0 {
		return nil
	}
	var result any
	var rpcErr map[string]any
	switch req.Method {
	case "server/discover":
		rpcErr = map[string]any{"code": -32601, "message": "Method not implemented"}
	case "initialize":
		result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}}
	case "tools/list":
		result = map[string]any{
			"tools": []map[string]any{{
				"name":        "self.audio_speaker.set_volume",
				"description": "Set device speaker volume",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"volume": map[string]any{"type": "integer"}}},
			}},
		}
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(req.Params, &p)
		result = map[string]any{
			"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("volume set: %v", p.Arguments["volume"])}},
		}
	default:
		return nil
	}
	inner := map[string]any{
		"jsonrpc": "2.0",
		"id":      req.ID,
	}
	if rpcErr != nil {
		inner["error"] = rpcErr
	} else {
		inner["result"] = result
	}
	raw, _ := json.Marshal(inner)
	return &protocol.MCPMessage{Type: "mcp", SessionID: sessionID, Payload: raw}
}

func buildHello(version int, transport string, mcpEnabled, aecEnabled, glyphPush bool, textFontBundle string) []byte {
	feats := map[string]any{"aec": aecEnabled, "mcp": mcpEnabled}
	if glyphPush {
		feats["glyph_push"] = true
	}
	obj := map[string]any{
		"type":         "hello",
		"version":      version,
		"transport":    transport,
		"audio_params": map[string]any{"format": "opus", "sample_rate": 16000, "channels": 1, "frame_duration": 60},
		"features":     feats,
	}
	if textFontBundle != "" {
		obj["text_font"] = map[string]any{"bundle": textFontBundle, "charset": "common", "size": 20, "bpp": 4}
	}
	b, _ := json.Marshal(obj)
	return b
}

func buildAbort(reason string) []byte {
	obj := map[string]any{"type": "abort"}
	if reason != "" {
		obj["reason"] = reason
	}
	b, _ := json.Marshal(obj)
	return b
}

func runWS(ctx context.Context, url, deviceID, clientID, token, text string, pcm []int16, mcpEnabled bool, abortAfter time.Duration, abortReason string, wsVersion int, listenMode string, aecEnabled, glyphPush bool, textFontBundle string) error {
	h := http.Header{}
	h.Set("device-id", deviceID)
	h.Set("client-id", clientID)
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	if wsVersion >= 1 && wsVersion <= 3 {
		h.Set("Protocol-Version", fmt.Sprintf("%d", wsVersion))
	}
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	conn.SetReadLimit(256 * 1024)

	hello := buildHello(wsVersion, "websocket", mcpEnabled, aecEnabled, glyphPush, textFontBundle)
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		return err
	}
	// Wait for the server hello reply before sending listen/audio frames.
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("wait hello: %w", err)
		}
		if typ != websocket.MessageText {
			continue
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["type"] == "error" {
			return fmt.Errorf("server error: %v", m["message"])
		}
		if m["type"] == "hello" {
			if v, ok := m["version"].(float64); ok && v >= 1 && v <= 3 {
				wsVersion = int(v)
			}
			break
		}
	}
	if mcpEnabled {
		// Brief pause allows async device MCP warmup before sending the utterance.
		time.Sleep(150 * time.Millisecond)
	}
	if abortAfter > 0 {
		go func() {
			t := time.NewTimer(abortAfter)
			defer t.Stop()
			select {
			case <-t.C:
				_ = conn.Write(ctx, websocket.MessageText, buildAbort(abortReason))
			case <-ctx.Done():
			}
		}()
	}

	if text != "" {
		msg, _ := json.Marshal(map[string]any{"type": "listen", "state": "detect", "mode": listenMode, "text": text})
		if err := conn.Write(ctx, websocket.MessageText, msg); err != nil {
			return err
		}
	} else {
		if listenMode != "" {
			start, _ := json.Marshal(map[string]any{"type": "listen", "state": "start", "mode": listenMode})
			if err := conn.Write(ctx, websocket.MessageText, start); err != nil {
				return err
			}
		}
		frames, err := encodeFrames(pcm)
		if err != nil {
			return err
		}
		ts := uint32(time.Now().UnixMilli())
		for _, f := range frames {
			wire := f
			switch wsVersion {
			case 2:
				b, err := protocol.EncodeWSBinaryV2(protocol.WSBinaryTypeOpus, ts, f)
				if err != nil {
					return err
				}
				wire = b
				ts += protocol.FrameDurationMS
			case 3:
				b, err := protocol.EncodeWSBinaryV3(protocol.WSBinaryTypeOpus, f)
				if err != nil {
					return err
				}
				wire = b
			}
			if err := conn.Write(ctx, websocket.MessageBinary, wire); err != nil {
				return err
			}
		}
	}
	var stt string
	audioFrames := 0
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("read: %w (stt=%q audio=%d)", err, stt, audioFrames)
		}
		if typ == websocket.MessageBinary {
			switch wsVersion {
			case 2:
				if _, err := protocol.DecodeWSBinaryV2(data); err != nil {
					return fmt.Errorf("invalid v2 frame: %w", err)
				}
			case 3:
				if _, err := protocol.DecodeWSBinaryV3(data); err != nil {
					return fmt.Errorf("invalid v3 frame: %w", err)
				}
			}
			audioFrames++
			continue
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		switch m["type"] {
		case "mcp":
			if mcpEnabled {
				var mm protocol.MCPMessage
				if json.Unmarshal(data, &mm) == nil {
					if resp := handleMockDeviceMCP(mm.SessionID, mm.Payload); resp != nil {
						b, _ := json.Marshal(resp)
						_ = conn.Write(ctx, websocket.MessageText, b)
					}
				}
			}
		case "stt":
			stt, _ = m["text"].(string)
			fmt.Printf("ws stt: %s glyph_push=%v\n", stt, m["glyph_push"] != nil)
		case "tts":
			fmt.Printf("ws tts: state=%v text=%v glyph_push=%v\n", m["state"], m["text"], m["glyph_push"] != nil)
			if m["state"] == "stop" {
				fmt.Printf("ws turn complete: audio_frames=%d\n", audioFrames)
				return nil
			}
		case "llm":
			fmt.Printf("ws llm: emotion=%v text=%v\n", m["emotion"], m["text"])
		case "notify":
			fmt.Printf("ws notify: audio_url=%v subtitles=%v\n", m["audio_url"], m["subtitles"])
		case "alert":
			fmt.Printf("ws alert: status=%v message=%v emotion=%v\n", m["status"], m["message"], m["emotion"])
		case "system":
			fmt.Printf("ws system: command=%v\n", m["command"])
		case "custom":
			fmt.Printf("ws custom: payload=%v\n", m["payload"])
		case "error":
			return fmt.Errorf("server error: %v", m["message"])
		}
	}
}

func runMQTT(ctx context.Context, m *protocol.OTAMQTT, text string, pcm []int16, mcpEnabled bool, abortAfter time.Duration, abortReason string, listenMode string, aecEnabled, glyphPush bool, textFontBundle string) error {
	c, err := mqttclient.Dial(m.Endpoint, mqttclient.Options{ClientID: m.ClientID, Username: m.Username, Password: m.Password})
	if err != nil {
		return fmt.Errorf("mqtt dial: %w", err)
	}
	defer c.Close()
	if _, err := c.Subscribe(m.SubscribeTopic, 1); err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}
	hello := buildHello(3, "udp", mcpEnabled, aecEnabled, glyphPush, textFontBundle)
	if err := c.Publish(m.PublishTopic, hello, 1); err != nil {
		return err
	}
	// Wait for hello reply.
	var udpInfo struct {
		Server string `json:"server"`
		Port   int    `json:"port"`
		Key    string `json:"key"`
		Nonce  string `json:"nonce"`
	}
	deadline := time.After(5 * time.Second)
	for udpInfo.Key == "" {
		select {
		case msg, ok := <-c.Messages():
			if !ok {
				return fmt.Errorf("mqtt closed before hello reply")
			}
			var h protocol.Hello
			_ = json.Unmarshal(msg.Payload, &h)
			if h.Type != "hello" || h.UDP == nil {
				continue
			}
			udpInfo = struct {
				Server string `json:"server"`
				Port   int    `json:"port"`
				Key    string `json:"key"`
				Nonce  string `json:"nonce"`
			}{h.UDP.Server, h.UDP.Port, h.UDP.Key, h.UDP.Nonce}
		case <-deadline:
			return fmt.Errorf("timeout waiting for hello reply")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	key, err := hex.DecodeString(udpInfo.Key)
	if err != nil || len(key) != 16 {
		return fmt.Errorf("bad udp key")
	}
	nonce, err := hex.DecodeString(udpInfo.Nonce)
	if err != nil || len(nonce) != 16 {
		return fmt.Errorf("bad udp nonce")
	}
	connID := binary.BigEndian.Uint32(nonce[4:8])
	serverAddr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(udpInfo.Server, fmt.Sprintf("%d", udpInfo.Port)))
	if err != nil {
		return err
	}
	udpConn, err := net.DialUDP("udp", nil, serverAddr)
	if err != nil {
		return err
	}
	defer udpConn.Close()

	block, _ := aes.NewCipher(key)
	sendAudio := func(pkt []byte, seq uint32) error {
		hdr := protocol.UDPHeader{Type: protocol.UDPTypeAudio, PayloadLen: uint16(len(pkt)), ConnectionID: connID, Timestamp: uint32(time.Now().UnixMilli()), Sequence: seq}
		hb := hdr.Marshal()
		ct := make([]byte, len(pkt))
		cipher.NewCTR(block, hb).XORKeyStream(ct, pkt)
		_, err := udpConn.Write(append(append([]byte(nil), hb...), ct...))
		return err
	}

	if abortAfter > 0 {
		go func() {
			t := time.NewTimer(abortAfter)
			defer t.Stop()
			select {
			case <-t.C:
				_ = c.Publish(m.PublishTopic, buildAbort(abortReason), 1)
			case <-ctx.Done():
			}
		}()
	}

	if text != "" {
		msg, _ := json.Marshal(map[string]any{"type": "listen", "state": "detect", "mode": listenMode, "text": text})
		if err := c.Publish(m.PublishTopic, msg, 1); err != nil {
			return err
		}
	} else {
		if listenMode != "" {
			start, _ := json.Marshal(map[string]any{"type": "listen", "state": "start", "mode": listenMode})
			if err := c.Publish(m.PublishTopic, start, 1); err != nil {
				return err
			}
		}
		frames, err := encodeFrames(pcm)
		if err != nil {
			return err
		}
		for i, f := range frames {
			if err := sendAudio(f, uint32(i+1)); err != nil {
				return err
			}
		}
	}

	var wg sync.WaitGroup
	wg.Add(1)
	audioCount := 0
	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			_ = udpConn.SetReadDeadline(time.Now().Add(2 * time.Second))
			n, err := udpConn.Read(buf)
			if err != nil {
				return
			}
			if n < protocol.UDPHeaderSize {
				continue
			}
			hdr, err := protocol.ParseUDPHeader(buf[:n])
			if err != nil || hdr.Type != protocol.UDPTypeAudio || hdr.ConnectionID != connID {
				continue
			}
			if n != protocol.UDPHeaderSize+int(hdr.PayloadLen) {
				continue
			}
			plain := make([]byte, n-protocol.UDPHeaderSize)
			cipher.NewCTR(block, buf[:16]).XORKeyStream(plain, buf[16:n])
			audioCount++
		}
	}()

	for {
		select {
		case msg, ok := <-c.Messages():
			if !ok {
				wg.Wait()
				return fmt.Errorf("mqtt closed")
			}
			var obj map[string]any
			_ = json.Unmarshal(msg.Payload, &obj)
			switch obj["type"] {
			case "mcp":
				if mcpEnabled {
					var mm protocol.MCPMessage
					if json.Unmarshal(msg.Payload, &mm) == nil {
						if resp := handleMockDeviceMCP(mm.SessionID, mm.Payload); resp != nil {
							b, _ := json.Marshal(resp)
							_ = c.Publish(m.PublishTopic, b, 1)
						}
					}
				}
			case "stt":
				fmt.Printf("mqtt stt: %v glyph_push=%v\n", obj["text"], obj["glyph_push"] != nil)
			case "tts":
				fmt.Printf("mqtt tts: state=%v text=%v glyph_push=%v\n", obj["state"], obj["text"], obj["glyph_push"] != nil)
				if obj["state"] == "stop" {
					time.Sleep(100 * time.Millisecond)
					_ = udpConn.Close()
					wg.Wait()
					fmt.Printf("mqtt turn complete: udp_audio_datagrams=%d\n", audioCount)
					return nil
				}
			case "llm":
				fmt.Printf("mqtt llm: emotion=%v text=%v\n", obj["emotion"], obj["text"])
			case "notify":
				fmt.Printf("mqtt notify: audio_url=%v subtitles=%v\n", obj["audio_url"], obj["subtitles"])
			case "alert":
				fmt.Printf("mqtt alert: status=%v message=%v emotion=%v\n", obj["status"], obj["message"], obj["emotion"])
			case "system":
				fmt.Printf("mqtt system: command=%v\n", obj["command"])
			case "custom":
				fmt.Printf("mqtt custom: payload=%v\n", obj["payload"])
			case "error":
				_ = udpConn.Close()
				wg.Wait()
				return fmt.Errorf("server error: %v", obj["message"])
			}
		case <-ctx.Done():
			_ = udpConn.Close()
			wg.Wait()
			return ctx.Err()
		}
	}
}
