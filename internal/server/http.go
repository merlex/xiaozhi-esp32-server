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
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/devmedia"
	"github.com/merlex/xiaozhi-esp32-server/internal/notify"
	"github.com/merlex/xiaozhi-esp32-server/internal/ota"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
	"github.com/merlex/xiaozhi-esp32-server/internal/vision"
)

// HTTP serves the OTA endpoint, notify audio clips, healthz and the admin UI/API.
type HTTP struct {
	prov        *xruntime.Provider
	logger      *slog.Logger
	admin       *admin.Handler
	notifyStore *notify.Store
	devmedia    *devmedia.Store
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

func NewHTTP(prov *xruntime.Provider, adminH *admin.Handler, notifyStore *notify.Store, devmediaStore *devmedia.Store, logger *slog.Logger) *HTTP {
	if logger == nil {
		logger = slog.Default()
	}
	return &HTTP{prov: prov, logger: logger, admin: adminH, notifyStore: notifyStore, devmedia: devmediaStore}
}

// Handler builds the HTTP mux (exposed for tests).
func (h *HTTP) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/xiaozhi/ota/", h.handleOTA)
	mux.HandleFunc("/xiaozhi/ota/activate", h.handleOTAActivate)
	mux.HandleFunc("/xiaozhi/ota/activate/", h.handleOTAActivate)
	mux.HandleFunc("/xiaozhi/ota/firmware/", h.handleOTAFirmwareDownload)
	mux.HandleFunc("/xiaozhi/ota/assets/", h.handleOTAAssetDownload)
	mux.HandleFunc("/xiaozhi/notify/", h.handleNotifyAudio)
	mux.HandleFunc("/xiaozhi/vision/explain", h.handleVisionExplain)
	mux.HandleFunc("/xiaozhi/device-media/upload/", h.handleDeviceMediaUpload)
	mux.HandleFunc("/xiaozhi/device-media/preview/", h.handleDeviceMediaPreview)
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

func parseUserAgent(ua string) (board, version string) {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return "", ""
	}
	first := strings.Fields(ua)[0]
	if idx := strings.IndexByte(first, '/'); idx > 0 && idx < len(first)-1 {
		return strings.TrimSpace(first[:idx]), strings.TrimSpace(first[idx+1:])
	}
	return "", ""
}

func extractPartitionSizes(parts []protocol.OTAPartition, runningLabel string) (otaSize, assetsSize uint64) {
	var minOTA uint64
	var inactiveOTA uint64
	run := strings.TrimSpace(runningLabel)
	for _, p := range parts {
		lbl := strings.TrimSpace(p.Label)
		sz := uint64(p.Size)
		if sz == 0 {
			continue
		}
		if lbl == "assets" && assetsSize == 0 {
			assetsSize = sz
		}
		if strings.HasPrefix(lbl, "ota_") {
			if minOTA == 0 || sz < minOTA {
				minOTA = sz
			}
			if run != "" && lbl != run {
				if inactiveOTA == 0 || sz < inactiveOTA {
					inactiveOTA = sz
				}
			}
		}
	}
	if inactiveOTA > 0 {
		return inactiveOTA, assetsSize
	}
	return minOTA, assetsSize
}

func otaBaseURL(publicHTTPURL, reqHost string) string {
	if pu := strings.TrimRight(strings.TrimSpace(publicHTTPURL), "/"); pu != "" {
		return pu
	}
	if host, ok := vision.ValidRequestHost(reqHost); ok {
		return "http://" + host
	}
	return ""
}

func remoteIP(remoteAddr string) string {
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return remoteAddr
}

