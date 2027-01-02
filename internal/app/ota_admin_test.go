package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

func makeTestConfigYAML(t *testing.T, dir string, extra string) string {
	t.Helper()
	p := filepath.Join(dir, "config.yaml")
	content := `
server:
  http_listen: "127.0.0.1:0"
  ws_listen: "127.0.0.1:0"
  public_http_url: "http://127.0.0.1:8003"
admin:
  enabled: true
  token: "test-admin-token"
  settings_file: "` + filepath.Join(dir, "settings.yaml") + `"
chat:
  history_dir: "` + filepath.Join(dir, "devices") + `"
  registry_file: "` + filepath.Join(dir, "registry.json") + `"
observability:
  enabled: false
  dir: "` + filepath.Join(dir, "obs") + `"
ota:
  storage_dir: "` + filepath.Join(dir, "ota") + `"
  activation:
    enabled: true
    mode: "code"
` + extra
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAppOTAAdminAndPatchSettingsPreservesOTA(t *testing.T) {
	dir := t.TempDir()
	cfgPath := makeTestConfigYAML(t, dir, "")
	a, err := New(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer a.shutdown()

	// Ensure deps.OTA is preserved across PatchSettings and Reload.
	rev := a.loaded.Revision
	patch := `{"expected_revision":"` + rev + `","tools":{"weather":{"default_city":"Казань"}}}`
	out, status := a.PatchSettings(context.Background(), []byte(patch))
	if status != http.StatusOK {
		t.Fatalf("PatchSettings failed: %d %v", status, out)
	}
	if a.prov.Get().OTA == nil {
		t.Fatal("deps.OTA wiped by PatchSettings!")
	}
	if err := a.Reload(); err != nil {
		t.Fatalf("Reload failed: %v", err)
	}
	if a.prov.Get().OTA == nil {
		t.Fatal("deps.OTA wiped by Reload!")
	}

	// Verify firmware upload & push-asset security gate.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("board_model", "esp32s3")
	fwPart, _ := mw.CreateFormFile("file", "fw.bin")
	img := make([]byte, 512)
	img[0] = 0xE9
	binary.LittleEndian.PutUint32(img[32:36], 0xABCD5432)
	copy(img[48:80], "2.0.0")
	_, _ = fwPart.Write(img)
	_ = mw.Close()

	_, st := a.UploadOTAFirmware(context.Background(), mw.FormDataContentType(), &body)
	if st != http.StatusCreated {
		t.Fatalf("UploadOTAFirmware status = %d", st)
	}

	// push-asset blocked when allow_firmware_tools == false.
	_, st = a.PushDeviceOTAAsset(context.Background(), "dev1", "127.0.0.1:8003", []byte(`{"asset_id":"abc","confirm":true}`))
	if st != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_firmware_tools=false, got %d", st)
	}

	// v2-keys CRUD never exposes key_hex.
	_, st = a.SetOTAV2Key([]byte(`{"serial_number":"SN1","key_hex":"` + strings.Repeat("aa", 32) + `"}`))
	if st != http.StatusOK {
		t.Fatalf("SetOTAV2Key = %d", st)
	}
	keysOut, _ := a.OTAV2Keys()
	rawKeys, _ := json.Marshal(keysOut)
	if strings.Contains(string(rawKeys), "aaaa") {
		t.Fatalf("v2 key value leaked in API response: %s", rawKeys)
	}

	// Status includes OTA counts.
	statusMap := a.Status()
	if statusMap["ota_firmware_count"] != 1 || statusMap["ota_activation_enabled"] != true {
		t.Fatalf("unexpected status OTA fields: %+v", statusMap)
	}
	_ = config.Default()

	// Internal errors are sanitized and mapped to normalized observability codes.
	rawErr := errors.New("open /secret/disk/path/catalog.json: permission denied")
	if got := otaClientError(rawErr); got != "internal storage error" {
		t.Fatalf("internal error leaked: %q", got)
	}
	if got := otaErrorCode(rawErr); got != "storage_error" {
		t.Fatalf("otaErrorCode(rawErr) = %q, want storage_error", got)
	}

	// MaxBytesReader limit hit during multipart upload yields 413.
	var bigBody bytes.Buffer
	bmw := multipart.NewWriter(&bigBody)
	_ = bmw.WriteField("board_model", "esp32s3")
	bp, _ := bmw.CreateFormFile("file", "big.bin")
	_, _ = bp.Write(make([]byte, 2048))
	_ = bmw.Close()
	rec := httptest.NewRecorder()
	limited := http.MaxBytesReader(rec, io.NopCloser(&bigBody), 64)
	if _, st := a.UploadOTAFirmware(context.Background(), bmw.FormDataContentType(), limited); st != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on MaxBytesReader overflow, got %d", st)
	}
}
