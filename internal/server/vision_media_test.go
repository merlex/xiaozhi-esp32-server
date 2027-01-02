package server

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/devmedia"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
	"github.com/merlex/xiaozhi-esp32-server/internal/vision"
)

func visionMultipart(t *testing.T, question string, image []byte) (string, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if question != "" {
		if err := mw.WriteField("question", question); err != nil {
			t.Fatal(err)
		}
	}
	fw, err := mw.CreateFormFile("file", "camera.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(image); err != nil {
		t.Fatal(err)
	}
	_ = mw.Close()
	return mw.FormDataContentType(), &buf
}

func jpegMagic(n int) []byte {
	b := []byte{0xFF, 0xD8, 0xFF, 0xE0}
	for len(b) < n {
		b = append(b, 0)
	}
	return b
}

func newVisionHTTP(t *testing.T, mutate func(*config.Config), vlm http.HandlerFunc) (*HTTP, *vision.Service, *httptest.Server) {
	t.Helper()
	cfg := config.Default()
	cfg.Server.PublicHTTPURL = "http://public.example:8003"
	if mutate != nil {
		mutate(cfg)
	}
	upstream := httptest.NewServer(vlm)
	t.Cleanup(upstream.Close)
	cfg.Vision.AllowPrivateEndpoints = true
	cfg.Vision.OpenAI.BaseURL = upstream.URL
	cfg.Vision.OpenAI.Model = "vlm"
	cfg.Vision.OpenAI.APIKey = "vk"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	tm, err := vision.NewTokenManager()
	if err != nil {
		t.Fatal(err)
	}
	svc := vision.NewService(cfg, tm, discardLogger(), nil, nil)
	prov := xruntime.NewProvider(&xruntime.Deps{Cfg: cfg, Vision: svc, Logger: discardLogger()})
	h := NewHTTP(prov, nil, nil, devmedia.NewStore(devmedia.DefaultLimits), discardLogger())
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(srv.Close)
	return h, svc, srv
}

func TestVisionExplainEndpointAuthSuccessAndErrors(t *testing.T) {
	var sawAuth atomic.Value
	var sawImageURL atomic.Bool
	handler, svc, srv := newVisionHTTP(t, func(c *config.Config) {
		c.Vision.Enabled = true
		c.Vision.MaxImageBytes = 65536
		c.Vision.MaxConcurrency = 1
	}, func(w http.ResponseWriter, r *http.Request) {
		sawAuth.Store(r.Header.Get("Authorization"))
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		if strings.Contains(string(raw), "data:image/jpeg;base64,") {
			sawImageURL.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"a red cup"}}]}`))
	})
	_ = handler

	_, token, _, err := svc.Credentials("AA:BB:CC", "", "mqtt", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	ct, body := visionMultipart(t, "what is in front?", jpegMagic(128))
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/xiaozhi/vision/explain", body)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Device-Id", "aa_bb_cc")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	var out struct {
		Success bool   `json:"success"`
		Text    string `json:"text"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || !out.Success || out.Text != "a red cup" {
		t.Fatalf("unexpected response: %s", raw)
	}
	if sawAuth.Load() != "Bearer vk" || !sawImageURL.Load() {
		t.Fatalf("upstream request auth=%v image=%v", sawAuth.Load(), sawImageURL.Load())
	}

	// Exact max_image_bytes boundary must pass thanks to the multipart MaxBytesReader overhead.
	ct, body = visionMultipart(t, "boundary", jpegMagic(65536))
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/xiaozhi/vision/explain", body)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Device-Id", "aa_bb_cc")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("exact max_image_bytes status=%d body=%s", resp.StatusCode, raw)
	}

	// Wrong device binding -> 401 and no token leak in body.
	ct, body = visionMultipart(t, "q", jpegMagic(128))
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/xiaozhi/vision/explain", body)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Device-Id", "aa_bb_ff")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, _ = http.DefaultClient.Do(req)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || strings.Contains(string(raw), token) {
		t.Fatalf("unauthorized status=%d body=%s", resp.StatusCode, raw)
	}

	// Invalid image magic -> 400.
	ct, body = visionMultipart(t, "q", []byte("not jpeg"))
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/xiaozhi/vision/explain", body)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Device-Id", "aa_bb_cc")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid image status=%d", resp.StatusCode)
	}

	// File above max_image_bytes -> 413.
	ct, body = visionMultipart(t, "q", jpegMagic(65537))
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/xiaozhi/vision/explain", body)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Device-Id", "aa_bb_cc")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("too large status=%d", resp.StatusCode)
	}

	// Concurrency limit -> 429.
	if !svc.TryAcquire() {
		t.Fatal("could not acquire test slot")
	}
	ct, body = visionMultipart(t, "q", jpegMagic(128))
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/xiaozhi/vision/explain", body)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Device-Id", "aa_bb_cc")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	svc.Release()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("busy status=%d", resp.StatusCode)
	}

	// Wrong method -> 405.
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/xiaozhi/vision/explain", nil)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status=%d", resp.StatusCode)
	}

	// Disabled Vision -> 404.
	_, _, srvDisabled := newVisionHTTP(t, func(c *config.Config) { c.Vision.Enabled = false }, func(w http.ResponseWriter, r *http.Request) {})
	req, _ = http.NewRequest(http.MethodPost, srvDisabled.URL+"/xiaozhi/vision/explain", strings.NewReader(""))
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled status=%d", resp.StatusCode)
	}
}

func TestDeviceMediaUploadPreviewRoutes(t *testing.T) {
	store := devmedia.NewStore(devmedia.DefaultLimits)
	cfg := config.Default()
	prov := xruntime.NewProvider(&xruntime.Deps{Cfg: cfg, Logger: discardLogger()})
	h := NewHTTP(prov, nil, nil, store, discardLogger())
	srv := httptest.NewServer(h.Handler())
	defer srv.Close()

	// Upload slot -> firmware POST multipart -> one-shot take.
	tok, _, err := store.CreateUploadSlot()
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "screenshot.jpg")
	img := jpegMagic(512)
	_, _ = fw.Write(img)
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/xiaozhi/device-media/upload/"+tok+".jpg", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("upload status=%d", resp.StatusCode)
	}
	got, ok := store.TakeUpload(tok)
	if !ok || !bytes.Equal(got, img) {
		t.Fatalf("upload data mismatch ok=%v len=%d", ok, len(got))
	}
	// Reuse consumed upload token -> 404.
	resp, _ = http.Post(srv.URL+"/xiaozhi/device-media/upload/"+tok+".jpg", mw.FormDataContentType(), &bytes.Buffer{})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("reused upload status=%d", resp.StatusCode)
	}

	// Preview slot -> GET and HEAD with explicit Content-Length.
	ptok, _, ext, _, err := store.PutPreview(img)
	if err != nil {
		t.Fatal(err)
	}
	url := srv.URL + "/xiaozhi/device-media/preview/" + ptok + "." + ext
	resp, err = http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Length") != "512" || !bytes.Equal(raw, img) || resp.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("preview GET status=%d len=%d cl=%q ct=%q", resp.StatusCode, len(raw), resp.Header.Get("Content-Length"), resp.Header.Get("Content-Type"))
	}
	req, _ = http.NewRequest(http.MethodHead, url, nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Length") != "512" {
		t.Fatalf("preview HEAD status=%d cl=%q", resp.StatusCode, resp.Header.Get("Content-Length"))
	}
	resp, _ = http.Get(srv.URL + "/xiaozhi/device-media/preview/" + strings.Repeat("a", 64) + ".jpg")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing preview status=%d", resp.StatusCode)
	}
}
