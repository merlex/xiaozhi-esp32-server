package mqttudp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/auth"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/dialog"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
	"github.com/merlex/xiaozhi-esp32-server/internal/mqttclient"
	"github.com/merlex/xiaozhi-esp32-server/internal/ota"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
)

func TestMQTTOTAEnforceTransportAndWhitelist(t *testing.T) {
	cfg := config.Default()
	cfg.MCP.Device.Enabled = false
	cfg.Chat.IdleTimeout = 0
	cfg.Chat.HistoryDir = t.TempDir()
	cfg.Chat.RegistryFile = t.TempDir() + "/registry.json"
	cfg.OTA.StorageDir = t.TempDir()
	cfg.OTA.Activation.Enabled = true
	cfg.OTA.Activation.Mode = "code"
	cfg.OTA.Activation.EnforceTransport = true
	cfg.Server.Auth.AllowedDevices = []string{"AA:BB:CC:DD:EE:88"}

	cfg.MQTTUDP.Enabled = true
	mqttPort := freeTCPPort(t)
	udpPort := freeUDPPort(t)
	cfg.MQTTUDP.MQTTListen = net.JoinHostPort("127.0.0.1", itoa(mqttPort))
	cfg.MQTTUDP.MQTTExternalHost = "127.0.0.1"
	cfg.MQTTUDP.MQTTExternalPort = mqttPort
	cfg.MQTTUDP.UDPListen = net.JoinHostPort("127.0.0.1", itoa(udpPort))
	cfg.MQTTUDP.UDPExternalHost = "127.0.0.1"
	cfg.MQTTUDP.UDPExternalPort = udpPort
	cfg.MQTTUDP.SignatureKey = "secret-key"

	otaMgr, err := ota.NewManager(cfg.OTA.StorageDir, func() config.OTAConfig { return cfg.OTA })
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	deps := &xruntime.Deps{
		Cfg: cfg, ASR: fakeASR{}, LLM: fakeLLM{}, TTS: fakeTTS{},
		History: dialog.NewStore(cfg.Chat.HistoryDir), Devices: device.NewRegistry(cfg.Chat.RegistryFile),
		Sessions: sessionreg.New(), Metrics: metrics.New(), Logger: logger, OTA: otaMgr,
	}
	svc := New(xruntime.NewProvider(deps), logger)
	ctx, cancel := context.WithCancel(context.Background())
	if err := svc.Start(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		svc.Close()
		deps.Devices.Flush()
	})

	dialDev := func(macSafe string) (*mqttclient.Client, error) {
		cid := "GID_dev@@@" + macSafe + "@@@" + macSafe
		user := base64.StdEncoding.EncodeToString([]byte(`{"ip":"127.0.0.1"}`))
		pass := auth.SignMQTTPassword(cfg.MQTTUDP.SignatureKey, cid, user)
		return mqttclient.Dial(cfg.MQTTUDP.MQTTListen, mqttclient.Options{
			ClientID: cid, Username: user, Password: pass,
		})
	}

	// Unactivated device -> CONNACK 5.
	if _, err := dialDev("aa_bb_cc_00_00_01"); err == nil || !strings.Contains(err.Error(), "code 5") {
		t.Fatalf("expected CONNACK 5 for unactivated MQTT device, got %v", err)
	}

	// Whitelisted device (normalized ":" vs "_") -> allowed.
	c, err := dialDev("aa_bb_cc_dd_ee_88")
	if err != nil {
		t.Fatalf("expected whitelisted device allowed, got %v", err)
	}
	c.Close()

	// Activated device -> allowed.
	act, err := otaMgr.EnsurePending("aa:bb:cc:00:00:01", 1, "", "en-US", cfg.Server.Auth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := otaMgr.Bind(act.Code, ""); err != nil {
		t.Fatal(err)
	}
	c2, err := dialDev("aa_bb_cc_00_00_01")
	if err != nil {
		t.Fatalf("expected activated device allowed, got %v", err)
	}
	c2.Close()
}

