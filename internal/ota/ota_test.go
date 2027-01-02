package ota

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

func makeFakeESPFirmware(version, project, idf string, elfByte byte) []byte {
	buf := make([]byte, 512)
	buf[0] = 0xE9
	binary.LittleEndian.PutUint32(buf[32:36], 0xABCD5432)
	copy(buf[48:80], version)
	copy(buf[80:112], project)
	copy(buf[144:176], idf)
	for i := 176; i < 208; i++ {
		buf[i] = elfByte
	}
	return buf
}

func makeMultipart(fields map[string]string, fileName string, fileData []byte) (string, *bytes.Buffer) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for k, v := range fields {
		_ = w.WriteField(k, v)
	}
	if fileName != "" {
		fw, _ := w.CreateFormFile("file", fileName)
		_, _ = fw.Write(fileData)
	}
	_ = w.Close()
	return w.FormDataContentType(), &body
}

func makeLVGLAsset(files uint32, payload []byte) []byte {
	var sum uint32
	for _, b := range payload {
		sum += uint32(b)
	}
	buf := make([]byte, 12+len(payload))
	binary.LittleEndian.PutUint32(buf[0:4], files)
	binary.LittleEndian.PutUint32(buf[4:8], sum&0xFFFF)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(len(payload)))
	copy(buf[12:], payload)
	return buf
}

func signHex(key []byte, challenge string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(challenge))
	return hex.EncodeToString(mac.Sum(nil))
}

func TestVersionCompare(t *testing.T) {
	if _, err := ParseDotVersion("1.2.3-beta"); err == nil {
		t.Fatal("expected error for non-numeric suffix")
	}
	if c, err := CompareDotVersion("1.10.0", "1.2.9"); err != nil || c != 1 {
		t.Fatalf("got c=%d err=%v", c, err)
	}
	if c, err := CompareDotVersion("1.2", "1.2.0"); err != nil || c != 0 {
		t.Fatalf("got c=%d err=%v", c, err)
	}
}

