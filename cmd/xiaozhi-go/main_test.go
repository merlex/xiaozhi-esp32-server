package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveHealthcheckURL(t *testing.T) {
	t.Run("explicit URL takes precedence", func(t *testing.T) {
		got := resolveHealthcheckURL("/nonexistent.yaml", "http://127.0.0.1:9999/ready")
		want := "http://127.0.0.1:9999/ready"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("reads port from config and normalizes 0.0.0.0", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		content := "server:\n  http_listen: \"0.0.0.0:9003\"\n  ws_listen: \"0.0.0.0:9000\"\n"
		if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		got := resolveHealthcheckURL(cfgPath, "")
		want := "http://127.0.0.1:9003/healthz"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("falls back to default on missing config", func(t *testing.T) {
		got := resolveHealthcheckURL(filepath.Join(t.TempDir(), "missing.yaml"), "")
		want := "http://127.0.0.1:8003/healthz"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestRunHealthcheck(t *testing.T) {
	t.Run("returns nil on 200 OK", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}))
		defer srv.Close()

		if err := runHealthcheck(srv.URL); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("returns error on 500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		if err := runHealthcheck(srv.URL); err == nil {
			t.Fatal("expected error on 500 response, got nil")
		}
	})
}