func (h *HTTP) handleOTA(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/xiaozhi/ota/" {
		http.NotFound(w, r)
		return
	}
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
	serial := strings.TrimSpace(r.Header.Get("Serial-Number"))
	actVersion := 1
	if v := strings.TrimSpace(r.Header.Get("Activation-Version")); v == "2" {
		actVersion = 2
	}
	lang := strings.TrimSpace(r.Header.Get("Accept-Language"))
	if lang == "" {
		lang = strings.TrimSpace(req.Language)
	}
	uaBoard, uaVersion := parseUserAgent(r.Header.Get("User-Agent"))

	obsModel := firstHeader(r, "device-model", "device_model", "model")
	if obsModel == "" && req.Board != nil {
		obsModel = strings.TrimSpace(req.Board.Type)
	}
	if obsModel == "" {
		obsModel = strings.TrimSpace(req.Model)
	}
	if obsModel == "" {
		obsModel = uaBoard
	}
	model := obsModel
	if model == "" {
		model = "default"
	}

	obsVersion := firstHeader(r, "device-version", "device_version", "firmware-version", "app-version", "application-version")
	if obsVersion == "" && req.Application != nil {
		obsVersion = strings.TrimSpace(req.Application.Version)
	}
	if obsVersion == "" {
		obsVersion = uaVersion
	}
	version := obsVersion
	if version == "" {
		version = "0.0.0"
	}

	runningPart := ""
	if req.OTA != nil {
		runningPart = strings.TrimSpace(req.OTA.Label)
	}
	elfSHA := ""
	if req.Application != nil {
		elfSHA = strings.TrimSpace(req.Application.ELFSHA256)
	}
	chipModel := strings.TrimSpace(req.ChipModelName)
	otaPartSize, assetsPartSize := extractPartitionSizes(req.PartitionTable, runningPart)
	var hasMCP2026, mcp2026 bool
	if req.Protocol != nil && req.Protocol.Features != nil && req.Protocol.Features.MCP20260728 != nil {
		hasMCP2026 = true
		mcp2026 = *req.Protocol.Features.MCP20260728
	}

	addr := remoteIP(r.RemoteAddr)
	if deps.Devices != nil {
		regDeviceID := deviceID
		if cfg.MQTTUDP.Enabled {
			regDeviceID = strings.ReplaceAll(deviceID, ":", "_")
		}
		deps.Devices.ObserveOTAPatch(regDeviceID, device.OTAPatch{
			Addr:                addr,
			BoardModel:          obsModel,
			FirmwareVersion:     obsVersion,
			Language:            lang,
			ChipModel:           chipModel,
			FlashSize:           req.FlashSize,
			OTAPartitionSize:    otaPartSize,
			AssetsPartitionSize: assetsPartSize,
			RunningPartition:    runningPart,
			ELFSHA256:           elfSHA,
			ActivationVersion:   actVersion,
			SerialNumber:        serial,
			ClientID:            clientID,
			HasMCP20260728:      hasMCP2026,
			MCP20260728:         mcp2026,
		})
	}

	var activation *protocol.OTAActivation
	activated := true
	if deps.OTA != nil && cfg.OTA.Activation.Enabled {
		var err error
		activation, err = deps.OTA.EnsurePending(deviceID, actVersion, serial, lang, cfg.Server.Auth)
		if errors.Is(err, ota.ErrForbidden) {
			if deps.Obs != nil {
				deps.Obs.RecordOTACheck(deviceID, "error", "v2_required", obsModel, obsVersion)
			}
			http.Error(w, "activation v2 required", http.StatusForbidden)
			return
		}
		if err != nil {
			h.logger.Error("ota activation error", "device_id", deviceID, "err", err)
			if deps.Obs != nil {
				deps.Obs.RecordOTACheck(deviceID, "error", "activation_error", obsModel, obsVersion)
			}
			http.Error(w, "activation error", http.StatusInternalServerError)
			return
		}
		if activation != nil {
			activated = false
		}
	}

	fwResp := protocol.OTAFirmware{Version: version, URL: ""}
	if deps.OTA != nil {
		_, hasTarget := deps.OTA.DeviceTargetFor(deviceID)
		if activated || hasTarget {
			base := otaBaseURL(cfg.Server.PublicHTTPURL, r.Host)
			if base == "" {
				h.logger.Warn("ota firmware url unavailable: server.public_http_url is empty and request Host is invalid", "device_id", deviceID)
			}
			sel, err := deps.OTA.SelectFirmware(deviceID, obsModel, chipModel, obsVersion, elfSHA, otaPartSize, func(id string) string {
				if base == "" {
					return ""
				}
				u := base + "/xiaozhi/ota/firmware/" + id + ".bin"
				if len(u) > ota.MaxURLLength {
					h.logger.Warn("ota firmware url exceeds max length", "device_id", deviceID, "url_len", len(u), "max", ota.MaxURLLength)
					return ""
				}
				return u
			})
			if err != nil {
				h.logger.Warn("ota firmware selection failed", "device_id", deviceID, "err", err)
			} else if sel != nil && sel.Entry != nil {
				fwResp.Version = sel.Entry.Version
				fwResp.URL = sel.URL
				if sel.Force {
					fwResp.Force = 1
				}
			}
		}
	}

	resp := protocol.OTAResponse{
		ServerTime: protocol.OTAServerTime{
			Timestamp:      time.Now().UnixMilli(),
			TimezoneOffset: cfg.Server.TimezoneOffset * 60,
		},
		Activation: activation,
		Firmware:   fwResp,
	}

	if activated {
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
	}

	if deps.Obs != nil {
		outcome := "ok"
		errCode := ""
		if !activated {
			errCode = "activation_pending"
		}
		deps.Obs.RecordOTACheck(deviceID, outcome, errCode, obsModel, obsVersion)
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *HTTP) handleOTAActivate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	deps := h.prov.Get()
	cfg := deps.Cfg
	deviceID := strings.TrimSpace(r.Header.Get("Device-Id"))
	if deps.OTA == nil || !cfg.OTA.Activation.Enabled {
		payload := map[string]any{"message": "Device activated"}
		if deviceID != "" {
			payload["device_id"] = deviceID
		}
		writeJSONResponse(w, http.StatusOK, payload)
		return
	}
	serial := strings.TrimSpace(r.Header.Get("Serial-Number"))
	actVersion := 1
	if strings.TrimSpace(r.Header.Get("Activation-Version")) == "2" {
		actVersion = 2
	}

	var req protocol.OTAActivateRequest
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, 16*1024))
		if err != nil {
			if deps.Obs != nil {
				deps.Obs.RecordOTAActivate(deviceID, actVersion, "error", "read_error")
			}
			writeJSONResponse(w, http.StatusBadRequest, map[string]any{"message": "failed to read request body"})
			return
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				if deps.Obs != nil {
					deps.Obs.RecordOTAActivate(deviceID, actVersion, "error", "invalid_json")
				}
				writeJSONResponse(w, http.StatusBadRequest, map[string]any{"message": "invalid json"})
				return
			}
		}
	}

	res := deps.OTA.HandleActivate(ota.ActivateInput{
		ClientIP:          remoteIP(r.RemoteAddr),
		DeviceID:          deviceID,
		ActivationVersion: actVersion,
		SerialNumber:      serial,
		Algorithm:         req.Algorithm,
		PayloadSerial:     req.SerialNumber,
		Challenge:         req.Challenge,
		HMAC:              req.HMAC,
	}, cfg.Server.Auth)

	if deps.Obs != nil {
		outcome := "ok"
		if res.HTTPStatus == http.StatusAccepted {
			outcome = "ok"
		} else if res.HTTPStatus >= 400 {
			outcome = "error"
		}
		errCode := res.ErrCode
		if errCode == "" && res.HTTPStatus == http.StatusAccepted {
			errCode = "pending"
		}
		deps.Obs.RecordOTAActivate(deviceID, actVersion, outcome, errCode)
	}
	payload := map[string]any{"message": res.Message}
	if res.HTTPStatus == http.StatusOK {
		payload["device_id"] = deviceID
	}
	writeJSONResponse(w, res.HTTPStatus, payload)
}

