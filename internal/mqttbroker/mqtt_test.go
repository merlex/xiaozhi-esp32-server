package mqttbroker

import (
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/mqttclient"
)

type brokerHarness struct {
	srv        *Server
	mu         sync.Mutex
	published  []string
	disconnect int
}

func newBroker(t *testing.T) *brokerHarness {
	t.Helper()
	h := &brokerHarness{}
	srv, err := Listen("127.0.0.1:0", "device-server", Hooks{
		Authenticate: func(clientID, username, password, remoteAddr string) (AuthInfo, error) {
			if password != "good-pass" {
				return AuthInfo{}, errors.New("bad password")
			}
			parts := strings.Split(clientID, "@@@")
			if len(parts) != 3 {
				return AuthInfo{}, errors.New("bad client id")
			}
			return AuthInfo{MacSafe: parts[1], DeviceID: parts[1]}, nil
		},
		OnPublish: func(c *Client, topic string, payload []byte) {
			h.mu.Lock()
			h.published = append(h.published, topic+":"+string(payload))
			h.mu.Unlock()
		},
		OnDisconnect: func(c *Client) {
			h.mu.Lock()
			h.disconnect++
			h.mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.srv = srv
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Close() })
	return h
}

func (h *brokerHarness) waitClosed(t *testing.T, c *mqttclient.Client, what string) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-c.Messages():
			if !ok {
				return
			}
		case <-c.Done():
			return
		case <-deadline:
			t.Fatalf("%s: connection was not closed", what)
		}
	}
}

func TestBrokerAuthAndAcl(t *testing.T) {
	h := newBroker(t)
	addr := h.srv.Addr()
	id := "GID_dev@@@11_22_33@@@11_22_33"

	// Wrong password -> CONNACK refused (Dial error).
	if _, err := mqttclient.Dial(addr, mqttclient.Options{ClientID: id, Username: "u", Password: "bad"}); err == nil {
		t.Fatal("expected connection refusal for wrong password")
	}

	c, err := mqttclient.Dial(addr, mqttclient.Options{ClientID: id, Username: "u", Password: "good-pass"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	// Own topic subscribe: granted QoS 1.
	codes, err := c.Subscribe("devices/p2p/11_22_33", 1)
	if err != nil || len(codes) != 1 || codes[0] != 1 {
		t.Fatalf("subscribe own topic: codes=%v err=%v", codes, err)
	}

	// Publish to device-server: delivered to OnPublish.
	if err := c.Publish("device-server", []byte(`{"type":"hello"}`), 1); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		h.mu.Lock()
		n := len(h.published)
		h.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("publish not delivered")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Server -> client publish.
	srvClient := h.srv.Client(id)
	if srvClient == nil {
		t.Fatal("broker client not found")
	}
	if err := srvClient.Publish("devices/p2p/11_22_33", []byte(`{"type":"hello","version":3}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-c.Messages():
		if m.Topic != "devices/p2p/11_22_33" || string(m.Payload) != `{"type":"hello","version":3}` {
			t.Fatalf("unexpected server publish: %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for server->client publish")
	}

	// Publish to a foreign topic: ACL violation -> connection closed.
	if err := c.Publish("devices/p2p/other", []byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	h.waitClosed(t, c, "publish foreign topic")

	// Subscribe to a foreign topic: ACL violation -> connection closed.
	c2, err := mqttclient.Dial(addr, mqttclient.Options{ClientID: id, Username: "u", Password: "good-pass"})
	if err != nil {
		t.Fatalf("second dial: %v", err)
	}
	defer c2.Close()
	if _, err := c2.Subscribe("devices/p2p/other", 1); err == nil {
		// Some servers close without SUBACK; read loop closure surfaces as error above.
		h.waitClosed(t, c2, "subscribe foreign topic")
	}
}

func TestBrokerQoS2Closes(t *testing.T) {
	h := newBroker(t)
	id := "GID_dev@@@aa_bb@@@aa_bb"
	c, err := mqttclient.Dial(h.srv.Addr(), mqttclient.Options{ClientID: id, Username: "u", Password: "good-pass"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Publish("device-server", []byte("x"), 2); err != nil {
		t.Fatal(err)
	}
	h.waitClosed(t, c, "qos2 publish")
}

func TestBrokerRejectsBadClientID(t *testing.T) {
	h := newBroker(t)
	if _, err := mqttclient.Dial(h.srv.Addr(), mqttclient.Options{ClientID: "nope", Username: "u", Password: "good-pass"}); err == nil {
		t.Fatal("expected refusal for malformed client id")
	}
	_ = base64.StdEncoding // keep import used if changed later
}
