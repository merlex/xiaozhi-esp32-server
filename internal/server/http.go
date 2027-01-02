package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/admin"
	"github.com/merlex/xiaozhi-esp32-server/internal/auth"
	"github.com/merlex/xiaozhi-esp32-server/internal/notify"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
)

// HTTP serves the OTA endpoint, notify audio clips, healthz and the admin UI/API.
type HTTP struct {
	prov        *xruntime.Provider
	logger      *slog.Logger
	admin       *admin.Handler
	notifyStore *notify.Store
	srv         *http.Server
	ln          net.Listener
	mu          sync.Mutex

	connMu sync.Mutex
	conns  map[net.Conn]connInfo
}

type connInfo struct {
	state http.ConnState
	since time.Time
}

func NewHTTP(prov *xruntime.Provider, adminH *admin.Handler, notifyStore *notify.Store, logger *slog.Logger) *HTTP {
	if logger == nil {
		logger = slog.Default()
	}
	return &HTTP{prov: prov, logger: logger, admin: adminH, notifyStore: notifyStore}
}

// Handler builds the HTTP mux (exposed for tests).
func (h *HTTP) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/xiaozhi/ota/", h.handleOTA)
	mux.HandleFunc("/xiaozhi/notify/", h.handleNotifyAudio)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/admin") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("xiaozhi-go server\n"))
	})
	if h.admin != nil {
		h.admin.Register(mux)
	}
	return mux
}

func (h *HTTP) Start() error {
	cfg := h.prov.Get().Cfg
	ln, err := net.Listen("tcp", cfg.Server.HTTPListen)
	if err != nil {
		return err
	}
	h.connMu.Lock()
	h.conns = map[net.Conn]connInfo{}
	h.connMu.Unlock()
	srv := &http.Server{Handler: h.Handler(), ReadHeaderTimeout: 10 * time.Second}
	srv.ConnState = func(c net.Conn, st http.ConnState) {
		h.connMu.Lock()
		if st == http.StateClosed || st == http.StateHijacked {
			delete(h.conns, c)
		} else {
			h.conns[c] = connInfo{state: st, since: time.Now()}
		}
		h.connMu.Unlock()
	}
	h.mu.Lock()
	h.ln = ln
	h.srv = srv
	h.mu.Unlock()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			h.logger.Error("http server error", "err", err)
		}
	}()
	h.logger.Info("http server started", "addr", ln.Addr().String())
	return nil
}

func (h *HTTP) Addr() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ln == nil {
		return ""
	}
	return h.ln.Addr().String()
}

// Shutdown gracefully stops the server. Accepted connections that never send a
// request (StateNew, e.g. preconnects) are closed after a short grace period so
// they cannot block shutdown until the context deadline.
func (h *HTTP) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	srv := h.srv
	h.mu.Unlock()
	if srv == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- srv.Shutdown(ctx) }()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ticker.C:
			now := time.Now()
			var stale []net.Conn
			h.connMu.Lock()
			for c, info := range h.conns {
				if info.state == http.StateNew && now.Sub(info.since) > 200*time.Millisecond {
					stale = append(stale, c)
				}
			}
			h.connMu.Unlock()
			for _, c := range stale {
				_ = c.Close()
			}
		}
	}
}

func (h *HTTP) handleNotifyAudio(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.notifyStore == nil {
		http.NotFound(w, r)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/xiaozhi/notify/")
	if !strings.HasSuffix(name, ".ogg") {
		http.NotFound(w, r)
		return
	}
	token := strings.TrimSuffix(name, ".ogg")
	if !notify.IsValidToken(token) {
		http.NotFound(w, r)
		return
	}
	data, ok := h.notifyStore.Get(token)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "audio/ogg")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}

