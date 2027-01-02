package load

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/mqttclient"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
)

var mqttLoadSeq atomic.Int64

// runLoadMQTTUDP runs the same synthetic turns as runLoad over the MQTT+UDP
// transport: JSON control over MQTT and AES-128-CTR Opus audio over UDP.
func runLoadMQTTUDP(t *testing.T, endpoint string, sessions, turns int, frames [][]byte) loadStats {
	t.Helper()
	var rec loadRecorder
	var wg sync.WaitGroup
	for s := 0; s < sessions; s++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			runMQTTUDPSession(endpoint, sessions, idx, turns, frames, &rec)
		}(s)
	}
	wg.Wait()
	return rec.stats()
}

func runMQTTUDPSession(endpoint string, sessions, idx, turns int, frames [][]byte, rec *loadRecorder) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	uniq := mqttLoadSeq.Add(1)
	macSafe := fmt.Sprintf("load-mqtt-%d-%d-%d", sessions, idx, uniq)
	clientID := "GID_load@@@" + macSafe + "@@@load"
	usernameJSON, _ := json.Marshal(map[string]any{"ip": "unknown"})
	c, err := mqttclient.Dial(endpoint, mqttclient.Options{
		ClientID: clientID,
		Username: base64.StdEncoding.EncodeToString(usernameJSON),
	})
	if err != nil {
		rec.fail()
		return
	}
	defer c.Close()

	hello, _ := json.Marshal(map[string]any{
		"type": "hello", "version": 3, "transport": "udp",
		"audio_params": map[string]any{"format": "opus", "sample_rate": 16000, "channels": 1, "frame_duration": 60},
		"features":     map[string]any{"udp_probe": true},
	})
	if err := c.Publish("device-server", hello, 1); err != nil {
		rec.fail()
		return
	}

	var udpInfo protocol.UDPInfo
	helloTimer := time.NewTimer(5 * time.Second)
	for udpInfo.Key == "" {
		select {
		case msg, ok := <-c.Messages():
			if !ok {
				helloTimer.Stop()
				rec.fail()
				return
			}
			var h protocol.Hello
			if json.Unmarshal(msg.Payload, &h) == nil && h.Type == "hello" && h.UDP != nil {
				udpInfo = *h.UDP
			}
		case <-helloTimer.C:
			rec.fail()
			return
		case <-ctx.Done():
			helloTimer.Stop()
			rec.fail()
			return
		}
	}
	helloTimer.Stop()

	key, err := hex.DecodeString(udpInfo.Key)
	if err != nil || len(key) != 16 {
		rec.fail()
		return
	}
	nonce, err := hex.DecodeString(udpInfo.Nonce)
	if err != nil || len(nonce) != protocol.UDPHeaderSize {
		rec.fail()
		return
	}
	connID := binary.BigEndian.Uint32(nonce[4:8])
	block, err := aes.NewCipher(key)
	if err != nil {
		rec.fail()
		return
	}

	serverAddr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(udpInfo.Server, strconv.Itoa(udpInfo.Port)))
	if err != nil {
		rec.fail()
		return
	}
	udpConn, err := net.DialUDP("udp", nil, serverAddr)
	if err != nil {
		rec.fail()
		return
	}
	defer udpConn.Close()

	audioCh := make(chan time.Time, 64)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 4096)
		for {
			n, err := udpConn.Read(buf)
			if err != nil {
				return
			}
			hdr, err := protocol.ParseUDPHeader(buf[:n])
			if err != nil || hdr.Type != protocol.UDPTypeAudio || hdr.ConnectionID != connID {
				continue
			}
			if n != protocol.UDPHeaderSize+int(hdr.PayloadLen) {
				continue
			}
			select {
			case audioCh <- time.Now():
			default:
			}
		}
	}()
	defer func() {
		_ = udpConn.Close()
		<-readDone
	}()

	var seq uint32
	for turn := 0; turn < turns; turn++ {
		// Drop any audio notification left over from the previous turn.
		for {
			select {
			case <-audioCh:
				continue
			default:
			}
			break
		}
		start := time.Now()
		for _, f := range frames {
			seq++
			hdr := protocol.UDPHeader{
				Type:         protocol.UDPTypeAudio,
				PayloadLen:   uint16(len(f)),
				ConnectionID: connID,
				Timestamp:    uint32(time.Now().UnixMilli()),
				Sequence:     seq,
			}
			header := hdr.Marshal()
			ct := make([]byte, len(f))
			cipher.NewCTR(block, header).XORKeyStream(ct, f)
			pkt := make([]byte, 0, len(header)+len(ct))
			pkt = append(pkt, header...)
			pkt = append(pkt, ct...)
			if _, err := udpConn.Write(pkt); err != nil {
				rec.fail()
				return
			}
		}
		sentAt := time.Now()
		var firstAudio time.Duration
		turnTimer := time.NewTimer(20 * time.Second)
		done := false
		for !done {
			select {
			case at := <-audioCh:
				if firstAudio == 0 {
					firstAudio = at.Sub(sentAt)
					if firstAudio < 0 {
						firstAudio = 0
					}
				}
			case msg, ok := <-c.Messages():
				if !ok {
					turnTimer.Stop()
					rec.fail()
					return
				}
				var obj map[string]any
				if json.Unmarshal(msg.Payload, &obj) != nil {
					continue
				}
				switch obj["type"] {
				case "tts":
					if obj["state"] == "stop" {
						done = true
					}
				case "error":
					turnTimer.Stop()
					rec.fail()
					return
				}
			case <-turnTimer.C:
				rec.fail()
				return
			case <-ctx.Done():
				turnTimer.Stop()
				rec.fail()
				return
			}
		}
		turnTimer.Stop()
		rec.record(time.Since(start), firstAudio)
	}
}
