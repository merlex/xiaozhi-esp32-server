package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
)

func TestE2ETransportProtocolV2AndV3(t *testing.T) {
	mock := &mockProviders{transcript: "hello e2e", ttsFrames: 2}
	provSrv := httptest.NewServer(mock.handler())
	defer provSrv.Close()
	ta := startApp(t, provSrv.URL, false, 0, 0)

	ota := ta.ota(t, "aa:bb:cc:dd:ee:01", "devboard")
	if ota.Websocket == nil || ota.Websocket.Version != 1 {
		t.Fatalf("expected default websocket.version=1 in OTA: %+v", ota.Websocket)
	}

	for _, ver := range []int{2, 3} {
		t.Run(fmt.Sprintf("v%d", ver), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			h := http.Header{}
			h.Set("device-id", "aa:bb:cc:dd:ee:0"+fmt.Sprint(ver))
			h.Set("client-id", "cid")
			h.Set("Protocol-Version", fmt.Sprint(ver))
			conn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/xiaozhi/v1/", ta.wsPort), &websocket.DialOptions{HTTPHeader: h})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(websocket.StatusNormalClosure, "")
			hello, _ := json.Marshal(map[string]any{
				"type": "hello", "version": ver, "transport": "websocket",
				"audio_params": map[string]any{"format": "opus", "sample_rate": 16000, "channels": 1, "frame_duration": 60},
			})
			if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
				t.Fatal(err)
			}
			typ, data, err := conn.Read(ctx)
			if err != nil || typ != websocket.MessageText {
				t.Fatalf("hello reply: typ=%v err=%v", typ, err)
			}
			var reply map[string]any
			if err := json.Unmarshal(data, &reply); err != nil {
				t.Fatal(err)
			}
			if int(reply["version"].(float64)) != ver {
				t.Fatalf("reply version=%v want %d", reply["version"], ver)
			}
			if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"listen","state":"detect","text":"hi"}`)); err != nil {
				t.Fatal(err)
			}
			dec, err := audio.NewOpusDecoder()
			if err != nil {
				t.Fatal(err)
			}
			gotAudio := 0
			var prevTS uint32
			for gotAudio == 0 {
				typ, data, err := conn.Read(ctx)
				if err != nil {
					t.Fatalf("read: %v", err)
				}
				if typ != websocket.MessageBinary {
					continue
				}
				var payload []byte
				if ver == 2 {
					f, err := protocol.DecodeWSBinaryV2(data)
					if err != nil {
						t.Fatalf("decode v2: %v", err)
					}
					if f.Type != protocol.WSBinaryTypeOpus || f.Timestamp == 0 {
						t.Fatalf("bad v2 frame: %+v", f)
					}
					if prevTS != 0 && int32(f.Timestamp-prevTS) <= 0 {
						t.Fatalf("non-monotonic v2 timestamp: %d -> %d", prevTS, f.Timestamp)
					}
					prevTS = f.Timestamp
					payload = f.Payload
				} else {
					f, err := protocol.DecodeWSBinaryV3(data)
					if err != nil {
						t.Fatalf("decode v3: %v", err)
					}
					if f.Type != protocol.WSBinaryTypeOpus {
						t.Fatalf("bad v3 frame: %+v", f)
					}
					payload = f.Payload
				}
				out, err := dec.Decode(payload)
				if err != nil || len(out) != 960 {
					t.Fatalf("decode opus: len=%d err=%v", len(out), err)
				}
				gotAudio++
			}
		})
	}
}
