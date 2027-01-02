package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

type rpcReply struct {
	result  any
	rpcErr  *RPCError
	rawResp json.RawMessage
	noReply bool
}

type mockRequest struct {
	ID     json.RawMessage
	Method string
	Params map[string]any
}

func newMockDC(t *testing.T, timeout time.Duration, handler func(req mockRequest) rpcReply, opts ...DeviceOption) (*DeviceClient, *[]mockRequest) {
	t.Helper()
	var mu sync.Mutex
	var requests []mockRequest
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
		mr := mockRequest{ID: req.ID, Method: req.Method, Params: req.Params}
		mu.Lock()
		requests = append(requests, mr)
		mu.Unlock()
		reply := handler(mr)
		if reply.noReply {
			return nil
		}
		var b []byte
		if len(reply.rawResp) > 0 {
			b = reply.rawResp
		} else if reply.rpcErr != nil {
			b, _ = json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   reply.rpcErr,
			})
		} else {
			b, _ = json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  reply.result,
			})
		}
		go dc.HandlePayload(b)
		return nil
	}, timeout, nil, opts...)
	t.Cleanup(dc.Close)
	return dc, &requests
}

func requestMethods(reqs []mockRequest) []string {
	out := make([]string, len(reqs))
	for i := range reqs {
		out[i] = reqs[i].Method
	}
	return out
}

func legacyMock(replyResult func(req mockRequest) rpcReply, extra func(mockRequest) *rpcReply) func(req mockRequest) rpcReply {
	return func(req mockRequest) rpcReply {
		switch req.Method {
		case "server/discover":
			return rpcReply{rpcErr: &RPCError{Code: -32601, Message: "Method not implemented"}}
		case "initialize":
			return rpcReply{result: map[string]any{"protocolVersion": ProtocolVersion}}
		case "tools/list":
			if extra != nil {
				if r := extra(req); r != nil {
					return *r
				}
			}
			return replyResult(req)
		case "tools/call":
			if extra != nil {
				if r := extra(req); r != nil {
					return *r
				}
			}
			return replyResult(req)
		}
		return rpcReply{result: map[string]any{}}
	}
}

