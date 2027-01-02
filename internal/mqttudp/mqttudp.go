// Package mqttudp implements the embedded MQTT+UDP transport (xiaozhi-mqtt-gateway protocol).
package mqttudp

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"

	"github.com/merlex/xiaozhi-esp32-server/internal/auth"
	"github.com/merlex/xiaozhi-esp32-server/internal/mqttbroker"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	"github.com/merlex/xiaozhi-esp32-server/internal/session"
)

const publishTopic = "device-server"

// Service runs the embedded MQTT broker and UDP audio server.
type Service struct {
	prov   *xruntime.Provider
	logger *slog.Logger

	broker  *mqttbroker.Server
	udpConn *net.UDPConn

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	entries  map[uint32]*entry
	byClient map[string]*entry
}

// New creates the service.
func New(prov *xruntime.Provider, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{prov: prov, logger: logger, entries: map[uint32]*entry{}, byClient: map[string]*entry{}}
}

// Start binds MQTT and UDP listeners and starts serving.
func (s *Service) Start(ctx context.Context) error {
	cfg := s.prov.Get().Cfg.MQTTUDP
	broker, err := mqttbroker.Listen(cfg.MQTTListen, publishTopic, mqttbroker.Hooks{
		Authenticate: s.authenticate,
		OnConnect:    s.onConnect,
		OnSubscribe:  s.onSubscribe,
		OnPublish:    s.onPublish,
		OnDisconnect: s.onDisconnect,
	})
	if err != nil {
		return fmt.Errorf("mqtt listen %s: %w", cfg.MQTTListen, err)
	}
	udpAddr, err := net.ResolveUDPAddr("udp", cfg.UDPListen)
	if err != nil {
		_ = broker.Close()
		return fmt.Errorf("resolve udp listen %s: %w", cfg.UDPListen, err)
	}
	udpConn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		_ = broker.Close()
		return fmt.Errorf("udp listen %s: %w", cfg.UDPListen, err)
	}
	s.broker = broker
	s.udpConn = udpConn
	s.ctx, s.cancel = context.WithCancel(ctx)

	s.wg.Add(3)
	go func() { defer s.wg.Done(); _ = s.broker.Serve() }()
	go func() { defer s.wg.Done(); s.udpLoop() }()
	go func() { defer s.wg.Done(); s.timeoutLoop() }()
	s.logger.Info("mqtt+udp transport started", "mqtt", cfg.MQTTListen, "udp", cfg.UDPListen)
	return nil
}

