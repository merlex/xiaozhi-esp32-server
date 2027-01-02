// Package mqttbroker implements a minimal MQTT 3.1.1 broker tailored to the
// xiaozhi-esp32 MQTT+UDP transport: CONNECT (auth), PUBLISH/PUBACK (QoS 0/1),
// SUBSCRIBE/SUBACK, UNSUBSCRIBE/UNSUBACK, PINGREQ/PINGRESP, DISCONNECT.
// QoS 2 and protocol level 5 are rejected.
package mqttbroker

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrNotAuthorized instructs the MQTT broker to reply with CONNACK return code 5 (Not Authorized).
var ErrNotAuthorized = errors.New("mqtt: not authorized")

// AuthInfo is returned by Authenticate on successful CONNECT.
type AuthInfo struct {
	MacSafe  string
	DeviceID string
}

// Hooks are callbacks provided by the transport layer.
type Hooks struct {
	Authenticate func(clientID, username, password, remoteAddr string) (AuthInfo, error)
	OnConnect    func(c *Client)
	OnSubscribe  func(c *Client, topic string)
	OnPublish    func(c *Client, topic string, payload []byte)
	OnDisconnect func(c *Client)
}

// Server is a minimal MQTT broker.
type Server struct {
	ln           net.Listener
	publishTopic string
	hooks        Hooks
	subSeq       atomic.Uint64

	mu      sync.Mutex
	clients map[string]*Client
	closed  bool
	wg      sync.WaitGroup
}

// Listen binds the broker to addr.
func Listen(addr, publishTopic string, hooks Hooks) (*Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &Server{ln: ln, publishTopic: publishTopic, hooks: hooks, clients: map[string]*Client{}}, nil
}

// Addr returns the listener address.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Client returns a connected client by clientID (nil if absent).
func (s *Server) Client(clientID string) *Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clients[clientID]
}

// ClientsByMacSafe returns connected clients matching macSafe (case-insensitive).
func (s *Server) ClientsByMacSafe(macSafe string) []*Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Client
	for _, c := range s.clients {
		if strings.EqualFold(c.MacSafe(), macSafe) {
			out = append(out, c)
		}
	}
	return out
}

// ConnectedMacSafes returns the set of mac_safe IDs that currently have a subscribed P2P client.
func (s *Server) ConnectedMacSafes() map[string]bool {
	s.mu.Lock()
	list := make([]*Client, 0, len(s.clients))
	for _, c := range s.clients {
		list = append(list, c)
	}
	s.mu.Unlock()
	out := make(map[string]bool)
	for _, c := range list {
		if ms := c.MacSafe(); ms != "" && c.IsSubscribed("devices/p2p/"+ms) {
			out[ms] = true
		}
	}
	return out
}

// Serve accepts connections until Close is called.
func (s *Server) Serve() error {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return nil
			}
			return err
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handleConn(conn)
		}()
	}
}

// Close stops the broker and closes all client connections.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	clients := make([]*Client, 0, len(s.clients))
	for _, c := range s.clients {
		clients = append(clients, c)
	}
	s.mu.Unlock()
	_ = s.ln.Close()
	for _, c := range clients {
		_ = c.Close()
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
	return nil
}

type packet struct {
	typ   byte
	flags byte
	body  []byte
}

func (s *Server) readPacket(r *bufio.Reader) (packet, error) {
	first, err := r.ReadByte()
	if err != nil {
		return packet{}, err
	}
	mult := 1
	rem := 0
	for i := 0; i < 4; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return packet{}, err
		}
		rem += int(b&0x7f) * mult
		if b&0x80 == 0 {
			break
		}
		mult *= 128
	}
	if rem < 0 || rem > 1<<20 {
		return packet{}, errors.New("packet too large")
	}
	body := make([]byte, rem)
	if _, err := io.ReadFull(r, body); err != nil {
		return packet{}, err
	}
	return packet{typ: first >> 4, flags: first & 0x0f, body: body}, nil
}

func readString(b []byte) (string, []byte, error) {
	if len(b) < 2 {
		return "", nil, errors.New("short string length")
	}
	n := int(binary.BigEndian.Uint16(b[:2]))
	if len(b) < 2+n {
		return "", nil, errors.New("short string body")
	}
	return string(b[2 : 2+n]), b[2+n:], nil
}

// Client is one connected MQTT device.
type Client struct {
	server    *Server
	conn      net.Conn
	wmu       sync.Mutex
	clientID  string
	username  string
	auth      AuthInfo
	keepAlive time.Duration
	closed    sync.Once
	subsMu    sync.Mutex
	subs      map[string]bool
	subSeq    atomic.Uint64
}

