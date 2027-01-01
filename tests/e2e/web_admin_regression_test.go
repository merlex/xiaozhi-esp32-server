package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/merlex/xiaozhi-esp32-server/internal/mqttclient"
)

func TestWebAdminTTSFailureAcrossTransports(t *testing.T) {
	for _, transport := range []string{"websocket", "mqttudp"} {
		t.Run(transport, func(t *testing.T) {
			providers := (&mockProviders{}).handler()
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/audio/speech" {
					http.Error(w, "TTS unavailable", http.StatusServiceUnavailable)
					return
				}
				providers.ServeHTTP(w, r)
			}))
			defer mock.Close()
			ta := startApp(t, mock.URL, true, freeTCP(t), freeUDP(t))
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()

			deviceID := "tts-error-ws"
			var send func(string) error
			var read func() ([]byte, error)
			if transport == "websocket" {
				headers := http.Header{"Device-Id": []string{deviceID}}
				conn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/xiaozhi/v1/", ta.wsPort), &websocket.DialOptions{HTTPHeader: headers})
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close(websocket.StatusNormalClosure, "")
				send = func(body string) error { return conn.Write(ctx, websocket.MessageText, []byte(body)) }
				read = func() ([]byte, error) {
					_, body, err := conn.Read(ctx)
					return body, err
				}
			} else {
				ota := ta.ota(t, "12:34:56:78:90:ab", "devboard")
				if ota.MQTT == nil {
					t.Fatal("missing MQTT credentials")
				}
				m := ota.MQTT
				client, err := mqttclient.Dial(m.Endpoint, mqttclient.Options{ClientID: m.ClientID, Username: m.Username, Password: m.Password})
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				if _, err := client.Subscribe(m.SubscribeTopic, 1); err != nil {
					t.Fatal(err)
				}
				deviceID = "12_34_56_78_90_ab"
				send = func(body string) error { return client.Publish(m.PublishTopic, []byte(body), 1) }
				read = func() ([]byte, error) {
					select {
					case msg, ok := <-client.Messages():
						if !ok {
							return nil, fmt.Errorf("MQTT connection closed")
						}
						return msg.Payload, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			}
			helloTransport := "websocket"
			if transport == "mqttudp" {
				helloTransport = "udp"
			}
			if err := send(fmt.Sprintf(`{"type":"hello","version":3,"transport":%q,"audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60}}`, helloTransport)); err != nil {
				t.Fatal(err)
			}
			if body, err := read(); err != nil || !strings.Contains(string(body), `"type":"hello"`) {
				t.Fatalf("hello response: %s %v", body, err)
			}
			if err := send(`{"type":"listen","state":"detect","text":"test"}`); err != nil {
				t.Fatal(err)
			}
			for {
				body, err := read()
				if err != nil {
					t.Fatal(err)
				}
				var msg struct{ Type, State string }
				if err := json.Unmarshal(body, &msg); err != nil {
					t.Fatal(err)
				}
				if msg.Type == "tts" && msg.State == "stop" {
					break
				}
			}
			code, raw := adminReq(t, ta.httpURL, http.MethodGet, "/admin/api/statistics?device_id="+deviceID, nil)
			var stats struct {
				Summary struct {
					TurnsOK    int64 `json:"turns_ok"`
					TurnsError int64 `json:"turns_error"`
				} `json:"summary"`
			}
			if err := json.Unmarshal(raw, &stats); err != nil {
				t.Fatal(err)
			}
			if code != http.StatusOK || stats.Summary.TurnsOK != 0 || stats.Summary.TurnsError != 1 {
				t.Fatalf("TTS failure statistics: %d %s", code, raw)
			}
		})
	}
}