func TestActivationCodeAndV2Modes(t *testing.T) {
	cfg := config.Default().OTA
	cfg.Activation.Enabled = true
	cfg.Activation.Mode = "code"
	cfg.Activation.CodeTTL = config.Duration(5 * time.Minute)
	auth := config.AuthConfig{}

	m, err := NewManager(t.TempDir(), func() config.OTAConfig { return cfg })
	if err != nil {
		t.Fatal(err)
	}

	// v1 pending + code reuse within TTL + localization
	act1, err := m.EnsurePending("aa:bb:cc:00:00:01", 1, "", "ru-RU", auth)
	if err != nil {
		t.Fatal(err)
	}
	if len(act1.Code) != 6 || !strings.Contains(act1.Message, "Введите код") {
		t.Fatalf("unexpected v1 activation: %+v", act1)
	}
	act2, err := m.EnsurePending("AA:BB:CC:00:00:01", 1, "", "ru-RU", auth)
	if err != nil || act2.Code != act1.Code || act2.Challenge != act1.Challenge {
		t.Fatalf("expected reused code+challenge, got %+v vs %+v", act1, act2)
	}
	if res := m.HandleActivate(ActivateInput{ClientIP: "1.2.3.4", DeviceID: "aa:bb:cc:00:00:01", ActivationVersion: 1}, auth); res.HTTPStatus != 202 {
		t.Fatalf("expected 202 pending, got %+v", res)
	}
	if _, err := m.Bind(act1.Code, ""); err != nil {
		t.Fatalf("bind failed: %v", err)
	}
	if !m.IsDeviceActivated("aa_bb_cc_00_00_01", auth) {
		t.Fatal("device should be activated")
	}

	// v2 in mode=code WITH provisioned key keeps challenge across 202 polls and requires v2_verified to bind
	keyHex := strings.Repeat("ab", 32)
	keyBytes, _ := hex.DecodeString(keyHex)
	if err := m.SetV2Key("SN-KEYED", keyHex); err != nil {
		t.Fatal(err)
	}
	v2Act, err := m.EnsurePending("aa:bb:cc:00:00:02", 2, "SN-KEYED", "zh-CN", auth)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(v2Act.Message, "激活码") {
		t.Fatalf("expected zh message, got %q", v2Act.Message)
	}
	if _, err := m.Bind(v2Act.Code, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict before HMAC verification, got %v", err)
	}
	in := ActivateInput{
		ClientIP:          "1.2.3.5",
		DeviceID:          "aa:bb:cc:00:00:02",
		ActivationVersion: 2,
		SerialNumber:      "SN-KEYED",
		Algorithm:         "hmac-sha256",
		PayloadSerial:     "SN-KEYED",
		Challenge:         v2Act.Challenge,
		HMAC:              signHex(keyBytes, v2Act.Challenge),
	}
	// Poll twice to confirm challenge is NOT burned on 202 in mode=code.
	for i := 0; i < 2; i++ {
		if res := m.HandleActivate(in, auth); res.HTTPStatus != 202 {
			t.Fatalf("poll %d: expected 202, got %+v", i, res)
		}
	}
	if _, err := m.Bind(v2Act.Code, ""); err != nil {
		t.Fatalf("expected bind to succeed after v2_verified: %v", err)
	}

	// v2 in mode=code WITHOUT key allows code-only confirmation
	v2NoKey, err := m.EnsurePending("aa:bb:cc:00:00:03", 2, "SN-NOKEY", "en-US", auth)
	if err != nil {
		t.Fatal(err)
	}
	res := m.HandleActivate(ActivateInput{ClientIP: "1.2.3.6", DeviceID: "aa:bb:cc:00:00:03", ActivationVersion: 2, SerialNumber: "SN-NOKEY"}, auth)
	if res.HTTPStatus != 202 {
		t.Fatalf("expected 202 for v2 without key in code mode, got %+v", res)
	}
	rec, err := m.Bind(v2NoKey.Code, "")
	if err != nil || rec.V2Verified {
		t.Fatalf("expected bind ok with V2Verified=false, got rec=%+v err=%v", rec, err)
	}

	// mode=hmac_auto with master key derived key
	cfg.Activation.Mode = "hmac_auto"
	cfg.Activation.HMACMasterKey = "master-secret"
	derivedAct, err := m.EnsurePending("aa:bb:cc:00:00:04", 2, "SN-DERIVED", "en-US", auth)
	if err != nil {
		t.Fatal(err)
	}
	if derivedAct.Code != "" {
		t.Fatalf("expected empty code for v2 in hmac_auto, got %q", derivedAct.Code)
	}
	dmac := hmac.New(sha256.New, []byte("master-secret"))
	dmac.Write([]byte("SN-DERIVED"))
	dkey := dmac.Sum(nil)
	res = m.HandleActivate(ActivateInput{
		ClientIP:          "1.2.3.7",
		DeviceID:          "aa:bb:cc:00:00:04",
		ActivationVersion: 2,
		SerialNumber:      "SN-DERIVED",
		Algorithm:         "hmac-sha256",
		PayloadSerial:     "SN-DERIVED",
		Challenge:         derivedAct.Challenge,
		HMAC:              signHex(dkey, derivedAct.Challenge),
	}, auth)
	if res.HTTPStatus != 200 {
		t.Fatalf("expected 200 auto-activation, got %+v", res)
	}

	// mode=strict_v2 rejects v1 on both EnsurePending and HandleActivate
	cfg.Activation.Mode = "strict_v2"
	if _, err := m.EnsurePending("aa:bb:cc:00:00:05", 1, "", "en-US", auth); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for v1 in strict_v2, got %v", err)
	}
	if res := m.HandleActivate(ActivateInput{ClientIP: "1.2.3.8", DeviceID: "aa:bb:cc:00:00:05", ActivationVersion: 1}, auth); res.HTTPStatus != 403 {
		t.Fatalf("expected 403 for v1 activate in strict_v2, got %+v", res)
	}

	// Rate limit -> 429 after 20 failures
	_, _ = m.EnsurePending("aa:bb:cc:00:00:06", 2, "SN-BAD", "en-US", auth)
	badIn := ActivateInput{
		ClientIP:          "1.2.3.9",
		DeviceID:          "aa:bb:cc:00:00:06",
		ActivationVersion: 2,
		SerialNumber:      "SN-BAD",
		Algorithm:         "hmac-sha256",
		PayloadSerial:     "SN-BAD",
		Challenge:         "wrong",
		HMAC:              strings.Repeat("00", 32),
	}
	for i := 0; i < MaxActivateFailuresPerMin; i++ {
		if r := m.HandleActivate(badIn, auth); r.HTTPStatus != 401 {
			t.Fatalf("attempt %d: expected 401, got %+v", i, r)
		}
	}
	if r := m.HandleActivate(badIn, auth); r.HTTPStatus != 429 {
		t.Fatalf("expected 429 after rate limit, got %+v", r)
	}
}

