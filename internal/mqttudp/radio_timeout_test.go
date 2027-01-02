package mqttudp

import (
	"io"
	"log/slog"
	"net"
	"testing"
	"time"
)

func TestSendAudioUpdatesLastActivity(t *testing.T) {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	udpConn := conn.(*net.UDPConn)

	sink, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	oldTime := time.Now().Add(-time.Minute)
	e := &entry{
		svc:          &Service{udpConn: udpConn, logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
		connectionID: 1,
		key:          make([]byte, 16),
		remote:       sink.LocalAddr().(*net.UDPAddr),
		lastActivity: oldTime,
	}
	e.sendAudio([]byte{1, 2, 3, 4}, 1)

	e.mu.Lock()
	after := e.lastActivity
	e.mu.Unlock()
	if !after.After(oldTime) {
		t.Fatalf("expected sendAudio to update lastActivity: before=%v after=%v", oldTime, after)
	}
}
