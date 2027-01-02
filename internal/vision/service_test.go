package vision

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

func TestVisionServiceExplainAndCredentials(t *testing.T) {
	var gotAuth, gotPath string
	var gotBody map[string]any
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"There is a red cup."}}]}`))
	}))
	defer mock.Close()

	cfg := config.Default()
	cfg.Server.HTTPListen = "127.0.0.1:8003"
	cfg.Server.PublicHTTPURL = ""
	cfg.Vision.Enabled = true
	cfg.Vision.AllowPrivateEndpoints = true
	cfg.Vision.OpenAI.BaseURL = mock.URL
	cfg.Vision.OpenAI.APIKey = "vk"
	cfg.Vision.OpenAI.Model = "vlm"
	cfg.Vision.SystemPrompt = "sys"
	cfg.Vision.OpenAI.ExtraHeaders = map[string]string{"X-Custom": "v"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	tm, _ := NewTokenManager()
	svc := NewService(cfg, tm, nil, nil, nil)

	u, tok, exp, err := svc.Credentials("AA:BB", "ws.example:8000", "websocket", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if u != "http://ws.example:8003/xiaozhi/vision/explain" || tok == "" || exp.IsZero() {
		t.Fatalf("Credentials: url=%q tok=%q exp=%v", u, tok, exp)
	}
	if !svc.VerifyToken("aa_bb", tok) {
		t.Fatal("issued token did not verify")
	}
	mqttU, _, _, err := svc.Credentials("dev", "", "mqtt", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if mqttU != "http://127.0.0.1:8003/xiaozhi/vision/explain" {
		t.Fatalf("mqtt url=%q", mqttU)
	}

	// PublicURL / PublicHTTPURL precedence.
	cfg2 := *cfg
	cfg2.Server.PublicHTTPURL = "http://public.example:9000"
	svc2 := NewService(&cfg2, tm, nil, nil, nil)
	if got := svc2.BaseURL("", "mqtt"); got != "http://public.example:9000" {
		t.Fatalf("public_http_url precedence: %q", got)
	}
	cfg2.Vision.PublicURL = "https://vision.example"
	svc3 := NewService(&cfg2, tm, nil, nil, nil)
	if got := svc3.BaseURL("", "mqtt"); got != "https://vision.example" {
		t.Fatalf("vision.public_url precedence: %q", got)
	}

	text, err := svc.Explain(context.Background(), "dev", "what?", []byte{0xFF, 0xD8, 0xFF}, "image/jpeg")
	if err != nil || text != "There is a red cup." {
		t.Fatalf("Explain: %q err=%v", text, err)
	}
	if gotPath != "/chat/completions" || gotAuth != "Bearer vk" {
		t.Fatalf("upstream request path=%q auth=%q", gotPath, gotAuth)
	}
	msgs, _ := gotBody["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages=%#v", gotBody["messages"])
	}
	raw, _ := json.Marshal(gotBody)
	if !strings.Contains(string(raw), "data:image/jpeg;base64,") {
		t.Fatalf("expected image data URL in request: %s", raw)
	}
}

func TestVisionBaseURLHostValidationAndIPv6(t *testing.T) {
	cfg := config.Default()
	cfg.Server.HTTPListen = "127.0.0.1:8003"
	tm, _ := NewTokenManager()
	svc := NewService(cfg, tm, nil, nil, nil)
	if got := svc.BaseURL("[2001:db8::1]", "websocket"); got != "http://[2001:db8::1]:8003" {
		t.Fatalf("bracketed IPv6 host: %q", got)
	}
	if got := svc.BaseURL("[2001:db8::1]:9000", "websocket"); got != "http://[2001:db8::1]:8003" {
		t.Fatalf("bracketed IPv6 host:port: %q", got)
	}
	// Invalid Host-like input must not leak into the URL; fallback is loopback with a warning.
	if got := svc.BaseURL("evil/host@x?y", "websocket"); got != "http://127.0.0.1:8003" {
		t.Fatalf("invalid reqHost fallback: %q", got)
	}
	cfgM := config.Default()
	cfgM.Server.HTTPListen = "127.0.0.1:8003"
	cfgM.MQTTUDP.MQTTExternalHost = "[2001:db8::2]"
	svcM := NewService(cfgM, tm, nil, nil, nil)
	if got := svcM.BaseURL("", "mqtt"); got != "http://[2001:db8::2]:8003" {
		t.Fatalf("bracketed mqtt external host: %q", got)
	}
	if _, ok := ValidRequestHost("a/b"); ok {
		t.Fatal("invalid host accepted")
	}
	if _, ok := ValidRequestHost("[2001:db8::1]"); !ok {
		t.Fatal("valid IPv6 host rejected")
	}
}

func TestVisionServiceErrors(t *testing.T) {
	cfg := config.Default()
	cfg.Vision.Enabled = true
	cfg.Vision.AllowPrivateEndpoints = true
	cfg.Vision.Timeout = config.Duration(100 * time.Millisecond)
	cfg.Vision.OpenAI.BaseURL = "http://127.0.0.1:1"
	cfg.Vision.OpenAI.Model = "m"
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
	}))
	defer mock.Close()
	cfg.Vision.OpenAI.BaseURL = mock.URL
	tm, _ := NewTokenManager()
	svc := NewService(cfg, tm, nil, nil, nil)
	_, err := svc.Explain(context.Background(), "dev", "q", []byte{0xFF, 0xD8, 0xFF}, "image/jpeg")
	if err == nil {
		t.Fatal("expected timeout error")
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer bad.Close()
	cfg.Vision.OpenAI.BaseURL = bad.URL
	cfg.Vision.Timeout = config.Duration(time.Second)
	svc = NewService(cfg, tm, nil, nil, nil)
	if _, err := svc.Explain(context.Background(), "dev", "q", []byte{0xFF, 0xD8, 0xFF}, "image/jpeg"); err == nil {
		t.Fatal("expected upstream error")
	}
}

func TestDetectLocalImageContentType(t *testing.T) {
	cases := []struct {
		data []byte
		want string
		ok   bool
	}{
		{[]byte{0xFF, 0xD8, 0xFF}, "image/jpeg", true},
		{[]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}, "image/png", true},
		{[]byte("RIFF\x00\x00\x00\x00WEBP"), "image/webp", true},
		{[]byte("GIF89a"), "", false},
		{[]byte("BM"), "", false},
	}
	for _, tc := range cases {
		got, ok := DetectLocalImageContentType(tc.data)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("DetectLocalImageContentType(%x)=%q,%v want %q,%v", tc.data, got, ok, tc.want, tc.ok)
		}
	}
}
