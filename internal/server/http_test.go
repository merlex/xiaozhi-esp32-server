package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/auth"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/notify"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newHTTPForTest(t *testing.T, mutate func(*config.Config)) *HTTP {
	t.Helper()
	cfg := config.Default()
	cfg.Server.HTTPListen = "127.0.0.1:0"
	cfg.Server.WSListen = "127.0.0.1:9123"
	if mutate != nil {
		mutate(cfg)
	}
	prov := xruntime.NewProvider(&xruntime.Deps{Cfg: cfg, Logger: discardLogger()})
	return NewHTTP(prov, nil, nil, nil, discardLogger())
}

func postOTA(t *testing.T, srv *httptest.Server, deviceID, clientID, model, version string) (*http.Response, *protocol.OTAResponse) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/xiaozhi/ota/", bytes.NewBufferString(`{"application":{"version":"`+version+`"}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("device-id", deviceID)
	if clientID != "" {
		req.Header.Set("client-id", clientID)
	}
	if model != "" {
		req.Header.Set("device-model", model)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out protocol.OTAResponse
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}
	return resp, &out
}

func TestOTAWebsocketBranch(t *testing.T) {
	h := newHTTPForTest(t, nil)
	srv := httptest.NewServer(h.Handler())
	defer srv.Close()

	resp, out := postOTA(t, srv, "aa:bb:cc", "client-1", "lichuang", "1.2.3")
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if out.ServerTime.Timestamp <= 0 || out.ServerTime.TimezoneOffset != 480 {
		t.Fatalf("server_time=%+v", out.ServerTime)
	}
	if out.Firmware.Version != "1.2.3" || out.Firmware.URL != "" {
		t.Fatalf("firmware=%+v", out.Firmware)
	}
	if out.Websocket == nil || out.MQTT != nil {
		t.Fatalf("expected websocket block only: %+v", out)
	}
	if out.Websocket.URL != "ws://127.0.0.1:9123/xiaozhi/v1/" || out.Websocket.Token != "" || out.Websocket.Version != 1 {
		t.Fatalf("websocket=%+v", out.Websocket)
	}
}

func TestOTAWebsocketVersionConfigured(t *testing.T) {
	for _, ver := range []int{1, 2, 3} {
		h := newHTTPForTest(t, func(c *config.Config) { c.Server.WSProtocolVersion = ver })
		srv := httptest.NewServer(h.Handler())
		_, out := postOTA(t, srv, "aa:bb:cc", "cid", "", "1.0.0")
		srv.Close()
		if out.Websocket == nil || out.Websocket.Version != ver {
			t.Fatalf("version %d: got %+v", ver, out.Websocket)
		}
	}
}

func TestOTAAuthTokenIssuing(t *testing.T) {
	h := newHTTPForTest(t, func(c *config.Config) {
		c.Server.Auth.Enabled = true
		c.Server.Auth.Secret = "sec"
		c.Server.Auth.AllowedDevices = []string{"dev-allowed"}
	})
	srv := httptest.NewServer(h.Handler())
	defer srv.Close()

	// Non-whitelisted device receives a valid token.
	_, out := postOTA(t, srv, "dev-other", "cid", "", "1.0.0")
	if out.Websocket == nil || out.Websocket.Token == "" {
		t.Fatalf("expected token for non-whitelisted device: %+v", out)
	}
	mgr := auth.NewManager("sec", 30*24*time.Hour)
	if !mgr.VerifyToken(out.Websocket.Token, "cid", "dev-other") {
		t.Fatal("issued token failed verification")
	}
	// Whitelisted device receives an empty token (allowed without token).
	_, out2 := postOTA(t, srv, "dev-allowed", "cid", "", "1.0.0")
	if out2.Websocket == nil || out2.Websocket.Token != "" {
		t.Fatalf("whitelisted device must not get a token: %+v", out2)
	}
}

