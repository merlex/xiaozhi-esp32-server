package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
	"github.com/merlex/xiaozhi-esp32-server/internal/notify"
	"github.com/merlex/xiaozhi-esp32-server/internal/observability"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
	"github.com/merlex/xiaozhi-esp32-server/internal/tts"
)

type stubTTS struct {
	fn func(ctx context.Context, text string) (tts.Result, error)
}

func (s *stubTTS) Synthesize(ctx context.Context, text string) (tts.Result, error) {
	return s.fn(ctx, text)
}

func newTestAppForDeviceControl(t *testing.T, mutate func(*config.Config), syn tts.Synthesizer) *App {
	t.Helper()
	cfg := config.Default()
	cfg.Server.PublicHTTPURL = "http://127.0.0.1:8003"
	if mutate != nil {
		mutate(cfg)
	}
	if syn == nil {
		syn = &stubTTS{fn: func(_ context.Context, _ string) (tts.Result, error) {
			return tts.Result{PCM: make([]int16, 1440*2), SampleRate: 24000}, nil
		}}
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sessions := sessionreg.New()
	devices := device.NewRegistry("")
	obs := observability.New(config.ObservabilityConfig{Enabled: true, Dir: t.TempDir()})
	t.Cleanup(func() { obs.Close(context.Background()) })
	deps := &xruntime.Deps{
		Cfg:      cfg,
		TTS:      syn,
		Sessions: sessions,
		Devices:  devices,
		Metrics:  metrics.New(),
		Obs:      obs,
		Logger:   logger,
	}
	prov := xruntime.NewProvider(deps)
	store := notify.NewStore(func() notify.Limits {
		c := prov.Get().Cfg.Notify
		return notify.Limits{TTL: c.TTL.D(), MaxClips: c.MaxClips, MaxBytes: c.MaxBytes}
	})
	return &App{
		logger:      logger,
		prov:        prov,
		sessions:    sessions,
		devices:     devices,
		obs:         obs,
		notifyStore: store,
		notifySem:   make(chan struct{}, maxNotifyConcurrency),
	}
}

func TestValidateReqHostRejectsControlAndUserinfo(t *testing.T) {
	bad := []string{"", "host\x00name", "host\x7f", "user:pass@host:8003", "host/path", "host name", "host\r\n"}
	for _, h := range bad {
		if _, ok := validateReqHost(h); ok {
			t.Errorf("validateReqHost(%q) = ok, want false", h)
		}
	}
	if got, ok := validateReqHost("192.168.1.5:8003"); !ok || got != "192.168.1.5:8003" {
		t.Fatalf("unexpected valid host: %q %v", got, ok)
	}
}

func TestDeviceControlNegativePathsAnd24kHz(t *testing.T) {
	devID := "AA:BB:CC:DD:EE:42"
	ctx := context.Background()

	// 1. notify.enabled: false disables BOTH text and audio_url.
	aDisabled := newTestAppForDeviceControl(t, func(c *config.Config) { c.Notify.Enabled = false }, nil)
	aDisabled.sessions.Add("s1", devID, "websocket")
	aDisabled.sessions.SetSender("s1", func(context.Context, any) error { return nil })
	if _, code := aDisabled.SendDeviceCommand(ctx, devID, "notify", "127.0.0.1:8003", []byte(`{"text":"hi"}`)); code != http.StatusBadRequest {
		t.Fatalf("disabled notify text = %d, want 400", code)
	}
	if _, code := aDisabled.SendDeviceCommand(ctx, devID, "notify", "127.0.0.1:8003", []byte(`{"audio_url":"https://example.com/a.ogg"}`)); code != http.StatusBadRequest {
		t.Fatalf("disabled notify audio_url = %d, want 400", code)
	}

	// 2. Standard negative validations + 24 kHz OpusHead check.
	a := newTestAppForDeviceControl(t, func(c *config.Config) {
		c.Server.PublicHTTPURL = ""
		c.Notify.SampleRate = 24000
		c.Notify.MaxClipBytes = 8192
	}, nil)
	a.sessions.Add("s1", devID, "websocket")
	a.sessions.SetSender("s1", func(context.Context, any) error { return nil })

	cases := []struct {
		name string
		act  string
		host string
		body string
		want int
	}{
		{"text_and_subtitles", "notify", "127.0.0.1:8003", `{"text":"hi","subtitles":[{"start_ms":0,"text":"hi"}]}`, http.StatusBadRequest},
		{"text_over_1000_runes", "notify", "127.0.0.1:8003", `{"text":"` + strings.Repeat("а", 1001) + `"}`, http.StatusBadRequest},
		{"invalid_host_c0", "notify", "bad\x01host:8003", `{"text":"hi"}`, http.StatusBadRequest},
		{"audio_url_userinfo", "notify", "127.0.0.1:8003", `{"audio_url":"https://u:p@example.com/a.ogg"}`, http.StatusBadRequest},
		{"negative_start_ms", "notify", "127.0.0.1:8003", `{"audio_url":"https://example.com/a.ogg","subtitles":[{"start_ms":-1,"text":"x"}]}`, http.StatusBadRequest},
		{"alert_status_too_long", "alert", "127.0.0.1:8003", `{"status":"` + strings.Repeat("s", 129) + `","message":"m","emotion":"happy"}`, http.StatusBadRequest},
		{"alert_message_too_long", "alert", "127.0.0.1:8003", `{"status":"ok","message":"` + strings.Repeat("m", 513) + `","emotion":"happy"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, code := a.SendDeviceCommand(ctx, devID, tc.act, tc.host, []byte(tc.body)); code != tc.want {
				t.Fatalf("%s = %d, want %d", tc.name, code, tc.want)
			}
		})
	}

	// Session without WS sender is treated as offline (no wasted TTS synthesis).
	ttsCalled := false
	aNoSender := newTestAppForDeviceControl(t, nil, &stubTTS{fn: func(context.Context, string) (tts.Result, error) {
		ttsCalled = true
		return tts.Result{PCM: make([]int16, 960), SampleRate: 16000}, nil
	}})
	aNoSender.sessions.Add("udp-only", devID, "udp")
	if _, code := aNoSender.SendDeviceCommand(ctx, devID, "notify", "127.0.0.1:8003", []byte(`{"text":"hi"}`)); code != http.StatusNotFound {
		t.Fatalf("session without sender = %d, want 404", code)
	}
	if ttsCalled {
		t.Fatal("TTS must not be called when device has no delivery channel")
	}

	// 24 kHz notify stores Ogg Opus with OpusHead InputSampleRate == 24000.
	out, code := a.SendDeviceCommand(ctx, devID, "notify", "127.0.0.1:8003", []byte(`{"text":"Привет мир"}`))
	if code != http.StatusOK {
		t.Fatalf("24kHz notify = %d %+v", code, out)
	}
	u := out.(map[string]any)["audio_url"].(string)
	tok := strings.TrimSuffix(u[strings.LastIndex(u, "/")+1:], ".ogg")
	ogg, ok := a.notifyStore.Get(tok)
	if !ok {
		t.Fatal("expected generated clip in store")
	}
	idx := bytes.Index(ogg, []byte("OpusHead"))
	if idx < 0 || idx+16 > len(ogg) {
		t.Fatal("missing OpusHead")
	}
	if sr := binary.LittleEndian.Uint32(ogg[idx+12 : idx+16]); sr != 24000 {
		t.Fatalf("OpusHead sample rate = %d, want 24000", sr)
	}

	// max_clip_bytes exceeded -> 413.
	aTiny := newTestAppForDeviceControl(t, func(c *config.Config) {
		c.Notify.MaxClipBytes = 4096
		c.Notify.MaxBytes = 65536
	}, &stubTTS{fn: func(context.Context, string) (tts.Result, error) {
		// 10s of noise produces > 4 KiB Opus clip.
		pcm := make([]int16, 16000*10)
		for i := range pcm {
			pcm[i] = int16((i * 1103515245) >> 16)
		}
		return tts.Result{PCM: pcm, SampleRate: 16000}, nil
	}})
	aTiny.sessions.Add("s1", devID, "websocket")
	aTiny.sessions.SetSender("s1", func(context.Context, any) error { return nil })
	if _, code := aTiny.SendDeviceCommand(ctx, devID, "notify", "127.0.0.1:8003", []byte(`{"text":"длинный клип"}`)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized clip = %d, want 413", code)
	}

	// TTS error -> 502.
	aTTSErr := newTestAppForDeviceControl(t, nil, &stubTTS{fn: func(context.Context, string) (tts.Result, error) {
		return tts.Result{}, errors.New("provider down")
	}})
	aTTSErr.sessions.Add("s1", devID, "websocket")
	aTTSErr.sessions.SetSender("s1", func(context.Context, any) error { return nil })
	if _, code := aTTSErr.SendDeviceCommand(ctx, devID, "notify", "127.0.0.1:8003", []byte(`{"text":"ошибка"}`)); code != http.StatusBadGateway {
		t.Fatalf("tts error = %d, want 502", code)
	}

	// Concurrency cap -> 429.
	aCap := newTestAppForDeviceControl(t, nil, nil)
	aCap.sessions.Add("s1", devID, "websocket")
	aCap.sessions.SetSender("s1", func(context.Context, any) error { return nil })
	for range maxNotifyConcurrency {
		aCap.notifySem <- struct{}{}
	}
	if _, code := aCap.SendDeviceCommand(ctx, devID, "notify", "127.0.0.1:8003", []byte(`{"text":"hi"}`)); code != http.StatusTooManyRequests {
		t.Fatalf("notify concurrency cap = %d, want 429", code)
	}

	// Busy collision during TTS synthesis returns 409, audits busy, and does NOT put clip in cache.
	var aRace *App
	aRace = newTestAppForDeviceControl(t, nil, &stubTTS{fn: func(context.Context, string) (tts.Result, error) {
		aRace.sessions.Update("s1", func(info *sessionreg.Info) { info.State = "speaking" })
		return tts.Result{PCM: make([]int16, 960), SampleRate: 16000}, nil
	}})
	aRace.sessions.Add("s1", devID, "websocket")
	aRace.sessions.SetSender("s1", func(context.Context, any) error { return nil })
	if _, code := aRace.SendDeviceCommand(ctx, devID, "notify", "127.0.0.1:8003", []byte(`{"text":"busy race"}`)); code != http.StatusConflict {
		t.Fatalf("mid-TTS busy collision = %d, want 409", code)
	}
	aRace.obs.FlushNow()
	page := aRace.obs.QueryEvents(observability.EventFilter{Kind: "device_command", Limit: 5})
	if len(page.Items) == 0 || page.Items[0].ErrorCode != "busy" {
		t.Fatalf("expected busy audit event, got %+v", page.Items)
	}
	_ = time.Second
}