func TestFirmwareCatalogAndOneShotForce(t *testing.T) {
	cfg := config.Default().OTA
	m, err := NewManager(t.TempDir(), func() config.OTAConfig { return cfg })
	if err != nil {
		t.Fatal(err)
	}

	// Reject invalid firmware magic
	ct, body := makeMultipart(map[string]string{"board_model": "esp32s3"}, "bad.bin", bytes.Repeat([]byte{0x00}, 400))
	if _, err := m.UploadFirmware(ct, body); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("expected ErrBadRequest for bad magic, got %v", err)
	}
	// Reject non-numeric version
	ct, body = makeMultipart(map[string]string{"board_model": "esp32s3"}, "beta.bin", makeFakeESPFirmware("1.2.3-beta", "xz", "v6.0", 0x11))
	if _, err := m.UploadFirmware(ct, body); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("expected ErrBadRequest for beta version, got %v", err)
	}
	// Reject mismatched version label
	ct, body = makeMultipart(map[string]string{"board_model": "esp32s3", "version": "9.9.9"}, "fw.bin", makeFakeESPFirmware("1.2.3", "xz", "v6.0", 0x11))
	if _, err := m.UploadFirmware(ct, body); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("expected ErrBadRequest for mismatched version label, got %v", err)
	}

	// Upload valid firmware
	ct, body = makeMultipart(map[string]string{"board_model": "esp32s3", "chip_model": "esp32s3", "notes": "first"}, "fw.bin", makeFakeESPFirmware("1.2.3", "xiaozhi", "v6.0.1", 0xaa))
	fw, err := m.UploadFirmware(ct, body)
	if err != nil {
		t.Fatal(err)
	}
	if fw.Version != "1.2.3" || fw.Status != "draft" || fw.ProjectName != "xiaozhi" {
		t.Fatalf("unexpected firmware entry: %+v", fw)
	}
	urlFn := func(id string) string { return fmt.Sprintf("http://127.0.0.1:8003/xiaozhi/ota/firmware/%s.bin", id) }

	// Assign same-version force:1 target
	if _, err := m.SetDeviceTarget("dev1", fw.ID, true, false); err != nil {
		t.Fatal(err)
	}
	// Rejected by URL > 255 does NOT set OfferedAt
	sel, err := m.SelectFirmware("dev1", "esp32s3", "esp32s3", "1.2.3", fw.ELFSHA256, 4<<20, func(id string) string {
		return "http://example.com/" + strings.Repeat("a", 260) + id
	})
	if err != nil || sel != nil {
		t.Fatalf("expected rejected long URL, got sel=%+v err=%v", sel, err)
	}
	if tgt, _ := m.DeviceTargetFor("dev1"); tgt.OfferedAt != 0 {
		t.Fatalf("OfferedAt must stay 0 after URL rejection, got %d", tgt.OfferedAt)
	}
	// First valid offer emits force:1 even for equal version & elf_sha256
	sel, err = m.SelectFirmware("dev1", "esp32s3", "esp32s3", "1.2.3", fw.ELFSHA256, 4<<20, urlFn)
	if err != nil || sel == nil || !sel.Force {
		t.Fatalf("expected first force:1 offer, got sel=%+v err=%v", sel, err)
	}
	// Mismatched version on next OTA does NOT repeat force:1 and keeps target
	sel, err = m.SelectFirmware("dev1", "esp32s3", "esp32s3", "1.0.0", "00", 4<<20, urlFn)
	if err != nil || sel != nil {
		t.Fatalf("expected no repeat force offer, got sel=%+v err=%v", sel, err)
	}
	if _, ok := m.DeviceTargetFor("dev1"); !ok {
		t.Fatal("target should remain until matching version/elf_sha256")
	}
	// Matching version clears target
	sel, err = m.SelectFirmware("dev1", "esp32s3", "esp32s3", "1.2.3", fw.ELFSHA256, 4<<20, urlFn)
	if err != nil || sel != nil {
		t.Fatalf("expected nil after target cleared, got sel=%+v err=%v", sel, err)
	}
	if _, ok := m.DeviceTargetFor("dev1"); ok {
		t.Fatal("target should be cleared after matching OTA")
	}

	// Activate release & verify partition size check + path traversal protection
	if _, err := m.SetFirmwareStatus(fw.ID, "active"); err != nil {
		t.Fatal(err)
	}
	if sel, _ := m.SelectFirmware("dev2", "esp32s3", "esp32s3", "1.0.0", "", 256, urlFn); sel != nil {
		t.Fatal("expected release rejected when larger than ota partition")
	}
	if sel, _ := m.SelectFirmware("dev2", "esp32s3", "esp32s3", "1.0.0", "", 4<<20, urlFn); sel == nil || sel.Force {
		t.Fatalf("expected active release offered without force, got %+v", sel)
	}
	if _, _, err := m.OpenFirmwareFile("../catalog.json"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for traversal, got %v", err)
	}
	if err := m.DeleteFirmware(fw.ID, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict deleting active release, got %v", err)
	}
}