func TestMQTTWarmupRespectsOTAMCP20260728Hint(t *testing.T) {
	firstWarmupMethod := func(t *testing.T, hasHint, hintVal bool) string {
		t.Helper()
		cfg := config.Default()
		cfg.MCP.Device.Enabled = true
		cfg.MCP.Device.Timeout = config.Duration(2 * time.Second)
		cfg.Chat.IdleTimeout = 0
		cfg.Chat.HistoryDir = t.TempDir()
		cfg.Chat.RegistryFile = t.TempDir() + "/registry.json"
		cfg.MQTTUDP.Enabled = true
		mqttPort := freeTCPPort(t)
		udpPort := freeUDPPort(t)
		cfg.MQTTUDP.MQTTListen = net.JoinHostPort("127.0.0.1", itoa(mqttPort))
		cfg.MQTTUDP.MQTTExternalHost = "127.0.0.1"
		cfg.MQTTUDP.MQTTExternalPort = mqttPort
		cfg.MQTTUDP.UDPListen = net.JoinHostPort("127.0.0.1", itoa(udpPort))
		cfg.MQTTUDP.UDPExternalHost = "127.0.0.1"
		cfg.MQTTUDP.UDPExternalPort = udpPort
		cfg.MQTTUDP.SignatureKey = "secret-key"

		reg := device.NewRegistry(cfg.Chat.RegistryFile)
		macSafe := "aa_bb_cc_dd_ee_55"
		reg.ObserveOTAPatch(macSafe, device.OTAPatch{
			BoardModel:     "esp32s3",
			HasMCP20260728: hasHint,
			MCP20260728:    hintVal,
		})

		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		deps := &xruntime.Deps{
			Cfg: cfg, ASR: fakeASR{}, LLM: fakeLLM{}, TTS: fakeTTS{},
			History: dialog.NewStore(cfg.Chat.HistoryDir), Devices: reg,
			Sessions: sessionreg.New(), Metrics: metrics.New(), Logger: logger,
		}
		svc := New(xruntime.NewProvider(deps), logger)
		ctx, cancel := context.WithCancel(context.Background())
		if err := svc.Start(ctx); err != nil {
			cancel()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cancel()
			svc.Close()
			reg.Flush()
		})

		cid := "GID_dev@@@" + macSafe + "@@@" + macSafe
		user := base64.StdEncoding.EncodeToString([]byte(`{"ip":"127.0.0.1"}`))
		pass := auth.SignMQTTPassword(cfg.MQTTUDP.SignatureKey, cid, user)
		c, err := mqttclient.Dial(cfg.MQTTUDP.MQTTListen, mqttclient.Options{
			ClientID: cid, Username: user, Password: pass,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		select {
		case msg := <-c.Messages():
			var env struct {
				Type    string `json:"type"`
				Payload struct {
					Method string `json:"method"`
				} `json:"payload"`
			}
			if err := json.Unmarshal(msg.Payload, &env); err != nil {
				t.Fatalf("unmarshal warmup msg: %v (%s)", err, msg.Payload)
			}
			if env.Type != "mcp" {
				t.Fatalf("expected mcp warmup message, got %s", msg.Payload)
			}
			return env.Payload.Method
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for MQTT MCP warmup message")
			return ""
		}
	}

	if m := firstWarmupMethod(t, true, false); m != "initialize" {
		t.Fatalf("expected legacy initialize when OTA explicitly reports mcp_20260728=false, got %q", m)
	}
	if m := firstWarmupMethod(t, false, false); m != "server/discover" {
		t.Fatalf("expected server/discover when OTA omits mcp_20260728, got %q", m)
	}
}

func TestMQTTDisconnectDeviceClosesIdleClient(t *testing.T) {
	cfg := config.Default()
	cfg.MCP.Device.Enabled = false
	cfg.Chat.IdleTimeout = 0
	cfg.Chat.HistoryDir = t.TempDir()
	cfg.Chat.RegistryFile = t.TempDir() + "/registry.json"
	cfg.MQTTUDP.Enabled = true
	mqttPort := freeTCPPort(t)
	udpPort := freeUDPPort(t)
	cfg.MQTTUDP.MQTTListen = net.JoinHostPort("127.0.0.1", itoa(mqttPort))
	cfg.MQTTUDP.MQTTExternalHost = "127.0.0.1"
	cfg.MQTTUDP.MQTTExternalPort = mqttPort
	cfg.MQTTUDP.UDPListen = net.JoinHostPort("127.0.0.1", itoa(udpPort))
	cfg.MQTTUDP.UDPExternalHost = "127.0.0.1"
	cfg.MQTTUDP.UDPExternalPort = udpPort
	cfg.MQTTUDP.SignatureKey = "secret-key"

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	deps := &xruntime.Deps{
		Cfg: cfg, ASR: fakeASR{}, LLM: fakeLLM{}, TTS: fakeTTS{},
		History: dialog.NewStore(cfg.Chat.HistoryDir), Devices: device.NewRegistry(cfg.Chat.RegistryFile),
		Sessions: sessionreg.New(), Metrics: metrics.New(), Logger: logger,
	}
	svc := New(xruntime.NewProvider(deps), logger)
	ctx, cancel := context.WithCancel(context.Background())
	if err := svc.Start(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		svc.Close()
		deps.Devices.Flush()
	})

	cid := "GID_dev@@@aa_bb_cc_dd_ee_44@@@aa_bb_cc_dd_ee_44"
	user := base64.StdEncoding.EncodeToString([]byte(`{"ip":"127.0.0.1"}`))
	pass := auth.SignMQTTPassword(cfg.MQTTUDP.SignatureKey, cid, user)
	c, err := mqttclient.Dial(cfg.MQTTUDP.MQTTListen, mqttclient.Options{
		ClientID: cid, Username: user, Password: pass,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if n := svc.DisconnectDevice("aa:bb:cc:dd:ee:44"); n != 1 {
		t.Fatalf("DisconnectDevice closed %d clients, want 1", n)
	}
	select {
	case <-c.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("idle MQTT client was not closed by DisconnectDevice")
	}
}