func TestDeviceClientLegacyWarmupListCallTimeoutAndClose(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	var mu sync.Mutex
	var sawWithUserToolsFalse bool
	var initializeCalls int
	dc, _ := newMockDC(t, 80*time.Millisecond, func(req mockRequest) rpcReply {
		switch req.Method {
		case "server/discover":
			return rpcReply{rpcErr: &RPCError{Code: -32601, Message: "Method not implemented"}}
		case "initialize":
			mu.Lock()
			initializeCalls++
			mu.Unlock()
			return rpcReply{result: map[string]any{"protocolVersion": ProtocolVersion}}
		case "tools/list":
			if v, ok := req.Params["withUserTools"].(bool); ok && !v {
				mu.Lock()
				sawWithUserToolsFalse = true
				mu.Unlock()
			}
			return rpcReply{result: map[string]any{
				"tools": []map[string]any{
					{"name": "self.audio_speaker.set_volume", "description": "set volume"},
					{"name": "slow", "description": "slow tool"},
				},
			}}
		case "tools/call":
			if req.Params["name"] == "slow" {
				return rpcReply{noReply: true}
			}
			args, _ := req.Params["arguments"].(map[string]any)
			return rpcReply{result: map[string]any{
				"content": []map[string]any{{"type": "text", "text": "ok:" + args["v"].(string)}},
			}}
		}
		return rpcReply{result: map[string]any{}}
	})

	// Unknown / missing id payloads are safely dropped.
	dc.HandlePayload(json.RawMessage(`{"jsonrpc":"2.0","result":{}}`))
	dc.HandlePayload(json.RawMessage(`{"jsonrpc":"2.0","id":999,"result":{}}`))

	if err := dc.Warmup(context.Background()); err != nil {
		t.Fatalf("Warmup: %v", err)
	}
	mu.Lock()
	ok := sawWithUserToolsFalse
	ic := initializeCalls
	mu.Unlock()
	if !ok {
		t.Fatal("tools/list must send withUserTools: false")
	}
	if ic != 1 {
		t.Fatalf("expected one legacy initialize, got %d", ic)
	}
	version, vision := dc.ProtocolInfo()
	if version != ProtocolVersion || vision {
		t.Fatalf("unexpected protocol info: version=%q vision=%v", version, vision)
	}
	defs, err := dc.List(context.Background())
	if err != nil || len(defs) != 2 || defs[0].Name != "device__self_audio_speaker_set_volume" || !defs[0].SessionOnly {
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

func TestDeviceClientModernDiscoveryMetaTTLAndVision(t *testing.T) {
	var discoverCalls atomic.Int32
	var listCalls atomic.Int32
	var callCalls atomic.Int32
	var sawMeta atomic.Bool
	var sawVisionExt atomic.Bool
	var ts atomic.Int64

	dc, _ := newMockDC(t, 300*time.Millisecond, func(req mockRequest) rpcReply {
		switch req.Method {
		case "server/discover":
			discoverCalls.Add(1)
			meta, _ := req.Params["_meta"].(map[string]any)
			if meta["io.modelcontextprotocol/protocolVersion"] == ProtocolVersionModern {
				sawMeta.Store(true)
			}
			return rpcReply{result: map[string]any{
				"supportedVersions": []string{ProtocolVersionModern, ProtocolVersion},
				"capabilities": map[string]any{
					"tools":      map[string]any{},
					"extensions": map[string]any{VisionExtension: map[string]any{}},
				},
				"ttlMs":      40,
				"cacheScope": "private",
			}}
		case "tools/list":
			listCalls.Add(1)
			meta, _ := req.Params["_meta"].(map[string]any)
			if meta["io.modelcontextprotocol/protocolVersion"] == ProtocolVersionModern {
				sawMeta.Store(true)
			}
			if v, ok := req.Params["withUserTools"].(bool); !ok || v {
				t.Errorf("model tools/list must send withUserTools:false, got %#v", req.Params["withUserTools"])
			}
			return rpcReply{result: map[string]any{
				"ttlMs": 40,
				"tools": []map[string]any{
					{"name": "self.camera.take_photo", "description": "camera"},
					{"name": "self.reboot", "description": "user only", "annotations": map[string]any{"audience": []string{"user"}}},
				},
			}}
		case "tools/call":
			callCalls.Add(1)
			meta, _ := req.Params["_meta"].(map[string]any)
			caps, _ := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
			exts, _ := caps["extensions"].(map[string]any)
			vision, _ := exts[VisionExtension].(map[string]any)
			if vision["url"] == "https://vision.example/explain" && vision["token"] == "tok" {
				sawVisionExt.Store(true)
			}
			if req.Params["name"] == "self.camera.take_photo" {
				return rpcReply{result: map[string]any{
					"content": []map[string]any{{"type": "text", "text": "red cup"}},
					"isError": false,
				}}
			}
			return rpcReply{result: map[string]any{"content": []map[string]any{{"type": "image", "mimeType": "image/jpeg", "data": "YWJj"}}}}
		}
		return rpcReply{result: map[string]any{}}
	}, WithVisionProvider(func(ttl time.Duration) (string, string, time.Time, error) {
		ts.Store(int64(ttl))
		return "https://vision.example/explain", "tok", time.Now().Add(ttl), nil
	}), WithCameraTimeout(45*time.Second))

	if err := dc.Warmup(context.Background()); err != nil {
		t.Fatalf("Warmup: %v", err)
	}
	version, vision := dc.ProtocolInfo()
	if version != ProtocolVersionModern || !vision {
		t.Fatalf("protocol=%q vision=%v", version, vision)
	}
	if !sawMeta.Load() || discoverCalls.Load() != 1 {
		t.Fatalf("discover meta/calls: meta=%v calls=%d", sawMeta.Load(), discoverCalls.Load())
	}
	defs, err := dc.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 1 || defs[0].Original != "self.camera.take_photo" {
		t.Fatalf("user-only tool leaked into model catalog: %+v", defs)
	}
	if defs[0].TimeoutOverride != 45*time.Second {
		t.Fatalf("camera timeout override=%v", defs[0].TimeoutOverride)
	}
	// TTL expiry triggers lazy modern list refresh.
	time.Sleep(70 * time.Millisecond)
	if _, err := dc.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	if listCalls.Load() < 2 {
		t.Fatalf("expected lazy tools/list refresh after ttl, calls=%d", listCalls.Load())
	}
	res, err := dc.Call(context.Background(), tools.CallContext{SessionID: "s"}, "self.camera.take_photo", json.RawMessage(`{"question":"what?"}`))
	if err != nil || res.Content != "red cup" {
		t.Fatalf("camera call: %+v err=%v", res, err)
	}
	if !sawVisionExt.Load() || callCalls.Load() != 1 {
		t.Fatalf("vision meta=%v calls=%d", sawVisionExt.Load(), callCalls.Load())
	}
	if time.Duration(ts.Load()) != 60*time.Second {
		t.Fatalf("modern vision TTL=%v, want 60s", time.Duration(ts.Load()))
	}
}

func TestDeviceClientModernErrorsAndContent(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	noFallback := func(name string, handler func(mockRequest) rpcReply) {
		t.Helper()
		var sawInit atomic.Bool
		dc, _ := newMockDC(t, 80*time.Millisecond, func(req mockRequest) rpcReply {
			if req.Method == "initialize" {
				sawInit.Store(true)
			}
			return handler(req)
		})
		err := dc.Warmup(context.Background())
		if err == nil {
			t.Fatalf("%s: expected warmup failure", name)
		}
		if sawInit.Load() {
			t.Fatalf("%s: must not downgrade to legacy initialize", name)
		}
	}
	noFallback("rpc-error", func(req mockRequest) rpcReply {
		if req.Method == "server/discover" {
			return rpcReply{rpcErr: &RPCError{Code: -32022, Message: "Unsupported protocol version"}}
		}
		return rpcReply{result: map[string]any{}}
	})
	noFallback("timeout", func(mockRequest) rpcReply { return rpcReply{noReply: true} })
	noFallback("bad-json", func(mockRequest) rpcReply {
		return rpcReply{rawResp: json.RawMessage(`{"jsonrpc":"2.0","id":1,"result":"oops"}`)}
	})
	noFallback("unsupported-version", func(req mockRequest) rpcReply {
		if req.Method == "server/discover" {
			return rpcReply{result: map[string]any{"supportedVersions": []string{"2025-01-01"}}}
		}
		return rpcReply{result: map[string]any{}}
	})

	// Explicit legacy-only discovery result falls back to legacy initialize.
	var initCalls atomic.Int32
	dc, _ := newMockDC(t, 100*time.Millisecond, func(req mockRequest) rpcReply {
		switch req.Method {
		case "server/discover":
			return rpcReply{result: map[string]any{"supportedVersions": []string{ProtocolVersion}}}
		case "initialize":
			initCalls.Add(1)
			return rpcReply{result: map[string]any{"protocolVersion": ProtocolVersion}}
		case "tools/list":
			return rpcReply{result: map[string]any{"tools": []map[string]any{{"name": "img"}}}}
		case "tools/call":
			return rpcReply{result: map[string]any{
				"content": []map[string]any{{"type": "image", "image": `{"type":"image","mimeType":"image/jpeg","data":"eA=="}`}},
				"isError": true,
			}}
		}
		return rpcReply{result: map[string]any{}}
	})
	if err := dc.Warmup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if initCalls.Load() != 1 {
		t.Fatalf("legacy-only result must initialize, calls=%d", initCalls.Load())
	}
	res, err := dc.Call(context.Background(), tools.CallContext{}, "img", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Content, "data:image/jpeg;base64,eA==") {
		t.Fatalf("unexpected legacy image result: %+v", res)
	}
	var item ContentItem
	item.Type = "image"
	item.Image = `{"type":"image","mimeType":"image/jpeg","data":"eA=="}`
	if mime, data, ok := item.ImageData(); !ok || mime != "image/jpeg" || data != "eA==" {
		t.Fatalf("ImageData parse failed: %q %q %v", mime, data, ok)
	}
	var direct ContentItem
	_ = json.Unmarshal([]byte(`{"type":"image","mimeType":"image/png","data":"eQ=="}`), &direct)
	if mime, data, ok := direct.ImageData(); !ok || mime != "image/png" || data != "eQ==" {
		t.Fatalf("direct ImageData failed: %q %q %v", mime, data, ok)
	}
}

func TestDeviceClientPaginationCursorResetAndIsolation(t *testing.T) {
	var listCalls atomic.Int32
	var sawUserToolsList atomic.Bool
	dc, _ := newMockDC(t, 150*time.Millisecond, func(req mockRequest) rpcReply {
		switch req.Method {
		case "server/discover":
			return rpcReply{result: map[string]any{
				"supportedVersions": []string{ProtocolVersionModern},
				"capabilities":      map[string]any{"tools": map[string]any{}},
				"ttlMs":             60000,
			}}
		case "tools/list":
			withUser, _ := req.Params["withUserTools"].(bool)
			if withUser {
				sawUserToolsList.Store(true)
				return rpcReply{result: map[string]any{
					"tools": []map[string]any{
						{"name": "self.get_system_info"},
						{"name": "self.reboot", "annotations": map[string]any{"audience": []string{"user"}}},
					},
				}}
			}
			listCalls.Add(1)
			if cursor, _ := req.Params["cursor"].(string); cursor == "bad" {
				return rpcReply{rpcErr: &RPCError{Code: -32602, Message: "Invalid cursor"}}
			}
			if listCalls.Load() == 1 {
				return rpcReply{result: map[string]any{
					"tools":      []map[string]any{{"name": "device_tool"}},
					"nextCursor": "bad",
				}}
			}
			return rpcReply{result: map[string]any{
				"tools": []map[string]any{{"name": "device_tool"}},
			}}
		case "tools/call":
			return rpcReply{result: map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}}}
		}
		return rpcReply{result: map[string]any{}}
	})
	if err := dc.Warmup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if listCalls.Load() < 2 {
		t.Fatalf("expected cursor reset retry, list calls=%d", listCalls.Load())
	}
	all, err := dc.ListAllTools(context.Background())
	if err != nil || len(all) != 2 || !sawUserToolsList.Load() {
		t.Fatalf("ListAllTools=%+v err=%v userList=%v", all, err, sawUserToolsList.Load())
	}
	defs, _ := dc.List(context.Background())
	for _, d := range defs {
		if d.Original == "self.reboot" || d.Original == "self.get_system_info" {
			t.Fatalf("user-only tool leaked into model cache: %+v", d)
		}
	}
	if _, err := dc.Call(context.Background(), tools.CallContext{}, "self.reboot", nil); !errors.Is(err, tools.ErrNotFound) {
		t.Fatalf("model call to user-only tool err=%v, want ErrNotFound", err)
	}
	res, err := dc.CallAdminTool(context.Background(), "self.reboot", nil, 0)
	if err != nil || res.IsError {
		t.Fatalf("admin call failed: %+v err=%v", res, err)
	}
}

