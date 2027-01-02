package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
)

const (
	// Audio pipeline constants (xioazhi-esp32 protocol).
	FrameDurationMS  = 60
	SampleRate       = 16000
	Channels         = 1
	SamplesPerFrame  = SampleRate * FrameDurationMS / 1000 // 960
	BytesPerPCMFrame = SamplesPerFrame * 2                 // 1920

	OpusMaxFrameBytes = 8 * 1024
	PCMMaxFrameBytes  = 32000 // upstream connection.py:413-429
	MaxJSONBytes      = 64 * 1024

	WSHelloVersion   = 1
	MQTTHelloVersion = 3
)

// AudioParams is the negotiated audio format block.
type AudioParams struct {
	Format        string `json:"format"`
	SampleRate    int    `json:"sample_rate"`
	Channels      int    `json:"channels"`
	FrameDuration int    `json:"frame_duration"`
}

// DefaultAudioParams is the server output format (16 kHz, mono, 60 ms).
func DefaultAudioParams(format string) *AudioParams {
	return &AudioParams{Format: format, SampleRate: SampleRate, Channels: Channels, FrameDuration: FrameDurationMS}
}

// AudioParamsFor builds negotiated audio parameters for the given format/rate/frame duration.
func AudioParamsFor(format string, sampleRate, frameDurMS int) *AudioParams {
	return &AudioParams{Format: format, SampleRate: sampleRate, Channels: Channels, FrameDuration: frameDurMS}
}

// ValidWSVersion reports whether v is a supported WebSocket protocol version (1|2|3).
func ValidWSVersion(v int) bool { return v == 1 || v == 2 || v == 3 }

// ValidSampleRate reports whether rate is a supported output sample rate (16000|24000).
func ValidSampleRate(rate int) bool { return rate == 16000 || rate == 24000 }

// ValidFrameDuration reports whether ms is a supported output frame duration (20|40|60).
func ValidFrameDuration(ms int) bool { return ms == 20 || ms == 40 || ms == 60 }

// UDPInfo is the udp block of the MQTT hello reply.
type UDPInfo struct {
	Server     string `json:"server"`
	Port       int    `json:"port"`
	Encryption string `json:"encryption"`
	Key        string `json:"key"`
	Nonce      string `json:"nonce"`
}

// Hello is used for both directions of the hello handshake.
type Hello struct {
	Type        string          `json:"type"`
	Version     int             `json:"version"`
	Transport   string          `json:"transport,omitempty"`
	SessionID   string          `json:"session_id,omitempty"`
	AudioParams *AudioParams    `json:"audio_params,omitempty"`
	Features    json.RawMessage `json:"features,omitempty"`
	TextFont    json.RawMessage `json:"text_font,omitempty"`
	UDP         *UDPInfo        `json:"udp,omitempty"`
}

// TTSMessage is a server->device tts state notification.
type TTSMessage struct {
	Type      string     `json:"type"`
	State     string     `json:"state"`
	SessionID string     `json:"session_id"`
	Text      string     `json:"text,omitempty"`
	GlyphPush *GlyphPush `json:"glyph_push,omitempty"`
}

// STTMessage is a server->device recognized text notification.
type STTMessage struct {
	Type      string     `json:"type"`
	Text      string     `json:"text"`
	SessionID string     `json:"session_id"`
	GlyphPush *GlyphPush `json:"glyph_push,omitempty"`
}

// LLMMessage is a server->device emotion notification.
type LLMMessage struct {
	Type      string `json:"type"`
	Emotion   string `json:"emotion"`
	Text      string `json:"text,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// AlertMessage is a server->device alert popup with sound.
type AlertMessage struct {
	Type      string `json:"type"`
	Status    string `json:"status"`
	Message   string `json:"message"`
	Emotion   string `json:"emotion"`
	SessionID string `json:"session_id,omitempty"`
}

// SystemMessage is a server->device system command ("reboot").
type SystemMessage struct {
	Type      string `json:"type"`
	Command   string `json:"command"`
	SessionID string `json:"session_id,omitempty"`
}

// CustomMessage is a server->device arbitrary JSON object payload.
type CustomMessage struct {
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	SessionID string          `json:"session_id,omitempty"`
}

// NotifySubtitle is a timed subtitle cue inside NotifyMessage.
type NotifySubtitle struct {
	StartMS uint32 `json:"start_ms"`
	Text    string `json:"text"`
}

// NotifyMessage is a server->device asynchronous voice notification.
type NotifyMessage struct {
	Type      string           `json:"type"`
	AudioURL  string           `json:"audio_url"`
	Subtitles []NotifySubtitle `json:"subtitles,omitempty"`
}

// AbortMessage is a device->server turn abort message.
type AbortMessage struct {
	Type      string `json:"type"`
	Reason    string `json:"reason,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// TextFont describes the client's built-in font for glyph_push.
type TextFont struct {
	Bundle  string `json:"bundle"`
	Charset string `json:"charset"`
	Size    int    `json:"size"`
	BPP     int    `json:"bpp"`
}

// GlyphItem is a single rasterized glyph inside GlyphPush.
type GlyphItem struct {
	Codepoint uint32 `json:"codepoint"`
	AdvW      uint32 `json:"adv_w"`
	BoxW      uint16 `json:"box_w"`
	BoxH      uint16 `json:"box_h"`
	OfsX      int16  `json:"ofs_x"`
	OfsY      int16  `json:"ofs_y"`
	Bitmap    string `json:"bitmap"`
}

// GlyphPush carries dynamic font glyph bitmaps in stt / tts.sentence_start.
type GlyphPush struct {
	V      int         `json:"v"`
	Bundle string      `json:"bundle"`
	Size   int         `json:"size"`
	BPP    int         `json:"bpp"`
	Glyphs []GlyphItem `json:"glyphs"`
}

// ParseTextFont leniently extracts and validates hello.text_font.
// Invalid or incomplete values return (nil, false) so ParseHello never fails on them.
func ParseTextFont(raw json.RawMessage) (*TextFont, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var tf TextFont
	if err := json.Unmarshal(raw, &tf); err != nil {
		return nil, false
	}
	if tf.Bundle == "" || (tf.Charset != "basic" && tf.Charset != "common") || tf.Size <= 0 || (tf.BPP != 1 && tf.BPP != 4) {
		return nil, false
	}
	return &tf, true
}

// PongMessage is a response to ping.
type PongMessage struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
}