func TestAssetUploadFormats(t *testing.T) {
	cfg := config.Default().OTA
	m, err := NewManager(t.TempDir(), func() config.OTAConfig { return cfg })
	if err != nil {
		t.Fatal(err)
	}

	// LVGL valid checksum
	ct, body := makeMultipart(map[string]string{"name": "theme-lvgl"}, "a.bin", makeLVGLAsset(2, []byte("hello world asset payload")))
	a1, err := m.UploadAsset(ct, body)
	if err != nil || a1.Format != "lvgl" || !a1.ChecksumOK {
		t.Fatalf("unexpected LVGL asset: %+v err=%v", a1, err)
	}
	// BundleFS
	ct, body = makeMultipart(map[string]string{"name": "theme-bundle"}, "b.bin", []byte("MPBUNDLE\x01\x00\x00\x00test"))
	a2, err := m.UploadAsset(ct, body)
	if err != nil || a2.Format != "bundlefs" || !a2.ChecksumOK {
		t.Fatalf("unexpected BundleFS asset: %+v err=%v", a2, err)
	}
	// Raw fallback with warning
	ct, body = makeMultipart(map[string]string{"name": "emote-raw"}, "c.bin", []byte("RAWDATA1234567890"))
	a3, err := m.UploadAsset(ct, body)
	if err != nil || a3.Format != "raw" || a3.Warning == "" {
		t.Fatalf("unexpected raw asset: %+v err=%v", a3, err)
	}
}

func TestLVGLChecksumUnsignedOnly(t *testing.T) {
	cfg := config.Default().OTA
	m, err := NewManager(t.TempDir(), func() config.OTAConfig { return cfg })
	if err != nil {
		t.Fatal(err)
	}
	// Bytes >= 0x80 differ between unsigned and signed sums.
	payload := []byte{0x80, 0xFF, 0xFE, 0xA5, 0x90, 0x81, 0xC0, 0xD0}
	ct, body := makeMultipart(map[string]string{"name": "unsigned-ok"}, "u.bin", makeLVGLAsset(1, payload))
	a, err := m.UploadAsset(ct, body)
	if err != nil || a.Format != "lvgl" || !a.ChecksumOK {
		t.Fatalf("expected unsigned LVGL asset accepted, got a=%+v err=%v", a, err)
	}

	var signedSum int32
	for _, b := range payload {
		signedSum += int32(int8(b))
	}
	bad := make([]byte, 12+len(payload))
	binary.LittleEndian.PutUint32(bad[0:4], 1)
	binary.LittleEndian.PutUint32(bad[4:8], uint32(signedSum)&0xFFFF)
	binary.LittleEndian.PutUint32(bad[8:12], uint32(len(payload)))
	copy(bad[12:], payload)
	ct, body = makeMultipart(map[string]string{"name": "signed-bad"}, "s.bin", bad)
	if _, err := m.UploadAsset(ct, body); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("expected signed-only LVGL checksum rejected with ErrBadRequest, got %v", err)
	}
}

