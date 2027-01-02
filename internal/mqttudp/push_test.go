package mqttudp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
	"github.com/merlex/xiaozhi-esp32-server/internal/mqttclient"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
)

func TestPickSubscribedClientMultipleClients(t *testing.T) {
	cfg := config.Default()
	cfg.MCP.Device.Enabled = false
	cfg.MQTTUDP.Enabled = true
	cfg.MQTTUDP.MQTTListen = "127.0.0.1:0"
	cfg.MQTTUDP.UDPListen = "127.0.0.1:0"
	deps := &xruntime.Deps{
		Cfg:      cfg,
		Devices:  device.NewRegistry(""),
		Sessions: sessionreg.New(),
		Metrics:  metrics.New(),
	}
	prov := xruntime.NewProvider(deps)
	svc := New(prov, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	addr := svc.broker.Addr()
	macSafe := "AA_BB_CC_DD_EE_99"
	userB64 := base64.StdEncoding.EncodeToString([]byte(`{"ip":"127.0.0.1"}`))

	c1, err := mqttclient.Dial(addr, mqttclient.Options{ClientID: "GID_t@@@" + macSafe + "@@@c1", Username: userB64})
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	time.Sleep(30 * time.Millisecond)

	c2, err := mqttclient.Dial(addr, mqttclient.Options{ClientID: "GID_t@@@" + macSafe + "@@@c2", Username: userB64})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	time.Sleep(30 * time.Millisecond)

	// Without active sessions, newest connected client (c2) wins.
	if ok, err := svc.PublishToDevice("aa:bb:cc:dd:ee:99", []byte(`{"n":1}`)); err != nil || !ok {
		t.Fatalf("PublishToDevice = (%v, %v)", ok, err)
	}
	select {
	case msg := <-c2.Messages():
		var m map[string]any
		_ = json.Unmarshal(msg.Payload, &m)
		if m["n"] != float64(1) {
			t.Fatalf("c2 got unexpected %s", msg.Payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected newest client c2 to receive message")
	}

	// Mark c1 as active-session owner; c1 must now win over newer c2.
	bc1 := svc.broker.Client("GID_t@@@" + macSafe + "@@@c1")
	if bc1 == nil {
		t.Fatal("broker missing c1")
	}
	svc.mu.Lock()
	svc.byClient[bc1.ClientID()] = &entry{svc: svc, client: bc1, macSafe: macSafe}
	svc.mu.Unlock()

	if ok, err := svc.PublishToDevice(macSafe, []byte(`{"n":2}`)); err != nil || !ok {
		t.Fatalf("PublishToDevice = (%v, %v)", ok, err)
	}
	select {
	case msg := <-c1.Messages():
		var m map[string]any
		_ = json.Unmarshal(msg.Payload, &m)
		if m["n"] != float64(2) {
			t.Fatalf("c1 got unexpected %s", msg.Payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected active-session owner c1 to receive message")
	}
}