func (h *HTTP) handleOTA(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	deps := h.prov.Get()
	cfg := deps.Cfg
	body, _ := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	var req protocol.OTARequest
	_ = json.Unmarshal(body, &req)

	deviceID := strings.TrimSpace(r.Header.Get("device-id"))
	if deviceID == "" {
		http.Error(w, "missing device-id header", http.StatusBadRequest)
		return
	}
	clientID := strings.TrimSpace(r.Header.Get("client-id"))
	if clientID == "" {
		clientID = deviceID
	}
	obsModel := firstHeader(r, "device-model", "device_model", "model")
	if obsModel == "" && req.Board != nil {
		obsModel = strings.TrimSpace(req.Board.Type)
	}
	if obsModel == "" {
		obsModel = strings.TrimSpace(req.Model)
	}
	model := obsModel
	if model == "" {
		model = "default"
	}
	obsVersion := firstHeader(r, "device-version", "device_version", "firmware-version", "app-version", "application-version")
	if obsVersion == "" && req.Application != nil {
		obsVersion = strings.TrimSpace(req.Application.Version)
	}
	version := obsVersion
	if version == "" {
		version = "0.0.0"
	}
	if deps.Devices != nil {
		regDeviceID := deviceID
		if cfg.MQTTUDP.Enabled {
			regDeviceID = strings.ReplaceAll(deviceID, ":", "_")
		}
		addr := r.RemoteAddr
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			addr = host
		}
		deps.Devices.ObserveOTA(regDeviceID, addr, obsModel, obsVersion)
	}

	resp := protocol.OTAResponse{
		ServerTime: protocol.OTAServerTime{
			Timestamp:      time.Now().UnixMilli(),
			TimezoneOffset: cfg.Server.TimezoneOffset * 60,
		},
		Firmware: protocol.OTAFirmware{Version: version, URL: ""},
	}

	if cfg.MQTTUDP.Enabled {
		macSafe := strings.ReplaceAll(deviceID, ":", "_")
		modelSafe := strings.ReplaceAll(strings.ReplaceAll(model, " ", "_"), ":", "_")
		mqttClientID := "GID_" + modelSafe + "@@@" + macSafe + "@@@" + macSafe
		userJSON, _ := json.Marshal(map[string]string{"ip": "unknown"})
		username := base64.StdEncoding.EncodeToString(userJSON)
		password := ""
		if cfg.MQTTUDP.SignatureKey != "" {
			password = auth.SignMQTTPassword(cfg.MQTTUDP.SignatureKey, mqttClientID, username)
		}
		resp.MQTT = &protocol.OTAMQTT{
			Endpoint:       net.JoinHostPort(cfg.MQTTUDP.MQTTExternalHost, strconv.Itoa(cfg.MQTTUDP.MQTTExternalPort)),
			ClientID:       mqttClientID,
			Username:       username,
			Password:       password,
			PublishTopic:   "device-server",
			SubscribeTopic: "devices/p2p/" + macSafe,
		}
	} else {
		wsURL := cfg.Server.PublicWSURL
		if wsURL == "" {
			host, _, err := net.SplitHostPort(r.Host)
			if err != nil || host == "" {
				host = r.Host
			}
			wsPort := cfg.Server.WSListen
			if _, p, err := net.SplitHostPort(cfg.Server.WSListen); err == nil {
				wsPort = p
			}
			wsURL = "ws://" + net.JoinHostPort(host, wsPort) + "/xiaozhi/v1/"
		}
		token := ""
		acfg := cfg.Server.Auth
		if acfg.Enabled {
			if len(acfg.AllowedDevices) == 0 || !acfg.HasAllowedDevice(deviceID) {
				mgr := auth.NewManager(acfg.Secret, time.Duration(acfg.ExpireSeconds)*time.Second)
				token = mgr.GenerateToken(clientID, deviceID)
			}
		}
		wsVer := cfg.Server.WSProtocolVersion
		if !protocol.ValidWSVersion(wsVer) {
			wsVer = protocol.WSHelloVersion
		}
		resp.Websocket = &protocol.OTAWebsocket{URL: wsURL, Token: token, Version: wsVer}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}

func firstHeader(r *http.Request, names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(r.Header.Get(n)); v != "" {
			return v
		}
	}
	return ""
}

func randomID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