func TestOTAMQTTBranch(t *testing.T) {
	h := newHTTPForTest(t, func(c *config.Config) {
		c.MQTTUDP.Enabled = true
		c.MQTTUDP.MQTTExternalHost = "10.0.0.5"
		c.MQTTUDP.MQTTExternalPort = 1883
		c.MQTTUDP.SignatureKey = "secret-key"
	})
	srv := httptest.NewServer(h.Handler())
	defer srv.Close()

	resp, out := postOTA(t, srv, "aa:bb:cc", "cid", "my:model", "2.0.0")
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if out.MQTT == nil || out.Websocket != nil {
		t.Fatalf("expected mqtt block only: %+v", out)
	}
	m := out.MQTT
	wantClientID := "GID_my_model@@@aa_bb_cc@@@aa_bb_cc"
	wantUsername := "eyJpcCI6InVua25vd24ifQ=="
	wantPassword := auth.SignMQTTPassword("secret-key", wantClientID, wantUsername)
	if m.Endpoint != "10.0.0.5:1883" || m.ClientID != wantClientID || m.Username != wantUsername || m.Password != wantPassword {
		t.Fatalf("mqtt block mismatch: %+v", m)
	}
	if m.PublishTopic != "device-server" || m.SubscribeTopic != "devices/p2p/aa_bb_cc" {
		t.Fatalf("topics mismatch: %+v", m)
	}

	// Without signature key the password is empty (legacy mode).
	h2 := newHTTPForTest(t, func(c *config.Config) {
		c.MQTTUDP.Enabled = true
		c.MQTTUDP.MQTTExternalHost = "10.0.0.5"
		c.MQTTUDP.MQTTExternalPort = 1883
	})
	srv2 := httptest.NewServer(h2.Handler())
	defer srv2.Close()
	_, out2 := postOTA(t, srv2, "aa:bb:cc", "cid", "m", "1.0.0")
	if out2.MQTT == nil || out2.MQTT.Password != "" {
		t.Fatalf("legacy mqtt password must be empty: %+v", out2.MQTT)
	}
}

func TestOTABadRequestsAndHealth(t *testing.T) {
	h := newHTTPForTest(t, nil)
	srv := httptest.NewServer(h.Handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/xiaozhi/ota/", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing device-id status=%d", resp.StatusCode)
	}
	resp, err = http.Get(srv.URL + "/xiaozhi/ota/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET ota status=%d", resp.StatusCode)
	}
	resp, err = http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"ok"`) {
		t.Fatalf("healthz=%d %s", resp.StatusCode, b)
	}
	// Admin disabled -> 404.
	resp, err = http.Get(srv.URL + "/admin/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("admin must be 404 when disabled, got %d", resp.StatusCode)
	}
}

func TestNotifyAudioEndpoint(t *testing.T) {
	cfg := config.Default()
	cfg.Server.HTTPListen = "127.0.0.1:0"
	cfg.Server.WSListen = "127.0.0.1:9123"
	store := notify.NewStore(func() notify.Limits {
		return notify.Limits{TTL: 60 * time.Second, MaxClips: 4, MaxBytes: 65536}
	})
	tok, _, err := store.Put([]byte("OggS-fake-audio"))
	if err != nil {
		t.Fatal(err)
	}
	prov := xruntime.NewProvider(&xruntime.Deps{Cfg: cfg, Logger: discardLogger()})
	h := NewHTTP(prov, nil, store, nil, discardLogger())
	srv := httptest.NewServer(h.Handler())
	defer srv.Close()

	// GET valid clip -> 200 with strict headers.
	resp, err := http.Get(srv.URL + "/xiaozhi/notify/" + tok + ".ogg")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "OggS-fake-audio" {
		t.Fatalf("GET notify = %d %q", resp.StatusCode, body)
	}
	if resp.Header.Get("Content-Type") != "audio/ogg" ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected headers: %+v", resp.Header)
	}

	// HEAD -> 200 empty body.
	req, _ := http.NewRequest(http.MethodHead, srv.URL+"/xiaozhi/notify/"+tok+".ogg", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	hb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(hb) != 0 {
		t.Fatalf("HEAD notify = %d len=%d", resp.StatusCode, len(hb))
	}

	// POST -> 405 Method Not Allowed.
	resp, err = http.Post(srv.URL+"/xiaozhi/notify/"+tok+".ogg", "application/octet-stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST notify = %d, want 405", resp.StatusCode)
	}

	// Invalid token / missing extension -> 404.
	for _, p := range []string{
		"/xiaozhi/notify/short.ogg",
		"/xiaozhi/notify/" + strings.Repeat("A", 64) + ".ogg",
		"/xiaozhi/notify/" + tok,
		"/xiaozhi/notify/" + strings.Repeat("0", 64) + ".ogg",
	} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", p, resp.StatusCode)
		}
	}
}