// Close stops the service and all sessions.
func (s *Service) Close() {
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Lock()
	list := make([]*entry, 0, len(s.entries))
	for _, e := range s.entries {
		list = append(list, e)
	}
	s.mu.Unlock()
	for _, e := range list {
		e.close("shutdown")
	}
	if s.broker != nil {
		_ = s.broker.Close()
	}
	if s.udpConn != nil {
		_ = s.udpConn.Close()
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

func (s *Service) authenticate(clientID, username, password, remoteAddr string) (mqttbroker.AuthInfo, error) {
	cfg := s.prov.Get().Cfg.MQTTUDP
	parts := strings.Split(clientID, "@@@")
	if len(parts) != 3 {
		return mqttbroker.AuthInfo{}, errors.New("client_id must have 3 parts separated by @@@")
	}
	for _, p := range parts {
		if p == "" {
			return mqttbroker.AuthInfo{}, errors.New("client_id parts must be non-empty")
		}
	}
	decoded, err := base64.StdEncoding.DecodeString(username)
	if err != nil {
		return mqttbroker.AuthInfo{}, errors.New("username is not valid base64")
	}
	var obj map[string]any
	if err := json.Unmarshal(decoded, &obj); err != nil || obj == nil {
		return mqttbroker.AuthInfo{}, errors.New("username is not a base64 JSON object")
	}
	if cfg.SignatureKey != "" {
		if !auth.VerifyMQTTPassword(cfg.SignatureKey, clientID, username, password) {
			return mqttbroker.AuthInfo{}, errors.New("mqtt password signature mismatch")
		}
	}
	macSafe := parts[1]
	return mqttbroker.AuthInfo{MacSafe: macSafe, DeviceID: macSafe}, nil
}

func (s *Service) onConnect(c *mqttbroker.Client) {
	s.logger.Info("mqtt client connected", "client_id", c.ClientID(), "device_id", c.DeviceID(), "remote", c.RemoteAddr())
	if deps := s.prov.Get(); deps != nil && deps.Devices != nil {
		deps.Devices.ObserveMQTTOnline(c.DeviceID(), c.RemoteAddr())
	}
}

func (s *Service) onSubscribe(c *mqttbroker.Client, topic string) {
	if topic != "devices/p2p/"+c.MacSafe() {
		return
	}
	if deps := s.prov.Get(); deps != nil && deps.Devices != nil {
		deps.Devices.ObserveMQTTOnline(c.DeviceID(), c.RemoteAddr())
	}
}

// HasSubscribedClient reports whether macSafe has at least one MQTT client subscribed to its P2P topic.
func (s *Service) HasSubscribedClient(macSafe string) bool {
	return s.pickSubscribedClient(macSafe) != nil
}

// ConnectedMacSafes returns the set of mac_safe device IDs with active P2P MQTT subscriptions.
func (s *Service) ConnectedMacSafes() map[string]bool {
	if s == nil || s.broker == nil {
		return nil
	}
	return s.broker.ConnectedMacSafes()
}

func (s *Service) pickSubscribedClient(macSafe string) *mqttbroker.Client {
	if s == nil || s.broker == nil {
		return nil
	}
	macSafe = strings.ReplaceAll(strings.TrimSpace(macSafe), ":", "_")
	if macSafe == "" {
		return nil
	}
	clients := s.broker.ClientsByMacSafe(macSafe)
	var chosen *mqttbroker.Client
	chosenActive := false
	for _, c := range clients {
		if !c.IsSubscribed("devices/p2p/" + c.MacSafe()) {
			continue
		}
		s.mu.Lock()
		e := s.byClient[c.ClientID()]
		active := e != nil && e.client == c
		s.mu.Unlock()
		if chosen == nil || (active && !chosenActive) || (active == chosenActive && c.SubSeq() > chosen.SubSeq()) {
			chosen = c
			chosenActive = active
		}
	}
	return chosen
}

// PublishToDevice publishes payload once to the chosen subscribed MQTT client for macSafe.
// It prefers the owner of an active UDP session, otherwise the most recently subscribed client.
func (s *Service) PublishToDevice(macSafe string, payload []byte) (bool, error) {
	c := s.pickSubscribedClient(macSafe)
	if c == nil {
		return false, nil
	}
	topic := "devices/p2p/" + c.MacSafe()
	if err := c.Publish(topic, payload); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) onDisconnect(c *mqttbroker.Client) {
	s.mu.Lock()
	e := s.byClient[c.ClientID()]
	s.mu.Unlock()
	if e != nil && e.client == c {
		e.close("mqtt disconnect")
	}
}

func (s *Service) onPublish(c *mqttbroker.Client, _ string, payload []byte) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(payload, &head); err != nil {
		s.logger.Debug("mqtt payload is not json", "client_id", c.ClientID(), "err", err)
		return
	}
	if head.Type == "hello" {
		s.handleHello(c, payload)
		return
	}
	s.mu.Lock()
	e := s.byClient[c.ClientID()]
	s.mu.Unlock()
	if e == nil {
		s.logger.Debug("mqtt message without session", "client_id", c.ClientID(), "type", head.Type)
		return
	}
	e.session.EnqueueJSON(payload)
}

func (s *Service) handleHello(c *mqttbroker.Client, raw []byte) {
	deps, releaseDeps := s.prov.Acquire()
	released := false
	defer func() {
		if !released {
			releaseDeps()
		}
	}()
	ucfg := deps.Cfg.MQTTUDP
	replyTopic := "devices/p2p/" + c.MacSafe()
	sendErr := func(msg string) {
		b, _ := json.Marshal(protocol.ErrorMessage{Type: "error", Message: msg})
		_ = c.Publish(replyTopic, b)
	}
	h, err := protocol.ParseHello(raw)
	if err != nil {
		sendErr("invalid hello")
		_ = c.Close()
		return
	}
	if h.Version != protocol.MQTTHelloVersion {
		s.logger.Debug("mqtt hello with unsupported version", "client_id", c.ClientID(), "version", h.Version)
		_ = c.Close()
		return
	}
	feats, err := protocol.ParseMQTTFeatures(h.Features)
	if err != nil {
		sendErr("invalid features: " + err.Error())
		_ = c.Close()
		return
	}
	format := "opus"
	if h.AudioParams != nil && strings.TrimSpace(h.AudioParams.Format) != "" {
		format = strings.ToLower(strings.TrimSpace(h.AudioParams.Format))
	}
	if format != "opus" {
		sendErr("unsupported audio format")
		_ = c.Close()
		return
	}

	// Supersede any existing session of this client.
	if old := s.entryByClient(c.ClientID()); old != nil {
		old.close("superseded")
	}

	connID, key, err := s.allocConnection(c)
	if err != nil {
		s.logger.Error("allocate udp connection", "err", err)
		_ = c.Close()
		return
	}
	probe := ucfg.UDPProbe.Enabled && feats.UDPProbe
	e := &entry{
		svc: s, connectionID: connID, key: key, probe: probe,
		client: c, macSafe: c.MacSafe(), lastActivity: time.Now(),
	}

	sid := randomID()
	udpInfo := &protocol.UDPInfo{
		Server:     ucfg.UDPExternalHost,
		Port:       ucfg.UDPExternalPort,
		Encryption: "aes-128-ctr",
		Key:        hex.EncodeToString(key),
		Nonce:      protocol.NonceHex(connID),
	}
	opts := session.Options{
		SessionID:      sid,
		DeviceID:       c.DeviceID(),
		ClientAddr:     c.RemoteAddr(),
		ConfigRevision: deps.Revision,
		Cfg:            deps.Cfg,
		Output:         &udpOutput{e: e},
		Hello: session.TransportHello{
			Transport:      "udp",
			UDP:            udpInfo,
			Probe:          probe,
			AllowedFormats: []string{"opus"},
		},
		ASR:      deps.ASR,
		LLM:      deps.LLM,
		TTS:      deps.TTS,
		Tools:    deps.Tools,
		Glyphs:   deps.Glyphs,
		History:  deps.History,
		Devices:  deps.Devices,
		Registry: deps.Sessions,
		Metrics:  deps.Metrics,
		Obs:      deps.Obs,
		Logger:   s.logger,
		OnClose:  func(string) { releaseDeps() },
	}
	sess := session.New(opts)
	released = true
	e.session = sess
	// Register only after e.session is set: the UDP reader looks entries up by connectionId.
	s.mu.Lock()
	s.entries[connID] = e
	s.byClient[c.ClientID()] = e
	s.mu.Unlock()
	deps.Sessions.AddWithRevision(sid, c.DeviceID(), "udp", deps.Revision)
	deps.Devices.TouchSession(c.DeviceID(), c.RemoteAddr(), "udp", deps.Revision)

	ctx, cancel := context.WithCancel(s.ctx)
	e.cancel = cancel
	deps.Sessions.SetCloser(sid, cancel)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		sess.Run(ctx)
	}()
	sess.EnqueueJSON(raw)
}