func (h *HTTP) handleOTAFirmwareDownload(w http.ResponseWriter, r *http.Request) {
	h.serveOTABinary(w, r, "/xiaozhi/ota/firmware/", true)
}

func (h *HTTP) handleOTAAssetDownload(w http.ResponseWriter, r *http.Request) {
	h.serveOTABinary(w, r, "/xiaozhi/ota/assets/", false)
}

func (h *HTTP) serveOTABinary(w http.ResponseWriter, r *http.Request, prefix string, isFirmware bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	deps := h.prov.Get()
	if deps.OTA == nil {
		http.NotFound(w, r)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, prefix)
	if name == "" || strings.ContainsAny(name, `/\`) {
		http.NotFound(w, r)
		return
	}
	var (
		f   io.ReadSeekCloser
		mod time.Time
		err error
	)
	if isFirmware {
		file, fi, openErr := deps.OTA.OpenFirmwareFile(name)
		err = openErr
		if file != nil {
			f = file
			mod = fi.ModTime()
		}
	} else {
		file, fi, openErr := deps.OTA.OpenAssetFile(name)
		err = openErr
		if file != nil {
			f = file
			mod = fi.ModTime()
		}
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, name, mod, f)
}

func writeJSONResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *HTTP) handleVisionExplain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]any{"success": false, "error": "method not allowed"})
		return
	}
	deps := h.prov.Get()
	svc := deps.Vision
	if svc == nil || !svc.LocalEnabled() {
		writeJSONResponse(w, http.StatusNotFound, map[string]any{"success": false, "error": "vision is not enabled"})
		return
	}
	start := time.Now()
	deviceID := strings.TrimSpace(r.Header.Get("Device-Id"))
	record := func(outcome, code string, imageBytes int) {
		if deps.Obs != nil {
			deps.Obs.RecordVisionExplain(deviceID, outcome, code, imageBytes, time.Since(start))
		}
	}
	if !svc.TryAcquire() {
		record("error", "busy", 0)
		writeJSONResponse(w, http.StatusTooManyRequests, map[string]any{"success": false, "error": "too many concurrent vision requests"})
		return
	}
	defer svc.Release()

	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	token := ""
	if len(authz) > len("Bearer ") && strings.EqualFold(authz[:len("Bearer ")], "Bearer ") {
		token = strings.TrimSpace(authz[len("Bearer "):])
	}
	if deviceID == "" || token == "" || !svc.VerifyToken(deviceID, token) {
		record("error", "unauthorized", 0)
		writeJSONResponse(w, http.StatusUnauthorized, map[string]any{"success": false, "error": "unauthorized"})
		return
	}

	maxBytes := svc.MaxImageBytes()
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+64*1024)
	question, image, contentType, status, code, errMsg := readVisionMultipart(r, maxBytes)
	if status != 0 {
		record("error", code, len(image))
		writeJSONResponse(w, status, map[string]any{"success": false, "error": errMsg})
		return
	}
	text, err := svc.Explain(r.Context(), deviceID, question, image, contentType)
	if err != nil {
		switch {
		case errors.Is(err, vision.ErrUpstreamTimeout):
			record("timeout", "upstream_timeout", len(image))
			writeJSONResponse(w, http.StatusGatewayTimeout, map[string]any{"success": false, "error": "vision provider timed out"})
		case errors.Is(err, vision.ErrBusy):
			record("error", "busy", len(image))
			writeJSONResponse(w, http.StatusTooManyRequests, map[string]any{"success": false, "error": "too many concurrent vision requests"})
		default:
			record("error", "upstream_error", len(image))
			writeJSONResponse(w, http.StatusBadGateway, map[string]any{"success": false, "error": "vision provider failed"})
		}
		return
	}
	record("ok", "", len(image))
	writeJSONResponse(w, http.StatusOK, map[string]any{"success": true, "text": text})
}

const maxVisionQuestionBytes = 4096

func readVisionMultipart(r *http.Request, maxImageBytes int64) (question string, image []byte, contentType string, status int, code, errMsg string) {
	fail := func(st int, c, msg string) (string, []byte, string, int, string, string) {
		return "", nil, "", st, c, msg
	}
	mr, err := r.MultipartReader()
	if err != nil {
		return fail(http.StatusBadRequest, "invalid_multipart", "invalid multipart form")
	}
	haveFile := false
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				return fail(http.StatusRequestEntityTooLarge, "too_large", "image too large")
			}
			return fail(http.StatusBadRequest, "invalid_multipart", "invalid multipart form")
		}
		name := part.FormName()
		switch name {
		case "question":
			b, err := io.ReadAll(io.LimitReader(part, maxVisionQuestionBytes+1))
			_ = part.Close()
			if err != nil {
				var mbe *http.MaxBytesError
				if errors.As(err, &mbe) {
					return fail(http.StatusRequestEntityTooLarge, "too_large", "image too large")
				}
				return fail(http.StatusBadRequest, "invalid_multipart", "invalid multipart form")
			}
			if len(b) > maxVisionQuestionBytes {
				return fail(http.StatusBadRequest, "invalid_question", "question too long")
			}
			question = string(b)
		case "file":
			if haveFile {
				_ = part.Close()
				return fail(http.StatusBadRequest, "invalid_multipart", "duplicate file field")
			}
			haveFile = true
			data, err := io.ReadAll(io.LimitReader(part, maxImageBytes+1))
			_ = part.Close()
			if err != nil {
				var mbe *http.MaxBytesError
				if errors.As(err, &mbe) {
					return fail(http.StatusRequestEntityTooLarge, "too_large", "image too large")
				}
				return fail(http.StatusBadRequest, "invalid_multipart", "invalid multipart form")
			}
			if int64(len(data)) > maxImageBytes {
				return fail(http.StatusRequestEntityTooLarge, "too_large", "image too large")
			}
			image = data
		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 4096))
			_ = part.Close()
		}
	}
	if !haveFile || len(image) == 0 {
		return fail(http.StatusBadRequest, "empty_image", "image file is required")
	}
	ct, ok := vision.DetectLocalImageContentType(image)
	if !ok {
		return fail(http.StatusBadRequest, "invalid_image", "unsupported image format")
	}
	return question, image, ct, 0, "", ""
}

func (h *HTTP) handleDeviceMediaUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	store := h.devmedia
	if store == nil {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/xiaozhi/device-media/upload/")
	if !strings.HasSuffix(rest, ".jpg") {
		http.NotFound(w, r)
		return
	}
	token := strings.TrimSuffix(rest, ".jpg")
	if !devmedia.IsValidToken(token) || !store.HasUploadSlot(token) {
		http.NotFound(w, r)
		return
	}
	lim := store.Limits()
	r.Body = http.MaxBytesReader(w, r.Body, lim.MaxUploadBytes+64*1024)
	mr, err := r.MultipartReader()
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid multipart form", http.StatusBadRequest)
		return
	}
	var image []byte
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "invalid multipart form", http.StatusBadRequest)
			return
		}
		if part.FormName() == "file" {
			data, err := io.ReadAll(io.LimitReader(part, lim.MaxUploadBytes+1))
			_ = part.Close()
			if err != nil {
				var mbe *http.MaxBytesError
				if errors.As(err, &mbe) {
					http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
					return
				}
				http.Error(w, "invalid multipart form", http.StatusBadRequest)
				return
			}
			if int64(len(data)) > lim.MaxUploadBytes {
				http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
				return
			}
			image = data
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(part, 4096))
		_ = part.Close()
	}
	if len(image) == 0 {
		http.Error(w, "file field is required", http.StatusBadRequest)
		return
	}
	ct, _, ok := devmedia.DetectImage(image)
	if !ok || ct != "image/jpeg" {
		http.Error(w, "invalid jpeg image", http.StatusBadRequest)
		return
	}
	if !store.PutUpload(token, image) {
		http.NotFound(w, r)
		return
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *HTTP) handleDeviceMediaPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	store := h.devmedia
	if store == nil {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/xiaozhi/device-media/preview/")
	dot := strings.LastIndexByte(rest, '.')
	if dot <= 0 {
		http.NotFound(w, r)
		return
	}
	token, ext := rest[:dot], strings.ToLower(rest[dot+1:])
	switch ext {
	case "jpg", "jpeg", "png", "gif", "bmp", "webp":
	default:
		http.NotFound(w, r)
		return
	}
	if !devmedia.IsValidToken(token) {
		http.NotFound(w, r)
		return
	}
	data, ct, ok := store.GetPreview(token)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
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
