// Package admin provides the lightweight built-in admin UI and JSON API.
package admin

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

// Backend is implemented by the application.
type Backend interface {
	Status() map[string]any
	Devices() any
	Sessions() any
	MaskedConfig() any
	TestProviders(ctx context.Context) map[string]any
	Reload() error
}

// Handler serves /admin/ and /admin/api/*.
type Handler struct {
	token   string
	backend Backend
	logger  *slog.Logger

	rlMu  sync.Mutex
	fails map[string][]time.Time
}

func New(token string, b Backend, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{token: token, backend: b, logger: logger, fails: map[string][]time.Time{}}
}

// Register mounts admin routes on mux. The caller must only call it when the admin is enabled.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("/admin/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(indexHTML)
	})
	mux.HandleFunc("/admin/api/", h.handleAPI)
}

func (h *Handler) handleAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !h.authorized(r) {
		h.recordFailure(r)
		if h.tooManyFailures(r) {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many attempts"})
			return
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	switch r.URL.Path {
	case "/admin/api/status":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, h.backend.Status())
	case "/admin/api/devices":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, h.backend.Devices())
	case "/admin/api/sessions":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, h.backend.Sessions())
	case "/admin/api/config":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, h.backend.MaskedConfig())
	case "/admin/api/providers/test":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		writeJSON(w, http.StatusOK, h.backend.TestProviders(ctx))
	case "/admin/api/reload":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		if err := h.backend.Reload(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

func (h *Handler) authorized(r *http.Request) bool {
	authz := r.Header.Get("Authorization")
	if !strings.HasPrefix(authz, "Bearer ") {
		return false
	}
	got := strings.TrimPrefix(authz, "Bearer ")
	return subtle.ConstantTimeCompare([]byte(got), []byte(h.token)) == 1
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (h *Handler) recordFailure(r *http.Request) {
	ip := clientIP(r)
	now := time.Now()
	h.rlMu.Lock()
	defer h.rlMu.Unlock()
	list := h.fails[ip]
	cut := now.Add(-time.Minute)
	kept := list[:0]
	for _, t := range list {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	h.fails[ip] = append(kept, now)
}

func (h *Handler) tooManyFailures(r *http.Request) bool {
	ip := clientIP(r)
	h.rlMu.Lock()
	defer h.rlMu.Unlock()
	return len(h.fails[ip]) > 10
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
