package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/dialog"
	"github.com/merlex/xiaozhi-esp32-server/internal/netguard"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
)

const (
	maxNotifyTextRunes   = 1000
	maxAlertStatusRunes  = 128
	maxAlertMessageRunes = 512
	maxAlertEmotionRunes = 64
	maxCustomPayloadSize = 16 * 1024
	maxNotifyConcurrency = 4
)

type notifySubtitleReq struct {
	StartMS *int64 `json:"start_ms"`
	Text    string `json:"text"`
}

type notifyReq struct {
	AudioURL  string              `json:"audio_url"`
	Subtitles []notifySubtitleReq `json:"subtitles"`
	Text      string              `json:"text"`
	Force     bool                `json:"force"`
}

type alertReq struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Emotion string `json:"emotion"`
}

type systemReq struct {
	Command string `json:"command"`
}

type customReq struct {
	Payload json.RawMessage `json:"payload"`
}

type emotionReq struct {
	Emotion string `json:"emotion"`
}

func validateReqHost(host string) (string, bool) {
	if host == "" {
		return "", false
	}
	for _, r := range host {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	host = strings.TrimSpace(host)
	if host == "" || strings.ContainsAny(host, " \t\r\n/@?#\\") {
		return "", false
	}
	u, err := url.Parse("http://" + host)
	if err != nil || u.User != nil || u.Host != host || u.Hostname() == "" {
		return "", false
	}
	return host, true
}

func (a *App) hasMQTTClient(deviceID string) bool {
	if a.mqttSvc == nil {
		return false
	}
	macSafe := strings.ReplaceAll(strings.TrimSpace(deviceID), ":", "_")
	return a.mqttSvc.HasSubscribedClient(macSafe)
}

func (a *App) isDeviceBusyForNotify(deviceID string) bool {
	for _, s := range a.sessions.ByDevice(deviceID) {
		if s.State == "thinking" || s.State == "speaking" {
			return true
		}
	}
	return false
}

func (a *App) hasDeliveryChannel(deviceID string) bool {
	if a.hasMQTTClient(deviceID) {
		return true
	}
	return a.sessions.HasSender(deviceID)
}

func (a *App) sendDeviceControl(ctx context.Context, deviceID, cmdType string, msg any) (string, int, error) {
	macSafe := strings.ReplaceAll(strings.TrimSpace(deviceID), ":", "_")
	if a.mqttSvc != nil && a.mqttSvc.HasSubscribedClient(macSafe) {
		raw, err := json.Marshal(msg)
		if err != nil {
			a.obs.RecordDeviceCommand(deviceID, cmdType, "mqtt", "error", "marshal_error")
			return "", http.StatusInternalServerError, fmt.Errorf("encode command")
		}
		sent, err := a.mqttSvc.PublishToDevice(macSafe, raw)
		if err != nil {
			a.obs.RecordDeviceCommand(deviceID, cmdType, "mqtt", "error", "publish_error")
			return "", http.StatusBadGateway, fmt.Errorf("failed to publish mqtt command")
		}
		if sent {
			a.obs.RecordDeviceCommand(deviceID, cmdType, "mqtt", "ok", "")
			return "mqtt", http.StatusOK, nil
		}
	}

	delivered, err := a.sessions.SendToDevice(ctx, deviceID, msg)
	if delivered > 0 {
		a.obs.RecordDeviceCommand(deviceID, cmdType, "websocket", "ok", "")
		return "websocket", http.StatusOK, nil
	}
	if err != nil {
		a.obs.RecordDeviceCommand(deviceID, cmdType, "websocket", "error", "send_error")
		return "", http.StatusBadGateway, fmt.Errorf("failed to send command to session")
	}
	a.obs.RecordDeviceCommand(deviceID, cmdType, "", "error", "offline")
	return "", http.StatusNotFound, fmt.Errorf("device is offline")
}

// SendDeviceCommand validates and delivers notify/alert/system/custom/emotion commands to a device.
func (a *App) SendDeviceCommand(ctx context.Context, deviceID, action, reqHost string, body []byte) (any, int) {
	switch action {
	case "notify":
		return a.handleDeviceNotify(ctx, deviceID, reqHost, body)
	case "alert":
		var req alertReq
		if err := json.Unmarshal(body, &req); err != nil {
			return map[string]any{"error": "invalid json"}, http.StatusBadRequest
		}
		status := strings.TrimSpace(req.Status)
		message := strings.TrimSpace(req.Message)
		emotion := strings.ToLower(strings.TrimSpace(req.Emotion))
		if status == "" || message == "" || emotion == "" {
			return map[string]any{"error": "status, message, and emotion are required"}, http.StatusBadRequest
		}
		if utf8.RuneCountInString(status) > maxAlertStatusRunes ||
			utf8.RuneCountInString(message) > maxAlertMessageRunes ||
			utf8.RuneCountInString(emotion) > maxAlertEmotionRunes {
			return map[string]any{"error": "alert fields exceed allowed length"}, http.StatusBadRequest
		}
		msg := protocol.AlertMessage{
			Type:    "alert",
			Status:  status,
			Message: message,
			Emotion: emotion,
		}
		tr, code, err := a.sendDeviceControl(ctx, deviceID, "alert", msg)
		if err != nil {
			return map[string]any{"error": err.Error()}, code
		}
		return map[string]any{"ok": true, "delivered": true, "transport": tr}, http.StatusOK

	case "system":
		var req systemReq
		if err := json.Unmarshal(body, &req); err != nil {
			return map[string]any{"error": "invalid json"}, http.StatusBadRequest
		}
		if req.Command != "reboot" {
			return map[string]any{"error": "unsupported system command (only \"reboot\" is allowed)"}, http.StatusBadRequest
		}
		msg := protocol.SystemMessage{Type: "system", Command: "reboot"}
		tr, code, err := a.sendDeviceControl(ctx, deviceID, "system", msg)
		if err != nil {
			return map[string]any{"error": err.Error()}, code
		}
		return map[string]any{"ok": true, "delivered": true, "transport": tr}, http.StatusOK

	case "custom":
		var req customReq
		if err := json.Unmarshal(body, &req); err != nil {
			return map[string]any{"error": "invalid json"}, http.StatusBadRequest
		}
		if len(req.Payload) > maxCustomPayloadSize {
			return map[string]any{"error": "custom payload exceeds 16 KiB limit"}, http.StatusRequestEntityTooLarge
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(req.Payload, &obj); err != nil || obj == nil {
			return map[string]any{"error": "custom payload must be a JSON object"}, http.StatusBadRequest
		}
		msg := protocol.CustomMessage{Type: "custom", Payload: req.Payload}
		tr, code, err := a.sendDeviceControl(ctx, deviceID, "custom", msg)
		if err != nil {
			return map[string]any{"error": err.Error()}, code
		}
		return map[string]any{"ok": true, "delivered": true, "transport": tr}, http.StatusOK

	case "emotion":
		var req emotionReq
		if err := json.Unmarshal(body, &req); err != nil {
			return map[string]any{"error": "invalid json"}, http.StatusBadRequest
		}
		em, ok := dialog.NormalizeEmotion(req.Emotion)
		if !ok {
			return map[string]any{"error": "unknown canonical emotion"}, http.StatusBadRequest
		}
		msg := protocol.LLMMessage{Type: "llm", Emotion: em, Text: dialog.EmotionEmoji(em)}
		tr, code, err := a.sendDeviceControl(ctx, deviceID, "emotion", msg)
		if err != nil {
			return map[string]any{"error": err.Error()}, code
		}
		return map[string]any{"ok": true, "delivered": true, "transport": tr}, http.StatusOK

	default:
		return map[string]any{"error": "unknown device command"}, http.StatusNotFound
	}
}

func (a *App) handleDeviceNotify(ctx context.Context, deviceID, reqHost string, body []byte) (any, int) {
	deps, release := a.prov.Acquire()
	defer release()
	if !deps.Cfg.Notify.Enabled {
		return map[string]any{"error": "notify is disabled"}, http.StatusBadRequest
	}

	var req notifyReq
	if err := json.Unmarshal(body, &req); err != nil {
		return map[string]any{"error": "invalid json"}, http.StatusBadRequest
	}
	hasURL := strings.TrimSpace(req.AudioURL) != ""
	hasText := strings.TrimSpace(req.Text) != ""
	if hasURL == hasText {
		return map[string]any{"error": "exactly one of audio_url or text is required"}, http.StatusBadRequest
	}

	var audioURL string
	var subtitles []protocol.NotifySubtitle
	var expiresAt string

	if hasURL {
		if _, err := netguard.ParseURL(strings.TrimSpace(req.AudioURL)); err != nil {
			return map[string]any{"error": "invalid audio_url: " + err.Error()}, http.StatusBadRequest
		}
		audioURL = strings.TrimSpace(req.AudioURL)
		for _, sub := range req.Subtitles {
			if sub.StartMS == nil || *sub.StartMS < 0 || *sub.StartMS > int64(^uint32(0)) || strings.TrimSpace(sub.Text) == "" {
				return map[string]any{"error": "invalid subtitle entry"}, http.StatusBadRequest
			}
			subtitles = append(subtitles, protocol.NotifySubtitle{StartMS: uint32(*sub.StartMS), Text: sub.Text})
		}
		if !a.hasDeliveryChannel(deviceID) {
			a.obs.RecordDeviceCommand(deviceID, "notify", "", "error", "offline")
			return map[string]any{"error": "device is offline"}, http.StatusNotFound
		}
		if a.isDeviceBusyForNotify(deviceID) && !req.Force {
			a.obs.RecordDeviceCommand(deviceID, "notify", "", "error", "busy")
			return map[string]any{"error": "device is busy in active audio turn", "busy": true}, http.StatusConflict
		}
	} else {
		if len(req.Subtitles) > 0 {
			return map[string]any{"error": "subtitles cannot be combined with text"}, http.StatusBadRequest
		}
		text := strings.TrimSpace(req.Text)
		if utf8.RuneCountInString(text) > maxNotifyTextRunes {
			return map[string]any{"error": "notify text exceeds 1000 characters"}, http.StatusBadRequest
		}
		if !a.hasDeliveryChannel(deviceID) {
			a.obs.RecordDeviceCommand(deviceID, "notify", "", "error", "offline")
			return map[string]any{"error": "device is offline"}, http.StatusNotFound
		}
		if a.isDeviceBusyForNotify(deviceID) && !req.Force {
			a.obs.RecordDeviceCommand(deviceID, "notify", "", "error", "busy")
			return map[string]any{"error": "device is busy in active audio turn", "busy": true}, http.StatusConflict
		}
		baseURL := strings.TrimRight(strings.TrimSpace(deps.Cfg.Server.PublicHTTPURL), "/")
		if baseURL == "" {
			validHost, ok := validateReqHost(reqHost)
			if !ok {
				return map[string]any{"error": "invalid request host and server.public_http_url is not set"}, http.StatusBadRequest
			}
			baseURL = "http://" + validHost
		}
		select {
		case a.notifySem <- struct{}{}:
			defer func() { <-a.notifySem }()
		default:
			return map[string]any{"error": "too many concurrent notify syntheses"}, http.StatusTooManyRequests
		}

		oggBytes, builtSubs, code, errMsg := a.synthesizeNotifyOgg(ctx, deps, text)
		if code != 0 {
			return map[string]any{"error": errMsg}, code
		}
		if int64(len(oggBytes)) > deps.Cfg.Notify.MaxClipBytes {
			return map[string]any{"error": "generated clip exceeds notify.max_clip_bytes"}, http.StatusRequestEntityTooLarge
		}
		if a.isDeviceBusyForNotify(deviceID) && !req.Force {
			a.obs.RecordDeviceCommand(deviceID, "notify", "", "error", "busy")
			return map[string]any{"error": "device is busy in active audio turn", "busy": true}, http.StatusConflict
		}
		tok, exp, err := a.notifyStore.Put(oggBytes)
		if err != nil {
			return map[string]any{"error": "failed to store notify clip"}, http.StatusInternalServerError
		}
		audioURL = baseURL + "/xiaozhi/notify/" + tok + ".ogg"
		subtitles = builtSubs
		expiresAt = exp.UTC().Format(time.RFC3339)
	}

	msg := protocol.NotifyMessage{
		Type:      "notify",
		AudioURL:  audioURL,
		Subtitles: subtitles,
	}
	wasBusy := a.isDeviceBusyForNotify(deviceID)
	if wasBusy && !req.Force {
		a.obs.RecordDeviceCommand(deviceID, "notify", "", "error", "busy")
		return map[string]any{"error": "device is busy in active audio turn", "busy": true}, http.StatusConflict
	}
	tr, code, err := a.sendDeviceControl(ctx, deviceID, "notify", msg)
	if err != nil {
		return map[string]any{"error": err.Error()}, code
	}
	resp := map[string]any{
		"ok":        true,
		"delivered": true,
		"transport": tr,
		"audio_url": audioURL,
	}
	if expiresAt != "" {
		resp["expires_at"] = expiresAt
	}
	if wasBusy && req.Force {
		resp["warning"] = "device was busy; firmware may drop notify outside idle state"
	}
	return resp, http.StatusOK
}

func (a *App) synthesizeNotifyOgg(ctx context.Context, deps *xruntime.Deps, text string) ([]byte, []protocol.NotifySubtitle, int, string) {
	outSR := deps.Cfg.Notify.SampleRate
	if outSR != 16000 && outSR != 24000 {
		outSR = 16000
	}
	const frameDurMS = 60
	frameSamples := outSR * frameDurMS / 1000
	ttsTimeout := deps.Cfg.Chat.TTSTimeout.D()
	if ttsTimeout <= 0 {
		ttsTimeout = 30 * time.Second
	}
	overallTimeout := ttsTimeout * 2
	if overallTimeout < 60*time.Second {
		overallTimeout = 60 * time.Second
	}
	overallCtx, overallCancel := context.WithTimeout(ctx, overallTimeout)
	defer overallCancel()

	enc, err := audio.NewOpusEncoderWithConfig(audio.EncoderConfig{
		SampleRate:    outSR,
		FrameDuration: frameDurMS,
		Bitrate:       0,
	})
	if err != nil {
		return nil, nil, http.StatusInternalServerError, "failed to initialize opus encoder"
	}
	writer := audio.NewOggOpusWriter(outSR)

	splitter := dialog.NewSplitter()
	sents := splitter.Feed(text)
	if rem := splitter.Flush(); rem != "" {
		sents = append(sents, rem)
	}

	var subtitles []protocol.NotifySubtitle
	var currentSamples int64
	for _, sent := range sents {
		speakText := dialog.CleanForTTS(sent)
		if speakText == "" {
			continue
		}
		tctx, cancel := context.WithTimeout(overallCtx, ttsTimeout)
		res, err := deps.TTS.Synthesize(tctx, speakText)
		cancel()
		if err != nil {
			a.logger.Warn("notify tts synthesis failed", "err", err)
			return nil, nil, http.StatusBadGateway, "tts synthesis failed"
		}
		if len(res.PCM) == 0 {
			continue
		}
		pcm := res.PCM
		if res.SampleRate != outSR {
			if outSR == 16000 && res.SampleRate == 24000 {
				pcm = audio.Resample16k(pcm, res.SampleRate)
			} else {
				pcm = audio.Resample(pcm, res.SampleRate, outSR)
			}
		}
		if len(pcm) == 0 {
			continue
		}
		if rem := len(pcm) % frameSamples; rem != 0 {
			padded := make([]int16, len(pcm)+(frameSamples-rem))
			copy(padded, pcm)
			pcm = padded
		}
		startMS := uint32(currentSamples * 1000 / int64(outSR))
		subtitles = append(subtitles, protocol.NotifySubtitle{StartMS: startMS, Text: speakText})
		for i := 0; i+frameSamples <= len(pcm); i += frameSamples {
			pkt, err := enc.Encode(pcm[i : i+frameSamples])
			if err != nil {
				return nil, nil, http.StatusInternalServerError, "opus encode failed"
			}
			if err := writer.WritePacket(pkt, frameDurMS); err != nil {
				return nil, nil, http.StatusInternalServerError, "ogg mux failed"
			}
		}
		currentSamples += int64(len(pcm))
	}
	oggBytes, err := writer.Close()
	if err != nil {
		return nil, nil, http.StatusBadGateway, "no speakable audio generated"
	}
	return oggBytes, subtitles, 0, ""
}