func (c *Client) ClientID() string   { return c.clientID }
func (c *Client) Username() string   { return c.username }
func (c *Client) MacSafe() string    { return c.auth.MacSafe }
func (c *Client) DeviceID() string   { return c.auth.DeviceID }
func (c *Client) RemoteAddr() string { return c.conn.RemoteAddr().String() }
func (c *Client) SubSeq() uint64     { return c.subSeq.Load() }

// IsSubscribed reports whether the client is currently subscribed to topic.
func (c *Client) IsSubscribed(topic string) bool {
	c.subsMu.Lock()
	ok := c.subs[topic]
	c.subsMu.Unlock()
	return ok
}

// Close closes the underlying connection.
func (c *Client) Close() error {
	var err error
	c.closed.Do(func() { err = c.conn.Close() })
	return err
}

func encodeRemaining(n int) []byte {
	var out []byte
	for {
		b := byte(n % 128)
		n /= 128
		if n > 0 {
			b |= 0x80
		}
		out = append(out, b)
		if n == 0 {
			break
		}
	}
	return out
}

func (c *Client) writePacket(first byte, body []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	buf := make([]byte, 0, 1+4+len(body))
	buf = append(buf, first)
	buf = append(buf, encodeRemaining(len(body))...)
	buf = append(buf, body...)
	_, err := c.conn.Write(buf)
	return err
}

func appendString(dst []byte, s string) []byte {
	dst = binary.BigEndian.AppendUint16(dst, uint16(len(s)))
	return append(dst, s...)
}

func (c *Client) sendConnack(code byte) error {
	return c.writePacket(0x20, []byte{0, code})
}

func (c *Client) sendPuback(id uint16) error {
	return c.writePacket(0x40, []byte{byte(id >> 8), byte(id)})
}

// Publish sends a QoS 0 PUBLISH from the broker to the client.
func (c *Client) Publish(topic string, payload []byte) error {
	body := make([]byte, 0, 2+len(topic)+len(payload))
	body = appendString(body, topic)
	body = append(body, payload...)
	return c.writePacket(0x30, body)
}

func (s *Server) handleConn(conn net.Conn) {
	c := &Client{server: s, conn: conn, subs: map[string]bool{}}
	defer func() {
		_ = c.Close()
		s.mu.Lock()
		if cur, ok := s.clients[c.clientID]; ok && cur == c {
			delete(s.clients, c.clientID)
		}
		s.mu.Unlock()
		if c.clientID != "" && s.hooks.OnDisconnect != nil {
			s.hooks.OnDisconnect(c)
		}
	}()

	r := bufio.NewReaderSize(conn, 16*1024)
	pkt, err := s.readPacket(r)
	if err != nil {
		return
	}
	if pkt.typ != 1 {
		return
	}
	if !s.handleConnect(c, pkt.body) {
		return
	}
	if s.hooks.Authenticate == nil {
		return
	}
	// registered; now serve loop
	for {
		if c.keepAlive > 0 {
			_ = conn.SetReadDeadline(time.Now().Add(c.keepAlive + c.keepAlive/2))
		}
		pkt, err := s.readPacket(r)
		if err != nil {
			return
		}
		switch pkt.typ {
		case 3: // PUBLISH
			qos := (pkt.flags >> 1) & 0x03
			if qos == 3 {
				return
			}
			if qos == 2 {
				return // unsupported
			}
			body := pkt.body
			topic, rest, err := readString(body)
			if err != nil {
				return
			}
			var packetID uint16
			if qos == 1 {
				if len(rest) < 2 {
					return
				}
				packetID = binary.BigEndian.Uint16(rest[:2])
				rest = rest[2:]
			}
			if topic != s.publishTopic {
				return // ACL: devices may publish only to device-server
			}
			payload := append([]byte(nil), rest...)
			if qos == 1 {
				if err := c.sendPuback(packetID); err != nil {
					return
				}
			}
			if s.hooks.OnPublish != nil {
				s.hooks.OnPublish(c, topic, payload)
			}
		case 4: // PUBACK from device: ignore
		case 8: // SUBSCRIBE
			if !s.handleSubscribe(c, pkt) {
				return
			}
		case 10: // UNSUBSCRIBE
			if !s.handleUnsubscribe(c, pkt) {
				return
			}
		case 12: // PINGREQ
			if err := c.writePacket(0xD0, nil); err != nil {
				return
			}
		case 14: // DISCONNECT
			return
		case 6, 7: // PUBREL/PUBCOMP unsupported
			return
		default:
			return
		}
	}
}

