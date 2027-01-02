package media

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
)

func TestSSRFDisallowedAddrsAndProxyNil(t *testing.T) {
	disallowed := []string{
		"127.0.0.1",
		"10.0.0.1",
		"172.16.5.4",
		"192.168.1.1",
		"169.254.169.254",
		"0.0.0.0",
		"::1",
		"fe80::1",
		"fc00::1",
		"::ffff:127.0.0.1",
	}
	for _, s := range disallowed {
		addr := netip.MustParseAddr(s)
		if !isDisallowedAddr(addr) {
			t.Errorf("expected %s to be disallowed", s)
		}
	}
	if isDisallowedAddr(netip.MustParseAddr("8.8.8.8")) {
		t.Error("public IP 8.8.8.8 must be allowed")
	}

	c := NewSafeHTTPClient(2*time.Second, 2*time.Second, false)
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("expected http.Transport with Proxy: nil")
	}

	// Loopback server must be blocked when allowPrivate == false.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := Preflight(context.Background(), srv.URL, 2*time.Second, false); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked for loopback, got %v", err)
	}
	if err := Preflight(context.Background(), "file:///etc/passwd", 2*time.Second, true); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked for file:// scheme, got %v", err)
	}
}

func TestPreflightRedirectsAndContentType(t *testing.T) {
	var hops atomic.Int32
	var redirSrv *httptest.Server
	redirSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hops.Add(1)
		http.Redirect(w, r, redirSrv.URL+"/next", http.StatusFound)
	}))
	defer redirSrv.Close()
	if err := Preflight(context.Background(), redirSrv.URL, 2*time.Second, true); err == nil {
		t.Fatal("expected too-many-redirects error")
	}

	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>not audio</html>"))
	}))
	defer htmlSrv.Close()
	if err := Preflight(context.Background(), htmlSrv.URL, 2*time.Second, true); err == nil {
		t.Fatal("expected content-type rejection")
	}
}

func TestPreflightAndStreamPCMRoundTripOpus(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	mp3Data, err := os.ReadFile(filepath.Join("..", "audio", "testdata", "sine_24k.mp3"))
	if err != nil {
		t.Fatalf("read mp3 fixture: %v", err)
	}
	var closed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(mp3Data)
		closed.Add(1)
	}))
	defer srv.Close()

	if err := Preflight(context.Background(), srv.URL, 3*time.Second, true); err != nil {
		t.Fatalf("Preflight failed: %v", err)
	}

	enc, err := audio.NewOpusEncoder()
	if err != nil {
		t.Fatal(err)
	}
	dec, err := audio.NewOpusDecoder()
	if err != nil {
		t.Fatal(err)
	}

	frames := 0
	err = StreamPCM(context.Background(), srv.URL, 3*time.Second, true, func(frame []int16) bool {
		if len(frame) != protocol.SamplesPerFrame {
			t.Errorf("frame len = %d, want %d", len(frame), protocol.SamplesPerFrame)
			return false
		}
		pkt, err := enc.Encode(frame)
		if err != nil {
			t.Errorf("opus encode: %v", err)
			return false
		}
		out, err := dec.Decode(pkt)
		if err != nil || len(out) != protocol.SamplesPerFrame {
			t.Errorf("opus decode: len=%d err=%v", len(out), err)
			return false
		}
		frames++
		return true
	})
	if err != nil {
		t.Fatalf("StreamPCM: %v", err)
	}
	if frames < 2 {
		t.Fatalf("expected >= 2 decoded frames, got %d", frames)
	}
}

func TestStreamPCMWithFormat24k(t *testing.T) {
	mp3Data, err := os.ReadFile(filepath.Join("..", "audio", "testdata", "sine_24k.mp3"))
	if err != nil {
		t.Fatalf("read mp3 fixture: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(mp3Data)
	}))
	defer srv.Close()
	for _, frameSamples := range []int{480, 960, 1440} {
		frames := 0
		err := StreamPCMWithFormat(context.Background(), srv.URL, 3*time.Second, true, 24000, frameSamples, func(frame []int16) bool {
			if len(frame) != frameSamples {
				t.Errorf("frame len=%d want %d", len(frame), frameSamples)
				return false
			}
			frames++
			return frames < 4
		})
		if err != nil {
			t.Fatalf("StreamPCMWithFormat(%d): %v", frameSamples, err)
		}
		if frames < 2 {
			t.Fatalf("frameSamples=%d: got %d frames, want >=2", frameSamples, frames)
		}
	}
}
