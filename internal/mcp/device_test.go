package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

func TestDeviceClientWarmupListCallTimeoutAndClose(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	var mu sync.Mutex
	var sawWithUserToolsFalse bool
	var dc *DeviceClient
	dc = NewDeviceClient("sess-1", func(msg protocol.MCPMessage) error {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if err := json.Unmarshal(msg.Payload, &req); err != nil {
			return err
		}
		go func() {
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": ProtocolVersion}
			case "tools/list":
				if v, ok := req.Params["withUserTools"].(bool); ok && !v {
					mu.Lock()
					sawWithUserToolsFalse = true
					mu.Unlock()
				}
				result = map[string]any{
					"tools": []map[string]any{
						{"name": "self.audio_speaker.set_volume", "description": "set volume"},
					},
				}
			case "tools/call":
				if req.Params["name"] == "slow" {
					return // simulate timeout
				}
				args, _ := req.Params["arguments"].(map[string]any)
				result = map[string]any{
					"content": []map[string]any{{"type": "text", "text": "ok:" + args["v"].(string)}},
				}
			}
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			dc.HandlePayload(b)
		}()
		return nil
	}, 80*time.Millisecond, nil)
	defer dc.Close()

	// Unknown / missing id payloads are safely dropped.
	dc.HandlePayload(json.RawMessage(`{"jsonrpc":"2.0","result":{}}`))
	dc.HandlePayload(json.RawMessage(`{"jsonrpc":"2.0","id":999,"result":{}}`))

	if err := dc.Warmup(context.Background()); err != nil {
		t.Fatalf("Warmup: %v", err)
	}
	mu.Lock()
	ok := sawWithUserToolsFalse
	mu.Unlock()
	if !ok {
		t.Fatal("tools/list must send withUserTools: false")
	}
	defs, err := dc.List(context.Background())
	if err != nil || len(defs) != 1 || defs[0].Name != "device__self_audio_speaker_set_volume" || !defs[0].SessionOnly {
		t.Fatalf("unexpected device tools: %+v err=%v", defs, err)
	}
	res, err := dc.Call(context.Background(), tools.CallContext{SessionID: "sess-1"}, "self.audio_speaker.set_volume", json.RawMessage(`{"v":"50"}`))
	if err != nil || res.Content != "ok:50" {
		t.Fatalf("Call: %+v err=%v", res, err)
	}
	if _, err := dc.Call(context.Background(), tools.CallContext{Admin: true}, "self.audio_speaker.set_volume", nil); err == nil {
		t.Fatal("admin call to device tool must fail")
	}
	if _, err := dc.Call(context.Background(), tools.CallContext{}, "slow", nil); err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("expected timeout error, got %v", err)
	}
}
