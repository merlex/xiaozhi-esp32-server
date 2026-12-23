package asr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
)

// funasrWS implements the upstream FunASR Server WebSocket contract
// (core/providers/asr/fun_server.py:35-39,71-101,115-127):
//
//	ws/wss://host:port, subprotocol "binary", Authorization: "Bearer; <key>"
//	send JSON config -> binary PCM16 16k -> {"is_speaking": false}
//	read JSON {"text": "...", "is_final": bool} until is_final.
type funasrWS struct {
	url     string
	apiKey  string
	timeout time.Duration
}

func (p *funasrWS) Transcribe(ctx context.Context, pcm []int16, sampleRate int) (string, error) {
	if sampleRate != 16000 {
		pcm = audio.Resample(pcm, sampleRate, 16000)
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer; "+p.apiKey)
	conn, _, err := websocket.Dial(ctx, p.url, &websocket.DialOptions{
		HTTPHeader:   hdr,
		Subprotocols: []string{"binary"},
	})
	if err != nil {
		return "", fmt.Errorf("funasr dial: %w", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	conn.SetReadLimit(4 << 20)

	cfgMsg := map[string]any{
		"mode":           "offline",
		"chunk_size":     []int{5, 10, 5},
		"chunk_interval": 10,
		"wav_name":       "xiaozhi",
		"is_speaking":    true,
		"itn":            false,
	}
	cfgBytes, _ := json.Marshal(cfgMsg)
	if err := conn.Write(ctx, websocket.MessageText, cfgBytes); err != nil {
		return "", fmt.Errorf("funasr send config: %w", err)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, audio.Int16ToBytes(pcm)); err != nil {
		return "", fmt.Errorf("funasr send pcm: %w", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"is_speaking":false}`)); err != nil {
		return "", fmt.Errorf("funasr send stop: %w", err)
	}

	var sb strings.Builder
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return "", err
			}
			// Server may close right after the final message.
			if sb.Len() > 0 {
				return strings.TrimSpace(sb.String()), nil
			}
			return "", fmt.Errorf("funasr read: %w", err)
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg struct {
			Text    string `json:"text"`
			IsFinal *bool  `json:"is_final"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		sb.WriteString(msg.Text)
		isFinal := msg.IsFinal == nil || *msg.IsFinal
		if isFinal {
			return strings.TrimSpace(sb.String()), nil
		}
	}
}
