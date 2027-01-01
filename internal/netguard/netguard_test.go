package netguard

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBlocksPrivateByDefaultAndAllowsExplicitPolicy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	// Default policy must block loopback.
	pubClient := NewClient(Policy{DialTimeout: 3 * time.Second, ClientTimeout: 3 * time.Second})
	resp, err := pubClient.Get(srv.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("expected loopback to be blocked by default policy")
	}
	if !errors.Is(err, ErrBlocked) {
		t.Fatalf("expected ErrBlocked, got %v", err)
	}

	// Explicit AllowPrivate permits loopback.
	privClient := NewClient(Policy{AllowPrivate: true, DialTimeout: 3 * time.Second, ClientTimeout: 3 * time.Second})
	resp, err = privClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("expected AllowPrivate to permit loopback: %v", err)
	}
	resp.Body.Close()

	// Explicit AllowedPrivateHosts CIDR permits 127.0.0.1/32.
	cidrClient := NewClient(Policy{AllowedPrivateHosts: []string{"127.0.0.1/32"}, DialTimeout: 3 * time.Second, ClientTimeout: 3 * time.Second})
	resp, err = cidrClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("expected AllowedPrivateHosts CIDR to permit loopback: %v", err)
	}
	resp.Body.Close()
}

func TestRedirectBlocksDisallowedTargetAndStripsCrossOriginCredentials(t *testing.T) {
	// Target on a different origin inspects headers.
	var gotAuth, gotCustom, gotCookie string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCustom = r.Header.Get("X-Secret-Header")
		gotCookie = r.Header.Get("Cookie")
		_, _ = w.Write([]byte("target"))
	}))
	defer target.Close()

	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redir.Close()

	client := NewClient(Policy{AllowPrivate: true, DialTimeout: 3 * time.Second, ClientTimeout: 3 * time.Second})
	req, _ := http.NewRequest(http.MethodGet, redir.URL, nil)
	req.Header.Set("Authorization", "Bearer top-secret")
	req.Header.Set("X-Secret-Header", "custom-secret")
	req.Header.Set("Cookie", "sid=abc")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("redirect failed: %v", err)
	}
	resp.Body.Close()
	if gotAuth != "" || gotCustom != "" || gotCookie != "" {
		t.Fatalf("credentials leaked on cross-origin redirect: auth=%q custom=%q cookie=%q", gotAuth, gotCustom, gotCookie)
	}

	// Redirect to non-http scheme must be blocked.
	badScheme := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
	}))
	defer badScheme.Close()
	resp, err = client.Get(badScheme.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("expected redirect to file:// to be blocked")
	}
	if !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected ErrBlocked error, got %v", err)
	}
}

func TestCrossOriginRedirectBlockedForPostBodyAndPolicy(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte("target"))
	}))
	defer target.Close()

	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, code)
		}))
		client := NewClient(Policy{AllowPrivate: true, DialTimeout: 3 * time.Second, ClientTimeout: 3 * time.Second})
		req, _ := http.NewRequest(http.MethodPost, redir.URL, bytes.NewBufferString(`{"api_key":"secret-key"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		redir.Close()
		if err == nil {
			resp.Body.Close()
			t.Fatalf("status %d cross-origin POST redirect must be blocked", code)
		}
		if !errors.Is(err, ErrBlocked) {
			t.Fatalf("status %d expected ErrBlocked, got %v", code, err)
		}
	}

	// DisallowCrossOriginRedirects blocks even GET 302 redirects.
	redirGet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirGet.Close()
	strictClient := NewClient(Policy{
		AllowPrivate:                 true,
		DialTimeout:                  3 * time.Second,
		ClientTimeout:                3 * time.Second,
		DisallowCrossOriginRedirects: true,
	})
	resp, err := strictClient.Get(redirGet.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("expected DisallowCrossOriginRedirects to block cross-origin GET 302")
	}
	if !errors.Is(err, ErrBlocked) {
		t.Fatalf("expected ErrBlocked for strict GET redirect, got %v", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("target server must receive 0 requests, got %d", targetHits.Load())
	}

	// Same-origin 307 POST redirect still succeeds.
	sameOrig := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/new", http.StatusTemporaryRedirect)
			return
		}
		body, _ := io.ReadAll(r.Body)
		_, _ = w.Write(body)
	}))
	defer sameOrig.Close()
	req, _ := http.NewRequest(http.MethodPost, sameOrig.URL+"/old", bytes.NewBufferString(`{"ok":true}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err = strictClient.Do(req)
	if err != nil {
		t.Fatalf("same-origin 307 redirect failed: %v", err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(got) != `{"ok":true}` {
		t.Fatalf("same-origin 307 unexpected response: code=%d body=%q", resp.StatusCode, got)
	}
}