func TestActivatedDeviceBypassesRateLimitAfterBind(t *testing.T) {
	cfg := config.Default().OTA
	cfg.Activation.Enabled = true
	cfg.Activation.Mode = "code"
	auth := config.AuthConfig{}
	m, err := NewManager(t.TempDir(), func() config.OTAConfig { return cfg })
	if err != nil {
		t.Fatal(err)
	}
	keyHex := strings.Repeat("cd", 32)
	if err := m.SetV2Key("SN-RL", keyHex); err != nil {
		t.Fatal(err)
	}
	act, err := m.EnsurePending("aa:bb:cc:11:22:33", 2, "SN-RL", "en-US", auth)
	if err != nil {
		t.Fatal(err)
	}
	badIn := ActivateInput{
		ClientIP:          "10.0.0.2",
		DeviceID:          "aa:bb:cc:11:22:33",
		ActivationVersion: 2,
		SerialNumber:      "SN-RL",
		Algorithm:         "hmac-sha256",
		PayloadSerial:     "SN-RL",
		Challenge:         act.Challenge,
		HMAC:              strings.Repeat("00", 32),
	}
	for i := 0; i < MaxActivateFailuresPerMin; i++ {
		if r := m.HandleActivate(badIn, auth); r.HTTPStatus != 401 {
			t.Fatalf("attempt %d: expected 401, got %+v", i, r)
		}
	}
	if r := m.HandleActivate(badIn, auth); r.HTTPStatus != 429 {
		t.Fatalf("expected 429 while pending, got %+v", r)
	}

	// Simulate valid proof then bind -> rate limit must not block activated device.
	m.mu.Lock()
	m.pending[normDev("aa:bb:cc:11:22:33")].V2Verified = true
	m.mu.Unlock()
	if _, err := m.Bind(act.Code, ""); err != nil {
		t.Fatalf("bind failed: %v", err)
	}
	if r := m.HandleActivate(badIn, auth); r.HTTPStatus != 200 {
		t.Fatalf("expected 200 for activated device after bind despite prior failures, got %+v", r)
	}
}