func TestDeviceClientClearSessionIDConditional(t *testing.T) {
	dc := NewDeviceClient("sid-a", func(protocol.MCPMessage) error { return nil }, time.Second, nil)
	dc.SetSessionID("sid-b")
	dc.ClearSessionID("sid-a") // superseded session cleanup must not clear newer session id
	if got := dc.getSessionID(); got != "sid-b" {
		t.Fatalf("session id cleared by stale cleanup: %q", got)
	}
	dc.ClearSessionID("sid-b")
	if got := dc.getSessionID(); got != "" {
		t.Fatalf("session id=%q, want empty", got)
	}
}

func TestDeviceClientLegacyVisionRefresh(t *testing.T) {
	var initCalls atomic.Int32
	var providerCalls atomic.Int32
	dc, _ := newMockDC(t, 150*time.Millisecond, func(req mockRequest) rpcReply {
		switch req.Method {
		case "server/discover":
			return rpcReply{rpcErr: &RPCError{Code: -32601, Message: "Method not implemented"}}
		case "initialize":
			initCalls.Add(1)
			return rpcReply{result: map[string]any{"protocolVersion": ProtocolVersion}}
		case "tools/list":
			return rpcReply{result: map[string]any{"tools": []map[string]any{{"name": "self.camera.take_photo"}}}}
		case "tools/call":
			return rpcReply{result: map[string]any{"content": []map[string]any{{"type": "text", "text": "seen"}}}}
		}
		return rpcReply{result: map[string]any{}}
	}, WithVisionProvider(func(ttl time.Duration) (string, string, time.Time, error) {
		n := providerCalls.Add(1)
		if n == 1 {
			return "https://vision.example/explain", "old", time.Now().Add(30 * time.Minute), nil
		}
		return "https://vision.example/explain", "new", time.Now().Add(2 * time.Hour), nil
	}))
	if err := dc.Warmup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if initCalls.Load() != 1 {
		t.Fatalf("init calls=%d", initCalls.Load())
	}
	res, err := dc.Call(context.Background(), tools.CallContext{}, "self.camera.take_photo", json.RawMessage(`{"question":"q"}`))
	if err != nil || res.Content != "seen" {
		t.Fatalf("call failed: %+v err=%v", res, err)
	}
	if initCalls.Load() != 2 || providerCalls.Load() != 2 {
		t.Fatalf("expected legacy vision refresh initialize, init=%d provider=%d", initCalls.Load(), providerCalls.Load())
	}
}
