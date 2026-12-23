// Package mqttclient is a minimal MQTT 3.1.1 client used by tests and the device simulator.
package mqttclient

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// Message is an inbound PUBLISH.
type Message struct {
	Topic   string
	Payload []byte
}

// Options configures Dial.
type Options struct {
	ClientID  string
	Username  string
	Password  string
	KeepAlive time.Duration
}

// Client is a minimal MQTT client connection.
type Client struct {
	conn      net.Conn
	r         *bufio.Reader
	wmu       sync.Mutex
	incoming  chan Message
	suback    chan []byte
	done      chan struct{}
	closeOnce sync.Once
	packetID  uint16
}

func appendString(dst []byte, s string) []byte {
	dst = binary.BigEndian.AppendUint16(dst, uint16(len(s)))
	return append(dst, s...)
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

func readPacket(r *bufio.Reader) (byte, []byte, error) {
	first, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	mult := 1
	rem := 0
	for i := 0; i < 4; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, nil, err
		}
		rem += int(b&0x7f) * mult
		if b&0x80 == 0 {
			break
		}
		mult *= 128
	}
	if rem < 0 || rem > 1<<20 {
		return 0, nil, errors.New("packet too large")
	}
	body := make([]byte, rem)
	if _, err := readFull(r, body); err != nil {
		return 0, nil, err
	}
	return first, body, nil
}

func readFull(r *bufio.Reader, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		m, err := r.Read(buf[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// Dial connects and performs the MQTT CONNECT handshake.
func Dial(addr string, opts Options) (*Client, error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	c := &Client{conn: conn, r: bufio.NewReader(conn), incoming: make(chan Message, 256), suback: make(chan []byte, 8), done: make(chan struct{})}
	flags := byte(0x02) // clean session
	var payload []byte
	payload = appendString(payload, opts.ClientID)
	if opts.Username != "" {
		flags |= 0x80
		payload = appendString(payload, opts.Username)
	}
	if opts.Password != "" || opts.Username != "" {
		flags |= 0x40
		payload = appendString(payload, opts.Password)
	}
	ka := uint16(opts.KeepAlive / time.Second)
	if ka == 0 {
		ka = 60
	}
	body := appendString(nil, "MQTT")
	body = append(body, 4, flags, byte(ka>>8), byte(ka))
	body = append(body, payload...)
	if err := c.writePacket(0x10, body); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	first, resp, err := readPacket(c.r)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if first>>4 != 2 || len(resp) < 2 {
		_ = conn.Close()
		return nil, fmt.Errorf("unexpected CONNACK: type=%d", first>>4)
	}
	if resp[1] != 0 {
		_ = conn.Close()
		return nil, fmt.Errorf("connect refused: code %d", resp[1])
	}
	go c.readLoop()
	return c, nil
}

func (c *Client) readLoop() {
	defer close(c.done)
	for {
		first, body, err := readPacket(c.r)
		if err != nil {
			close(c.incoming)
			return
		}
		switch first >> 4 {
		case 3: // PUBLISH
			qos := (first >> 1) & 0x03
			if len(body) < 2 {
				continue
			}
			n := int(binary.BigEndian.Uint16(body[:2]))
			if len(body) < 2+n {
				continue
			}
			topic := string(body[2 : 2+n])
			rest := body[2+n:]
			var packetID uint16
			if qos > 0 && len(rest) >= 2 {
				packetID = binary.BigEndian.Uint16(rest[:2])
				rest = rest[2:]
			}
			payload := append([]byte(nil), rest...)
			if qos == 1 {
				_ = c.writePacket(0x40, []byte{byte(packetID >> 8), byte(packetID)})
			}
			select {
			case c.incoming <- Message{Topic: topic, Payload: payload}:
			case <-c.done:
				return
			}
		case 9: // SUBACK
			if len(body) >= 3 {
				select {
				case c.suback <- append([]byte(nil), body[2:]...):
				default:
				}
			}
		case 4, 11, 13:
			// PUBACK/UNSUBACK/PINGRESP: ignored
		}
	}
}

// Subscribe sends SUBSCRIBE and waits for SUBACK; returns granted QoS codes.
func (c *Client) Subscribe(topic string, qos byte) ([]byte, error) {
	c.wmu.Lock()
	c.packetID++
	id := c.packetID
	c.wmu.Unlock()
	body := []byte{byte(id >> 8), byte(id)}
	body = appendString(body, topic)
	body = append(body, qos)
	if err := c.writePacket(0x82, body); err != nil {
		return nil, err
	}
	select {
	case codes := <-c.suback:
		return codes, nil
	case <-c.done:
		return nil, errors.New("connection closed before SUBACK")
	case <-time.After(5 * time.Second):
		return nil, errors.New("timeout waiting for SUBACK")
	}
}

// Publish sends PUBLISH (QoS 0 or 1; QoS 2 is intentionally raw to test broker rejection).
func (c *Client) Publish(topic string, payload []byte, qos byte) error {
	body := appendString(nil, topic)
	if qos > 0 {
		c.wmu.Lock()
		c.packetID++
		id := c.packetID
		c.wmu.Unlock()
		body = append(body, byte(id>>8), byte(id))
	}
	body = append(body, payload...)
	first := byte(0x30) | (qos << 1)
	return c.writePacket(first, body)
}

// Messages returns the inbound PUBLISH channel.
func (c *Client) Messages() <-chan Message { return c.incoming }

// Done is closed when the connection is closed.
func (c *Client) Done() <-chan struct{} { return c.done }

// Close closes the TCP connection.
func (c *Client) Close() error {
	var err error
	c.closeOnce.Do(func() { err = c.conn.Close() })
	return err
}
