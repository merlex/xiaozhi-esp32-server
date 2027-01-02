package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/observability"
	"github.com/merlex/xiaozhi-esp32-server/internal/ota"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
)

func TestWSOTAEnforceTransportAndWhitelist(t *testing.T) {
	otaDir := t.TempDir()
	var otaMgr *ota.Manager
	_, deps, srv := newWSForTest(t, func(c *config.Config) {
		c.OTA.StorageDir = otaDir
		c.OTA.Activation.Enabled = true
		c.OTA.Activation.Mode = "code"
		c.OTA.Activation.EnforceTransport = true
		c.Server.Auth.AllowedDevices = []string{"AA:BB:CC:DD:EE:FF"}
	})
	var err error
	otaMgr, err = ota.NewManager(otaDir, func() config.OTAConfig { return deps.Cfg.OTA })
	if err != nil {
		t.Fatal(err)
	}
	deps.OTA = otaMgr

	// Unactivated device -> 403 Forbidden.
	_, resp, err := dialWS(t, srv, http.Header{"Device-Id": {"aa:bb:cc:00:00:01"}})
	if err == nil {
		t.Fatal("expected WS rejection for unactivated device")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403, got resp=%v err=%v", resp, err)
	}

	// Whitelisted device with different separator/case -> allowed.
	conn, _, err := dialWS(t, srv, http.Header{"Device-Id": {"aa_bb_cc_dd_ee_ff"}})
	if err != nil {
		t.Fatalf("expected whitelisted device allowed, got %v", err)
	}
	_ = conn.CloseNow()

	// Activated device -> allowed.
	act, err := otaMgr.EnsurePending("aa:bb:cc:00:00:01", 1, "", "en-US", deps.Cfg.Server.Auth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := otaMgr.Bind(act.Code, ""); err != nil {
		t.Fatal(err)
	}
	conn2, _, err := dialWS(t, srv, http.Header{"Device-Id": {"aa:bb:cc:00:00:01"}})
	if err != nil {
		t.Fatalf("expected activated device allowed, got %v", err)
	}
	_ = conn2.CloseNow()
}

func TestOTAObservabilityEventsNoSecretLeak(t *testing.T) {
	cfg := config.Default()
	cfg.OTA.StorageDir = t.TempDir()
	cfg.OTA.Activation.Enabled = true
	cfg.OTA.Activation.Mode = "code"
	cfg.OTA.Activation.HMACMasterKey = "obs-master-secret"
	cfg.Observability = config.ObservabilityConfig{
		Enabled:       true,
		Dir:           t.TempDir(),
		RetentionDays: 7,
		MaxBytes:      16 << 20,
		FlushInterval: config.Duration(50 * time.Millisecond),
		QueueSize:     128,
	}

	otaMgr, err := ota.NewManager(cfg.OTA.StorageDir, func() config.OTAConfig { return cfg.OTA })
	if err != nil {
		t.Fatal(err)
	}
	obs := observability.New(cfg.Observability)
	defer obs.Close(context.Background())

	deps := &xruntime.Deps{
		Cfg:     cfg,
		Devices: device.NewRegistry(""),
		OTA:     otaMgr,
		Obs:     obs,
	}
	srv := httptest.NewServer(NewHTTP(xruntime.NewProvider(deps), nil, nil, nil, nil).Handler())
	defer srv.Close()

	// OTA check for v2 device emits ota_check.
	otaReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/xiaozhi/ota/", strings.NewReader(`{"board":{"type":"esp32s3"},"application":{"version":"1.0.0"}}`))
	otaReq.Header.Set("Device-Id", "aa:bb:cc:dd:ee:77")
	otaReq.Header.Set("Activation-Version", "2")
	otaReq.Header.Set("Serial-Number", "SN-OBS-77")
	otaResp, err := http.DefaultClient.Do(otaReq)
	if err != nil {
		t.Fatal(err)
	}
	var out protocol.OTAResponse
	if err := json.NewDecoder(otaResp.Body).Decode(&out); err != nil {
		otaResp.Body.Close()
		t.Fatal(err)
	}
	otaResp.Body.Close()
	if out.Activation == nil || out.Activation.Code == "" || out.Activation.Challenge == "" {
		t.Fatalf("expected activation block, got %+v", out.Activation)
	}

	// Flat v2 activate request emits ota_activate.
	kmac := hmac.New(sha256.New, []byte(cfg.OTA.Activation.HMACMasterKey))
	kmac.Write([]byte("SN-OBS-77"))
	cmac := hmac.New(sha256.New, kmac.Sum(nil))
	cmac.Write([]byte(out.Activation.Challenge))
	sig := hex.EncodeToString(cmac.Sum(nil))

	body := `{"algorithm":"hmac-sha256","serial_number":"SN-OBS-77","challenge":"` + out.Activation.Challenge + `","hmac":"` + sig + `"}`
	actReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/xiaozhi/ota/activate", strings.NewReader(body))
	actReq.Header.Set("Device-Id", "aa:bb:cc:dd:ee:77")
	actReq.Header.Set("Activation-Version", "2")
	actReq.Header.Set("Serial-Number", "SN-OBS-77")
	actResp, err := http.DefaultClient.Do(actReq)
	if err != nil {
		t.Fatal(err)
	}
	actResp.Body.Close()
	if actResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", actResp.StatusCode)
	}

	obs.FlushNow()
	page := obs.QueryEventsContext(context.Background(), observability.EventFilter{Limit: 20})
	var sawCheck, sawActivate bool
	for _, ev := range page.Items {
		raw, _ := json.Marshal(ev)
		s := string(raw)
		for _, secret := range []string{out.Activation.Code, out.Activation.Challenge, sig, cfg.OTA.Activation.HMACMasterKey, "SN-OBS-77"} {
			if strings.Contains(s, secret) {
				t.Fatalf("secret leaked in observability event %s: %s", ev.Kind, s)
			}
		}
		if ev.Kind == "ota_check" && ev.Stage == "ota" {
			sawCheck = true
		}
		if ev.Kind == "ota_activate" && ev.Stage == "ota" {
			sawActivate = true
		}
	}
	if !sawCheck || !sawActivate {
		t.Fatalf("expected both ota_check and ota_activate events, got check=%v activate=%v items=%+v", sawCheck, sawActivate, page.Items)
	}

	// Malformed JSON on /xiaozhi/ota/activate must return 400.
	badReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/xiaozhi/ota/activate", strings.NewReader("{bad-json"))
	badReq.Header.Set("Device-Id", "aa:bb:cc:dd:ee:77")
	badReq.Header.Set("Activation-Version", "2")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed activate JSON, got %d", badResp.StatusCode)
	}
}

func TestOTAActivateDisabledIncludesDeviceID(t *testing.T) {
	cfg := config.Default()
	cfg.OTA.Activation.Enabled = false
	deps := &xruntime.Deps{Cfg: cfg}
	srv := httptest.NewServer(NewHTTP(xruntime.NewProvider(deps), nil, nil, nil, nil).Handler())
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/xiaozhi/ota/activate", strings.NewReader("{}"))
	req.Header.Set("Device-Id", "aa:bb:cc:dd:ee:01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["device_id"] != "aa:bb:cc:dd:ee:01" || body["message"] != "Device activated" {
		t.Fatalf("unexpected disabled-activation response: %+v", body)
	}
}