func (s *Server) handleConnect(c *Client, body []byte) bool {
	proto, rest, err := readString(body)
	if err != nil || (proto != "MQTT" && proto != "MQIsdp") {
		return false
	}
	if len(rest) < 4 {
		return false
	}
	level := rest[0]
	flags := rest[1]
	keepAlive := binary.BigEndian.Uint16(rest[2:4])
	rest = rest[4:]
	if level != 4 && level != 3 {
		_ = c.sendConnack(1)
		return false
	}
	clientID, rest, err := readString(rest)
	if err != nil {
		return false
	}
	if flags&0x04 != 0 { // will flag
		if _, rest, err = readString(rest); err != nil {
			return false
		}
		if _, rest, err = readString(rest); err != nil {
			return false
		}
	}
	var username, password string
	if flags&0x80 != 0 {
		if username, rest, err = readString(rest); err != nil {
			return false
		}
	}
	if flags&0x40 != 0 {
		if password, _, err = readString(rest); err != nil {
			return false
		}
	}
	if s.hooks.Authenticate == nil {
		_ = c.sendConnack(5)
		return false
	}
	info, err := s.hooks.Authenticate(clientID, username, password, c.conn.RemoteAddr().String())
	if err != nil {
		if errors.Is(err, ErrNotAuthorized) {
			_ = c.sendConnack(5)
		} else {
			_ = c.sendConnack(4)
		}
		return false
	}
	c.clientID = clientID
	c.username = username
	c.auth = info
	c.keepAlive = time.Duration(keepAlive) * time.Second
	// xiaozhi-esp32's MqttProtocol never sends an explicit SUBSCRIBE packet;
	// upstream xiaozhi-mqtt-gateway implicitly routes devices/p2p/<mac_safe> on CONNECT.
	if info.MacSafe != "" {
		c.subsMu.Lock()
		c.subs["devices/p2p/"+info.MacSafe] = true
		c.subsMu.Unlock()
		c.subSeq.Store(s.subSeq.Add(1))
	}
	// replace any existing client with the same clientID
	s.mu.Lock()
	if old, ok := s.clients[clientID]; ok && old != c {
		_ = old.Close()
	}
	s.clients[clientID] = c
	s.mu.Unlock()
	if err := c.sendConnack(0); err != nil {
		return false
	}
	if s.hooks.OnConnect != nil {
		s.hooks.OnConnect(c)
	}
	return true
}

func (s *Server) handleSubscribe(c *Client, pkt packet) bool {
	if len(pkt.body) < 2 {
		return false
	}
	packetID := binary.BigEndian.Uint16(pkt.body[:2])
	rest := pkt.body[2:]
	granted := []byte{}
	var subscribedTopics []string
	allowedTopic := "devices/p2p/" + c.MacSafe()
	for len(rest) > 0 {
		topic, r, err := readString(rest)
		if err != nil || len(r) < 1 {
			return false
		}
		rest = r[1:]
		if topic != allowedTopic {
			// ACL violation: deny and close connection
			return false
		}
		c.subsMu.Lock()
		c.subs[topic] = true
		c.subsMu.Unlock()
		c.subSeq.Store(s.subSeq.Add(1))
		subscribedTopics = append(subscribedTopics, topic)
		granted = append(granted, 1) // QoS 1 granted
	}
	body := []byte{byte(packetID >> 8), byte(packetID)}
	body = append(body, granted...)
	if err := c.writePacket(0x90, body); err != nil {
		return false
	}
	if s.hooks.OnSubscribe != nil {
		for _, topic := range subscribedTopics {
			s.hooks.OnSubscribe(c, topic)
		}
	}
	return true
}

func (s *Server) handleUnsubscribe(c *Client, pkt packet) bool {
	if len(pkt.body) < 2 {
		return false
	}
	packetID := binary.BigEndian.Uint16(pkt.body[:2])
	rest := pkt.body[2:]
	for len(rest) > 0 {
		topic, r, err := readString(rest)
		if err != nil {
			return false
		}
		rest = r
		c.subsMu.Lock()
		delete(c.subs, topic)
		c.subsMu.Unlock()
	}
	return c.writePacket(0xB0, []byte{byte(packetID >> 8), byte(packetID)}) == nil
}