// ErrorMessage is an out-of-band protocol error notification.
type ErrorMessage struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// ListenMessage is a device->server listening state notification.
type ListenMessage struct {
	Type  string `json:"type"`
	State string `json:"state"`
	Mode  string `json:"mode,omitempty"`
	Text  string `json:"text,omitempty"`
}

// MCPMessage wraps a JSON-RPC 2.0 MCP payload exchanged over WS/MQTT control messages.
type MCPMessage struct {
	Type      string          `json:"type"`
	SessionID string          `json:"session_id,omitempty"`
	Payload   json.RawMessage `json:"payload"`
}

// ParseHello decodes a hello message.
func ParseHello(data []byte) (*Hello, error) {
	var h Hello
	if err := json.Unmarshal(data, &h); err != nil {
		return nil, fmt.Errorf("parse hello: %w", err)
	}
	if h.Type != "hello" {
		return nil, fmt.Errorf("unexpected message type %q", h.Type)
	}
	return &h, nil
}

// Features holds the parsed features object of a hello message.
type Features struct {
	HasUDPProbe    bool
	UDPProbe       bool
	HasAEC         bool
	AEC            bool
	HasMCP         bool
	MCP            bool
	HasMCP20260728 bool
	MCP20260728    bool
	HasGlyphPush   bool
	GlyphPush      bool
}

func parseStrictBool(raw json.RawMessage, field string) (bool, error) {
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false, fmt.Errorf("features.%s must be a boolean", field)
	}
	trimmed := string(bytes.TrimSpace(raw))
	if trimmed != "true" && trimmed != "false" {
		return false, fmt.Errorf("features.%s must be a boolean", field)
	}
	return b, nil
}

// ParseMQTTFeatures strictly validates hello.features per R13 / gateway app.js:1022-1033.
func ParseMQTTFeatures(raw json.RawMessage) (Features, error) {
	var f Features
	if len(raw) == 0 {
		return f, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return f, fmt.Errorf("features must be an object")
	}
	if v, ok := obj["udp_probe"]; ok {
		b, err := parseStrictBool(v, "udp_probe")
		if err != nil {
			return f, err
		}
		f.HasUDPProbe = true
		f.UDPProbe = b
	}
	if v, ok := obj["glyph_push"]; ok {
		b, err := parseStrictBool(v, "glyph_push")
		if err != nil {
			return f, err
		}
		f.HasGlyphPush = true
		f.GlyphPush = b
	}
	if v, ok := obj["aec"]; ok {
		var b bool
		if err := json.Unmarshal(v, &b); err == nil {
			f.HasAEC = true
			f.AEC = b
		}
	}
	if v, ok := obj["mcp"]; ok {
		var b bool
		if err := json.Unmarshal(v, &b); err == nil {
			f.HasMCP = true
			f.MCP = b
		}
	}
	if v, ok := obj["mcp_20260728"]; ok {
		var b bool
		if err := json.Unmarshal(v, &b); err == nil {
			f.HasMCP20260728 = true
			f.MCP20260728 = b
		}
	}
	return f, nil
}

// ParseWSFeatures leniently extracts features from a WebSocket hello (invalid → zero value).
func ParseWSFeatures(raw json.RawMessage) Features {
	var f Features
	if len(raw) == 0 {
		return f
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return f
	}
	if v, ok := obj["aec"]; ok {
		var b bool
		if err := json.Unmarshal(v, &b); err == nil {
			f.HasAEC = true
			f.AEC = b
		}
	}
	if v, ok := obj["mcp"]; ok {
		var b bool
		if err := json.Unmarshal(v, &b); err == nil {
			f.HasMCP = true
			f.MCP = b
		}
	}
	if v, ok := obj["mcp_20260728"]; ok {
		var b bool
		if err := json.Unmarshal(v, &b); err == nil {
			f.HasMCP20260728 = true
			f.MCP20260728 = b
		}
	}
	if v, ok := obj["glyph_push"]; ok {
		if b, err := parseStrictBool(v, "glyph_push"); err == nil {
			f.HasGlyphPush = true
			f.GlyphPush = b
		}
	}
	return f
}