func TestInMemoryRollbackOnPersistError(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default().OTA
	cfg.Activation.Enabled = true
	cfg.Activation.Mode = "code"
	auth := config.AuthConfig{}
	m, err := NewManager(dir, func() config.OTAConfig { return cfg })
	if err != nil {
		t.Fatal(err)
	}

	// Seed valid state first.
	act, err := m.EnsurePending("dev-rb", 1, "", "en-US", auth)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetV2Key("SN-RB", strings.Repeat("11", 32)); err != nil {
		t.Fatal(err)
	}
	ct, body := makeMultipart(map[string]string{"board_model": "esp32s3"}, "fw1.bin", makeFakeESPFirmware("1.0.0", "xz", "v6.0", 0x01))
	fw1, err := m.UploadFirmware(ct, body)
	if err != nil {
		t.Fatal(err)
	}
	ct, body = makeMultipart(map[string]string{"board_model": "esp32s3"}, "fw2.bin", makeFakeESPFirmware("1.1.0", "xz", "v6.0", 0x02))
	fw2, err := m.UploadFirmware(ct, body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetFirmwareStatus(fw1.ID, "active"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetDeviceTarget("dev-rb", fw2.ID, true, false); err != nil {
		t.Fatal(err)
	}

	// Break atomic rename by replacing JSON files with directories.
	breakFile := func(path string) {
		t.Helper()
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	breakFile(m.activationsPath())
	breakFile(m.v2KeysPath())
	breakFile(m.catalogPath())

	// Bind rollback
	if _, err := m.Bind(act.Code, ""); err == nil {
		t.Fatal("expected Bind error when activations.json is a directory")
	}
	if m.IsDeviceActivated("dev-rb", auth) {
		t.Fatal("device must not be activated in memory after failed Bind save")
	}
	if m.ActivationStatus("dev-rb", auth) != "pending" {
		t.Fatal("pending record must remain intact after failed Bind save")
	}

	// HandleActivate (hmac_auto) rollback
	cfg.Activation.Mode = "hmac_auto"
	keyHex := strings.Repeat("11", 32)
	keyBytes, _ := hex.DecodeString(keyHex)
	m.mu.Lock()
	m.pending["dev-v2-rb"] = &PendingActivation{
		DeviceID: "dev-v2-rb", Challenge: "chal-rb", ActivationVersion: 2, SerialNumber: "SN-RB",
		CreatedAt: m.now().UnixMilli(), ExpiresAt: m.now().Add(time.Minute).UnixMilli(),
	}
	m.mu.Unlock()
	res := m.HandleActivate(ActivateInput{
		ClientIP: "1.2.3.4", DeviceID: "dev-v2-rb", ActivationVersion: 2,
		SerialNumber: "SN-RB", Algorithm: "hmac-sha256", PayloadSerial: "SN-RB",
		Challenge: "chal-rb", HMAC: signHex(keyBytes, "chal-rb"),
	}, auth)
	if res.HTTPStatus != 500 {
		t.Fatalf("expected 500 on save failure, got %+v", res)
	}
	if m.IsDeviceActivated("dev-v2-rb", auth) {
		t.Fatal("dev-v2-rb must not be active in memory after save failure")
	}
	if _, ok := m.pending["dev-v2-rb"]; !ok {
		t.Fatal("dev-v2-rb pending must be rolled back after save failure")
	}

	// SetV2Key / DeleteV2Key rollback
	if err := m.SetV2Key("SN-NEW", strings.Repeat("22", 32)); err == nil {
		t.Fatal("expected SetV2Key error")
	}
	if len(m.ListV2Keys()) != 1 {
		t.Fatalf("v2 keys mutated on failed SetV2Key: %+v", m.ListV2Keys())
	}
	if err := m.DeleteV2Key("SN-RB"); err == nil {
		t.Fatal("expected DeleteV2Key error")
	}
	if len(m.ListV2Keys()) != 1 {
		t.Fatalf("v2 keys mutated on failed DeleteV2Key: %+v", m.ListV2Keys())
	}

	// SetFirmwareStatus / DeleteFirmware / SelectFirmware OfferedAt rollback
	if _, err := m.SetFirmwareStatus(fw2.ID, "active"); err == nil {
		t.Fatal("expected SetFirmwareStatus error")
	}
	if f1, _ := m.GetFirmware(fw1.ID); f1.Status != "active" {
		t.Fatalf("fw1 status changed on failed save: %+v", f1)
	}
	if f2, _ := m.GetFirmware(fw2.ID); f2.Status != "draft" {
		t.Fatalf("fw2 status changed on failed save: %+v", f2)
	}
	if err := m.DeleteFirmware(fw2.ID, true); err == nil {
		t.Fatal("expected DeleteFirmware error")
	}
	if _, ok := m.GetFirmware(fw2.ID); !ok {
		t.Fatal("fw2 deleted from memory on failed save")
	}
	if _, err := m.SelectFirmware("dev-rb", "esp32s3", "", "1.0.0", "", 4<<20, func(id string) string {
		return "http://127.0.0.1:8003/xiaozhi/ota/firmware/" + id + ".bin"
	}); err == nil {
		t.Fatal("expected SelectFirmware error on OfferedAt persist failure")
	}
	if tgt, ok := m.DeviceTargetFor("dev-rb"); !ok || tgt.OfferedAt != 0 {
		t.Fatalf("OfferedAt must be rolled back to 0 on save failure, got ok=%v tgt=%+v", ok, tgt)
	}
}

func TestUploadMaxBytesErrorMapsToErrTooLarge(t *testing.T) {
	cfg := config.Default().OTA
	m, err := NewManager(t.TempDir(), func() config.OTAConfig { return cfg })
	if err != nil {
		t.Fatal(err)
	}
	ct, body := makeMultipart(map[string]string{"board_model": "esp32s3"}, "fw.bin", makeFakeESPFirmware("1.0.0", "xz", "v6.0", 0xaa))
	rec := httptest.NewRecorder()
	limited := http.MaxBytesReader(rec, io.NopCloser(bytes.NewReader(body.Bytes())), 32)
	if _, err := m.UploadFirmware(ct, limited); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge on MaxBytesReader NextPart hit, got %v", err)
	}
	rec2 := httptest.NewRecorder()
	limited2 := http.MaxBytesReader(rec2, io.NopCloser(bytes.NewReader(body.Bytes())), 32)
	if _, err := m.UploadAsset(ct, limited2); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge on asset MaxBytesReader NextPart hit, got %v", err)
	}
}

func TestV2SerialMismatchDoesNotClearV2VerifiedAndUniqueCodes(t *testing.T) {
	cfg := config.Default().OTA
	cfg.Activation.Enabled = true
	cfg.Activation.Mode = "code"
	auth := config.AuthConfig{}
	m, err := NewManager(t.TempDir(), func() config.OTAConfig { return cfg })
	if err != nil {
		t.Fatal(err)
	}
	keyHex := strings.Repeat("ef", 32)
	keyBytes, _ := hex.DecodeString(keyHex)
	if err := m.SetV2Key("SN-REAL", keyHex); err != nil {
		t.Fatal(err)
	}
	act, err := m.EnsurePending("aa:bb:cc:33:44:55", 2, "SN-REAL", "en-US", auth)
	if err != nil {
		t.Fatal(err)
	}
	good := ActivateInput{
		ClientIP: "1.1.1.1", DeviceID: "aa:bb:cc:33:44:55", ActivationVersion: 2,
		SerialNumber: "SN-REAL", Algorithm: "hmac-sha256", PayloadSerial: "SN-REAL",
		Challenge: act.Challenge, HMAC: signHex(keyBytes, act.Challenge),
	}
	if r := m.HandleActivate(good, auth); r.HTTPStatus != 202 {
		t.Fatalf("expected 202, got %+v", r)
	}
	// Spoofed unknown serial must be rejected with 401 and must NOT clear V2Verified.
	spoof := ActivateInput{
		ClientIP: "2.2.2.2", DeviceID: "aa:bb:cc:33:44:55", ActivationVersion: 2,
		SerialNumber: "SN-FAKE", Algorithm: "hmac-sha256", PayloadSerial: "SN-FAKE",
		Challenge: act.Challenge, HMAC: strings.Repeat("00", 32),
	}
	if r := m.HandleActivate(spoof, auth); r.HTTPStatus != 401 || r.ErrCode != "serial_mismatch" {
		t.Fatalf("expected 401 serial_mismatch, got %+v", r)
	}
	rec, err := m.Bind(act.Code, "")
	if err != nil || !rec.V2Verified {
		t.Fatalf("expected bind ok with V2Verified still true, got rec=%+v err=%v", rec, err)
	}

	// Ensure unique 6-digit codes across concurrent pending devices.
	seen := map[string]bool{}
	for i := 0; i < 32; i++ {
		a, err := m.EnsurePending(fmt.Sprintf("aa:bb:cc:44:00:%02x", i), 1, "", "en-US", auth)
		if err != nil {
			t.Fatal(err)
		}
		if seen[a.Code] {
			t.Fatalf("duplicate pending activation code generated: %s", a.Code)
		}
		seen[a.Code] = true
	}
}

func TestBindPersistsPendingPrune(t *testing.T) {
	cfg := config.Default().OTA
	cfg.Activation.Enabled = true
	cfg.Activation.Mode = "code"
	m, err := NewManager(t.TempDir(), func() config.OTAConfig { return cfg })
	if err != nil {
		t.Fatal(err)
	}
	now := m.now()
	m.mu.Lock()
	m.pending["dev-expired"] = &PendingActivation{
		DeviceID:          "dev-expired",
		Code:              "123456",
		Challenge:         "chal",
		ActivationVersion: 1,
		CreatedAt:         now.Add(-time.Hour).UnixMilli(),
		ExpiresAt:         now.Add(-time.Minute).UnixMilli(),
	}
	if err := m.saveActivationsLocked(); err != nil {
		m.mu.Unlock()
		t.Fatal(err)
	}
	m.mu.Unlock()

	if _, err := m.Bind("123456", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for expired code, got %v", err)
	}
	var af activationsFile
	if err := readJSONFile(m.activationsPath(), &af); err != nil {
		t.Fatal(err)
	}
	if _, ok := af.Pending["dev-expired"]; ok {
		t.Fatal("expired pending record was not pruned from disk by Bind")
	}
}
