package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/merlex/xiaozhi-esp32-server/internal/auth"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
	"github.com/merlex/xiaozhi-esp32-server/internal/session"
)

// WS serves the /xiaozhi/v1/ WebSocket endpoint.
type WS struct {
	prov   *xruntime.Provider
	logger *slog.Logger
	srv    *http.Server
	ln     net.Listener

	mu    sync.Mutex
	conns map[*websocket.Conn]struct{}
}

func NewWS(prov *xruntime.Provider, logger *slog.Logger) *WS {
	if logger == nil {
		logger = slog.Default()
	}
	return &WS{prov: prov, logger: logger, conns: map[*websocket.Conn]struct{}{}}
}

func (w *WS) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/xiaozhi/v1/", w.handleWS)
	mux.HandleFunc("/", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = rw.Write([]byte("xiaozhi-go websocket server\n"))
	})
	return mux
}

func (w *WS) Start() error {
	cfg := w.prov.Get().Cfg
	ln, err := net.Listen("tcp", cfg.Server.WSListen)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.ln = ln
	w.srv = &http.Server{Handler: w.Handler(), ReadHeaderTimeout: 10 * time.Second}
	srv := w.srv
	w.mu.Unlock()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			w.logger.Error("ws server error", "err", err)
		}
	}()
	w.logger.Info("websocket server started", "addr", ln.Addr().String())
	return nil
}

func (w *WS) Addr() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ln == nil {
		return ""
	}
	return w.ln.Addr().String()
}

func (w *WS) Shutdown(ctx context.Context) error {
	w.mu.Lock()
	for c := range w.conns {
		c.CloseNow()
	}
	srv := w.srv
	w.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}

func headerOrQuery(r *http.Request, name string) string {
	if v := strings.TrimSpace(r.Header.Get(name)); v != "" {
		return v
	}
	return strings.TrimSpace(r.URL.Query().Get(name))
}

func (w *WS) handleWS(rw http.ResponseWriter, r *http.Request) {
	deps, releaseDeps := w.prov.Acquire()
	released := false
	defer func() {
		if !released {
			releaseDeps()
		}
	}()
	cfg := deps.Cfg
	deviceID := headerOrQuery(r, "device-id")
	clientID := headerOrQuery(r, "client-id")
	if deviceID == "" {
		http.Error(rw, "missing device-id", http.StatusBadRequest)
		return
	}
	if cfg.Server.Auth.Enabled {
		acfg := cfg.Server.Auth
		whitelisted := len(acfg.AllowedDevices) > 0 && acfg.HasAllowedDevice(deviceID)
		if !whitelisted {
			token := headerOrQuery(r, "authorization")
			token = strings.TrimSpace(strings.TrimPrefix(token, "Bearer "))
			mgr := auth.NewManager(acfg.Secret, time.Duration(acfg.ExpireSeconds)*time.Second)
			if !mgr.VerifyToken(token, clientID, deviceID) {
				http.Error(rw, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
	}

	conn, err := websocket.Accept(rw, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		w.logger.Debug("ws accept failed", "err", err)
		return
	}
	conn.SetReadLimit(128 * 1024)
	w.mu.Lock()
	w.conns[conn] = struct{}{}
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		delete(w.conns, conn)
		w.mu.Unlock()
	}()

	out := &wsOutput{conn: conn}
	sid := randomID()
	opts := session.Options{
		SessionID:      sid,
		DeviceID:       deviceID,
		ClientAddr:     r.RemoteAddr,
		ConfigRevision: deps.Revision,
		Cfg:            cfg,
		Output:         out,
		Hello: session.TransportHello{
			Transport:      "websocket",
			AllowedFormats: []string{"opus", "pcm"},
		},
		ASR:      deps.ASR,
		LLM:      deps.LLM,
		TTS:      deps.TTS,
		Tools:    deps.Tools,
		History:  deps.History,
		Devices:  deps.Devices,
		Registry: deps.Sessions,
		Metrics:  deps.Metrics,
		Obs:      deps.Obs,
		Logger:   w.logger,
		OnClose:  func(string) { releaseDeps() },
	}
	sess := session.New(opts)
	released = true
	deps.Sessions.AddWithRevision(sid, deviceID, "websocket", deps.Revision)
	deps.Devices.TouchSession(deviceID, r.RemoteAddr, "websocket", deps.Revision)

	ctx, cancel := context.WithCancel(context.Background())
	deps.Sessions.SetCloser(sid, func() {
		cancel()
		_ = out.Close()
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		sess.Run(ctx)
	}()

	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		switch typ {
		case websocket.MessageText:
			sess.EnqueueJSON(data)
		case websocket.MessageBinary:
			sess.EnqueueAudio(data)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	_ = conn.CloseNow()
}

type wsOutput struct {
	conn   *websocket.Conn
	wmu    sync.Mutex
	closed atomic.Bool
}

func (o *wsOutput) SendJSON(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	o.wmu.Lock()
	defer o.wmu.Unlock()
	return o.conn.Write(ctx, websocket.MessageText, b)
}

func (o *wsOutput) SendWire(ctx context.Context, data []byte) error {
	o.wmu.Lock()
	defer o.wmu.Unlock()
	return o.conn.Write(ctx, websocket.MessageBinary, data)
}

func (o *wsOutput) Close() error {
	if !o.closed.CompareAndSwap(false, true) {
		return nil
	}
	return o.conn.CloseNow()
}

func (o *wsOutput) Transport() string { return "websocket" }
