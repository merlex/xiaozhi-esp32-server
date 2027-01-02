package e2e

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/ota"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
	"github.com/merlex/xiaozhi-esp32-server/internal/server"
)

func TestE2EOTAActivationAndFirmwareDelivery(t *testing.T) {
	cfg := config.Default()
	cfg.OTA.StorageDir = t.TempDir()
	cfg.OTA.Activation.Enabled = true
	cfg.OTA.Activation.Mode = "code"
	cfg.OTA.Activation.EnforceTransport = true
	cfg.OTA.Activation.HMACMasterKey = "e2e-master"
	cfg.Server.Auth.AllowedDevices = []string{"AA:BB:CC:DD:EE:99"}

	otaMgr, err := ota.NewManager(cfg.OTA.StorageDir, func() config.OTAConfig { return cfg.OTA })
	if err != nil {
		t.Fatal(err)
	}
	reg := device.NewRegistry("")
	deps := &xruntime.Deps{Cfg: cfg, Devices: reg, OTA: otaMgr}
	prov := xruntime.NewProvider(deps)
	h := server.NewHTTP(prov, nil, nil, nil, nil)
	httpSrv := httptest.NewServer(h.Handler())
	defer httpSrv.Close()

	// 1. Unactivated v1 device gets localized activation block and NO websocket block.
	postOTA := func(devID, lang, actVer, serial, body string) (*http.Response, protocol.OTAResponse) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/xiaozhi/ota/", strings.NewReader(body))
		req.Header.Set("Device-Id", devID)
		req.Header.Set("Accept-Language", lang)
		req.Header.Set("Activation-Version", actVer)
		if serial != "" {
			req.Header.Set("Serial-Number", serial)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out protocol.OTAResponse
		if resp.StatusCode == http.StatusOK {
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatalf("decode OTA: %v", err)
			}
		}
		return resp, out
	}

	otaBody := `{"board":{"type":"esp32s3-test"},"chip_model_name":"esp32s3","application":{"version":"1.0.0"},"partition_table":[{"label":"ota_0","size":4194304},{"label":"assets","size":2097152}]}`
	resp, out := postOTA("aa:bb:cc:dd:ee:01", "ru-RU", "1", "", otaBody)
	if resp.StatusCode != http.StatusOK || out.Activation == nil || out.Websocket != nil {
		t.Fatalf("expected unactivated OTA response, status=%d out=%+v", resp.StatusCode, out)
	}
	if len(out.Activation.Code) != 6 || !strings.Contains(out.Activation.Message, "Введите код") {
		t.Fatalf("unexpected activation block: %+v", out.Activation)
	}

	// 2. /activate returns 202 before bind.
	actReq, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/xiaozhi/ota/activate", nil)
	actReq.Header.Set("Device-Id", "aa:bb:cc:dd:ee:01")
	actReq.Header.Set("Activation-Version", "1")
	actResp, err := http.DefaultClient.Do(actReq)
	if err != nil {
		t.Fatal(err)
	}
	actResp.Body.Close()
	if actResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 pending, got %d", actResp.StatusCode)
	}

	// 3. Upload & activate firmware release 1.5.0.
	var fwBuf bytes.Buffer
	mw := multipart.NewWriter(&fwBuf)
	_ = mw.WriteField("board_model", "esp32s3-test")
	_ = mw.WriteField("chip_model", "esp32s3")
	fwPart, _ := mw.CreateFormFile("file", "fw.bin")
	img := make([]byte, 512)
	img[0] = 0xE9
	binary.LittleEndian.PutUint32(img[32:36], 0xABCD5432)
	copy(img[48:80], "1.5.0")
	_, _ = fwPart.Write(img)
	_ = mw.Close()
	fwEntry, err := otaMgr.UploadFirmware(mw.FormDataContentType(), &fwBuf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := otaMgr.SetFirmwareStatus(fwEntry.ID, "active"); err != nil {
		t.Fatal(err)
	}

	// 4. Bind by code -> OTA returns websocket + firmware.url with Content-Length.
	if _, err := otaMgr.Bind(out.Activation.Code, ""); err != nil {
		t.Fatal(err)
	}
	resp, out = postOTA("aa:bb:cc:dd:ee:01", "ru-RU", "1", "", otaBody)
	if resp.StatusCode != http.StatusOK || out.Activation != nil || out.Websocket == nil {
		t.Fatalf("expected activated OTA response, status=%d out=%+v", resp.StatusCode, out)
	}
	if out.Firmware.Version != "1.5.0" || !strings.HasSuffix(out.Firmware.URL, ".bin") {
		t.Fatalf("expected firmware offer 1.5.0, got %+v", out.Firmware)
	}
	dlResp, err := http.Get(out.Firmware.URL)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(dlResp.Body)
	dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || dlResp.ContentLength != 512 || !bytes.Equal(data, img) {
		t.Fatalf("download mismatch: status=%d len=%d cl=%d", dlResp.StatusCode, len(data), dlResp.ContentLength)
	}

	// 5. Whitelisted device bypasses activation even with different separator/case.
	resp, out = postOTA("aa_bb_cc_dd_ee_99", "en-US", "1", "", otaBody)
	if resp.StatusCode != http.StatusOK || out.Activation != nil || out.Websocket == nil {
		t.Fatalf("expected whitelisted device allowed, status=%d out=%+v", resp.StatusCode, out)
	}

	// 6. Switch to hmac_auto and verify flat v2 JSON succeeds while wrapped {"Payload":...} fails with 401.
	cfg.OTA.Activation.Mode = "hmac_auto"
	_, v2Out := postOTA("aa:bb:cc:dd:ee:02", "en-US", "2", "SN-E2E", otaBody)
	if v2Out.Activation == nil || v2Out.Activation.Code != "" || v2Out.Activation.Challenge == "" {
		t.Fatalf("unexpected v2 hmac_auto activation: %+v", v2Out.Activation)
	}
	kmac := hmac.New(sha256.New, []byte(cfg.OTA.Activation.HMACMasterKey))
	kmac.Write([]byte("SN-E2E"))
	dkey := kmac.Sum(nil)
	cmac := hmac.New(sha256.New, dkey)
	cmac.Write([]byte(v2Out.Activation.Challenge))
	sig := hex.EncodeToString(cmac.Sum(nil))

	wrappedPayload := `{"Payload":{"algorithm":"hmac-sha256","serial_number":"SN-E2E","challenge":"` + v2Out.Activation.Challenge + `","hmac":"` + sig + `"}}`
	wrapReq, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/xiaozhi/ota/activate", strings.NewReader(wrappedPayload))
	wrapReq.Header.Set("Device-Id", "aa:bb:cc:dd:ee:02")
	wrapReq.Header.Set("Activation-Version", "2")
	wrapReq.Header.Set("Serial-Number", "SN-E2E")
	wrapResp, err := http.DefaultClient.Do(wrapReq)
	if err != nil {
		t.Fatal(err)
	}
	wrapResp.Body.Close()
	if wrapResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrapped Payload object, got %d", wrapResp.StatusCode)
	}

	flatPayload := `{"algorithm":"hmac-sha256","serial_number":"SN-E2E","challenge":"` + v2Out.Activation.Challenge + `","hmac":"` + sig + `"}`
	v2Req, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/xiaozhi/ota/activate", strings.NewReader(flatPayload))
	v2Req.Header.Set("Device-Id", "aa:bb:cc:dd:ee:02")
	v2Req.Header.Set("Activation-Version", "2")
	v2Req.Header.Set("Serial-Number", "SN-E2E")
	v2Resp, err := http.DefaultClient.Do(v2Req)
	if err != nil {
		t.Fatal(err)
	}
	v2Resp.Body.Close()
	if v2Resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 v2 auto-activation with flat payload, got %d", v2Resp.StatusCode)
	}

	// 7. Verify flat v2 payload in strict_v2 and code modes.
	cfg.OTA.Activation.Mode = "strict_v2"
	_, strictOut := postOTA("aa:bb:cc:dd:ee:03", "en-US", "2", "SN-STRICT", otaBody)
	if strictOut.Activation == nil || strictOut.Activation.Challenge == "" {
		t.Fatalf("unexpected strict_v2 activation: %+v", strictOut.Activation)
	}
	skmac := hmac.New(sha256.New, []byte(cfg.OTA.Activation.HMACMasterKey))
	skmac.Write([]byte("SN-STRICT"))
	sdkey := skmac.Sum(nil)
	scmac := hmac.New(sha256.New, sdkey)
	scmac.Write([]byte(strictOut.Activation.Challenge))
	ssig := hex.EncodeToString(scmac.Sum(nil))
	strictBody := `{"algorithm":"hmac-sha256","serial_number":"SN-STRICT","challenge":"` + strictOut.Activation.Challenge + `","hmac":"` + ssig + `"}`
	sReq, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/xiaozhi/ota/activate", strings.NewReader(strictBody))
	sReq.Header.Set("Device-Id", "aa:bb:cc:dd:ee:03")
	sReq.Header.Set("Activation-Version", "2")
	sReq.Header.Set("Serial-Number", "SN-STRICT")
	sResp, err := http.DefaultClient.Do(sReq)
	if err != nil {
		t.Fatal(err)
	}
	sResp.Body.Close()
	if sResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 strict_v2 auto-activation with flat payload, got %d", sResp.StatusCode)
	}

	cfg.OTA.Activation.Mode = "code"
	_, codeV2Out := postOTA("aa:bb:cc:dd:ee:04", "en-US", "2", "SN-CODE-V2", otaBody)
	if codeV2Out.Activation == nil || codeV2Out.Activation.Code == "" || codeV2Out.Activation.Challenge == "" {
		t.Fatalf("unexpected code v2 activation: %+v", codeV2Out.Activation)
	}
	ckmac := hmac.New(sha256.New, []byte(cfg.OTA.Activation.HMACMasterKey))
	ckmac.Write([]byte("SN-CODE-V2"))
	cdkey := ckmac.Sum(nil)
	ccmac := hmac.New(sha256.New, cdkey)
	ccmac.Write([]byte(codeV2Out.Activation.Challenge))
	csig := hex.EncodeToString(ccmac.Sum(nil))
	codeBody := `{"algorithm":"hmac-sha256","serial_number":"SN-CODE-V2","challenge":"` + codeV2Out.Activation.Challenge + `","hmac":"` + csig + `"}`
	cReq, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/xiaozhi/ota/activate", strings.NewReader(codeBody))
	cReq.Header.Set("Device-Id", "aa:bb:cc:dd:ee:04")
	cReq.Header.Set("Activation-Version", "2")
	cReq.Header.Set("Serial-Number", "SN-CODE-V2")
	cResp, err := http.DefaultClient.Do(cReq)
	if err != nil {
		t.Fatal(err)
	}
	cResp.Body.Close()
	if cResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 pending in code mode after flat v2 HMAC proof, got %d", cResp.StatusCode)
	}
	rec, err := otaMgr.Bind(codeV2Out.Activation.Code, "")
	if err != nil || !rec.V2Verified {
		t.Fatalf("expected bind ok with V2Verified=true, got rec=%+v err=%v", rec, err)
	}
}
