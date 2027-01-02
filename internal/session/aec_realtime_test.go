package session

import (
	"context"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
)

func TestVADBargeInRealtimePreservesUtteranceAndStopsTTS(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Chat.BargeIn = "vad" })
	var calls int
	env.llm.set(func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (string, error) {
		calls++
		if calls == 1 {
			onDelta("First answer.")
			<-ctx.Done()
			return "", ctx.Err()
		}
		onDelta("Second answer.")
		return "Second answer.", nil
	})
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "start", "mode": "realtime"})
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "first"})
	waitFor(t, env.out.jsonCh, "first sentence", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "sentence_start" && m["text"] == "First answer."
	})
	waitWire(t, env.out.wireCh)
	waitUntil(t, "first turn active", func() bool { return env.sess.CurrentTurnID() == 1 })

	stopsBefore := env.out.countJSON(func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "stop"
	})
	// Speech frames trigger VAD transition -> realtime vad barge-in.
	for _, f := range speechFrames(t, 5) {
		env.sess.EnqueueAudio(f)
		time.Sleep(time.Millisecond)
	}
	waitUntil(t, "vad barge-in aborted turn", func() bool { return env.sess.CurrentTurnID() == 0 })
	waitUntil(t, "tts stop sent", func() bool {
		return env.out.countJSON(func(m map[string]any) bool {
			return m["type"] == "tts" && m["state"] == "stop"
		}) > stopsBefore
	})
	// Utterance is preserved: silence finishes it and ASR starts the next turn.
	for _, f := range silenceFrames(t, 9) {
		env.sess.EnqueueAudio(f)
		time.Sleep(time.Millisecond)
	}
	waitUntil(t, "asr called after barge-in", func() bool { return env.asr.callCount() >= 1 })
	waitFor(t, env.out.jsonCh, "second sentence", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "sentence_start" && m["text"] == "Second answer."
	})
	env.waitTurnIdle(t)
}

func TestServerAECFeaturesAnd24kRefPCM(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.Audio.AEC.Enabled = true
		c.Audio.OutputSampleRate = 24000
		c.Audio.FrameDurationMS = 60
	})
	env.sess.opts.Hello.WSProtocolVersion = 2
	env.sendJSON(map[string]any{
		"type": "hello", "version": 2, "transport": "websocket",
		"audio_params": map[string]any{"format": "opus", "sample_rate": 16000, "channels": 1, "frame_duration": 60},
		"features":     map[string]any{"aec": true},
	})
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	if !env.sess.serverAECActive {
		t.Fatal("server AEC should be active on WS v2 with features.aec=true")
	}
	env.sendJSON(map[string]any{"type": "listen", "state": "start", "mode": "realtime"})
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "hi"})
	waitFor(t, env.out.jsonCh, "sentence", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "sentence_start"
	})
	waitWire(t, env.out.wireCh)
	var ts uint32
	select {
	case ts = <-env.out.wireTS:
	case <-time.After(time.Second):
		t.Fatal("no outbound timestamp recorded")
	}
	if ts == 0 {
		t.Fatal("timestamp must be non-zero")
	}
	dst := make([]int16, 960)
	if !env.sess.refBuf.LookupInto(ts, dst, time.Now()) {
		t.Fatalf("ref buffer should contain 16 kHz reference for 24 kHz TTS frame ts=%d", ts)
	}
	env.waitTurnIdle(t)
}

func TestServerAECWarnWithoutFeaturesAEC(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Audio.AEC.Enabled = true })
	env.sendJSON(map[string]any{
		"type": "hello", "version": 1, "transport": "websocket",
		"audio_params": map[string]any{"format": "opus", "sample_rate": 16000, "channels": 1, "frame_duration": 60},
		"features":     map[string]any{"aec": true},
	})
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	if env.sess.serverAECActive {
		t.Fatal("AEC must not activate on WS v1 even with features.aec=true")
	}
}

func TestUDPOpusPayloadGuard(t *testing.T) {
	env := newTestEnv(t, nil)
	env.sess.opts.Hello.Transport = "udp"
	before := env.met.DroppedFrames.Load()
	if env.sess.dropOversizedUDPOpus("opus", make([]byte, 1200), 1) {
		t.Fatal("payload exactly at limit must be allowed")
	}
	if !env.sess.dropOversizedUDPOpus("opus", make([]byte, 1201), 1) {
		t.Fatal("oversized UDP opus payload must be dropped")
	}
	if env.met.DroppedFrames.Load() != before+1 {
		t.Fatalf("dropped_frames=%d want %d", env.met.DroppedFrames.Load(), before+1)
	}
	env.sess.opts.Hello.Transport = "websocket"
	if env.sess.dropOversizedUDPOpus("opus", make([]byte, 1201), 1) {
		t.Fatal("websocket payload must not use UDP guard")
	}
}