func (s *Service) entryByClient(clientID string) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byClient[clientID]
}

func (s *Service) entryByConn(id uint32) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[id]
}

func (s *Service) allocConnection(c *mqttbroker.Client) (uint32, []byte, error) {
	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		return 0, nil, err
	}
	var b [4]byte
	for i := 0; i < 32; i++ {
		if _, err := rand.Read(b[:]); err != nil {
			return 0, nil, err
		}
		id := binary.BigEndian.Uint32(b[:])
		if id == 0 {
			continue
		}
		s.mu.Lock()
		_, exists := s.entries[id]
		s.mu.Unlock()
		if !exists {
			return id, key, nil
		}
	}
	return 0, nil, errors.New("could not allocate connection id")
}

func randomID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func aesCTR(key, iv, payload []byte) []byte {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil
	}
	out := make([]byte, len(payload))
	cipher.NewCTR(block, iv).XORKeyStream(out, payload)
	return out
}

type entry struct {
	svc          *Service
	connectionID uint32
	key          []byte
	probe        bool
	client       *mqttbroker.Client
	session      *session.Session
	cancel       context.CancelFunc
	macSafe      string

	mu           sync.Mutex
	remote       *net.UDPAddr
	lastSeq      uint32
	hasSeq       bool
	lastActivity time.Time
	localSeq     atomic.Uint32
	closeOnce    sync.Once
}

func (e *entry) close(reason string) {
	e.closeOnce.Do(func() {
		if e.cancel != nil {
			e.cancel()
		}
		e.svc.mu.Lock()
		delete(e.svc.entries, e.connectionID)
		if cur := e.svc.byClient[e.client.ClientID()]; cur == e {
			delete(e.svc.byClient, e.client.ClientID())
		}
		e.svc.mu.Unlock()
		_ = e.client.Close()
		e.svc.logger.Debug("mqttudp session closed", "reason", reason, "client_id", e.client.ClientID())
	})
}

func (e *entry) sendAudio(payload []byte, timestamp uint32) {
	if len(payload) == 0 || len(payload) > 0xffff {
		return
	}
	e.mu.Lock()
	var remote *net.UDPAddr
	if e.remote != nil {
		cp := *e.remote
		remote = &cp
	}
	if remote != nil {
		// Keep udp_timeout alive during long outbound audio streams (e.g. online radio).
		e.lastActivity = time.Now()
	}
	e.mu.Unlock()
	if remote == nil {
		return
	}
	seq := e.localSeq.Add(1)
	hdr := protocol.UDPHeader{
		Type:         protocol.UDPTypeAudio,
		PayloadLen:   uint16(len(payload)),
		ConnectionID: e.connectionID,
		Timestamp:    timestamp,
		Sequence:     seq,
	}
	header := hdr.Marshal()
	ct := aesCTR(e.key, header, payload)
	dgram := make([]byte, 0, len(header)+len(ct))
	dgram = append(dgram, header...)
	dgram = append(dgram, ct...)
	if _, err := e.svc.udpConn.WriteToUDP(dgram, remote); err != nil {
		e.svc.logger.Debug("udp send failed", "err", err)
	}
}

type udpOutput struct{ e *entry }

func (o *udpOutput) SendJSON(_ context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return o.e.client.Publish("devices/p2p/"+o.e.macSafe, b)
}

func (o *udpOutput) SendWire(_ context.Context, data []byte, timestamp uint32) error {
	o.e.sendAudio(data, timestamp)
	return nil
}

func (o *udpOutput) Close() error {
	o.e.close("session closed")
	return nil
}

func (o *udpOutput) Transport() string { return "udp" }

func (s *Service) udpLoop() {
	buf := make([]byte, 4096)
	for {
		n, addr, err := s.udpConn.ReadFromUDP(buf)
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			s.logger.Debug("udp read error", "err", err)
			return
		}
		pkt := make([]byte, n)
		copy(pkt, buf[:n])
		s.handleUDP(pkt, addr)
	}
}

func (s *Service) handleUDP(pkt []byte, addr *net.UDPAddr) {
	if len(pkt) < protocol.UDPHeaderSize {
		return
	}
	hdr, err := protocol.ParseUDPHeader(pkt)
	if err != nil {
		return
	}
	switch hdr.Type {
	case protocol.UDPTypeProbePing:
		e := s.entryByConn(hdr.ConnectionID)
		if e == nil || !e.probe {
			return
		}
		parsed, err := protocol.ParseProbePacket(pkt, e.key)
		if err != nil {
			return
		}
		pong, err := protocol.BuildProbePacket(protocol.UDPTypeProbePong, e.key, parsed.SSRC, parsed.Seq)
		if err != nil {
			return
		}
		_, _ = s.udpConn.WriteToUDP(pong, addr)
	case protocol.UDPTypeAudio:
		e := s.entryByConn(hdr.ConnectionID)
		if e == nil {
			return
		}
		if int(hdr.PayloadLen) == 0 || int(hdr.PayloadLen) > protocol.UDPMaxPayloadLen || len(pkt) > protocol.UDPMaxDatagram || len(pkt) != protocol.UDPHeaderSize+int(hdr.PayloadLen) {
			return
		}
		e.mu.Lock()
		if e.remote != nil && (e.remote.IP.String() != addr.IP.String() || e.remote.Port != addr.Port) {
			e.mu.Unlock()
			return
		}
		if e.hasSeq && !protocol.IsNewerSequence(hdr.Sequence, e.lastSeq) {
			e.mu.Unlock()
			return
		}
		if e.remote == nil {
			cp := *addr
			e.remote = &cp
		}
		e.lastSeq = hdr.Sequence
		e.hasSeq = true
		e.lastActivity = time.Now()
		e.mu.Unlock()
		plain := aesCTR(e.key, pkt[:protocol.UDPHeaderSize], pkt[protocol.UDPHeaderSize:])
		if len(plain) == 0 {
			return
		}
		e.session.EnqueueAudioPacket(plain, hdr.Timestamp)
	default:
		// unknown packet type: drop
	}
}

func (s *Service) timeoutLoop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			timeout := s.prov.Get().Cfg.MQTTUDP.UDPTimeout.D()
			if timeout <= 0 {
				timeout = 30 * time.Second
			}
			now := time.Now()
			s.mu.Lock()
			list := make([]*entry, 0, len(s.entries))
			for _, e := range s.entries {
				list = append(list, e)
			}
			s.mu.Unlock()
			for _, e := range list {
				e.mu.Lock()
				last := e.lastActivity
				e.mu.Unlock()
				if now.Sub(last) > timeout {
					e.close("udp timeout")
				}
			}
		}
	}
}
