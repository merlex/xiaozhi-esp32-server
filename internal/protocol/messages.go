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
	UDP         *UDPInfo        `json:"udp,omitempty"`
}

// TTSMessage is a server->device tts state notification.
type TTSMessage struct {
	Type      string `json:"type"`
	State     string `json:"state"`
	SessionID string `json:"session_id"`
	Text      string `json:"text,omitempty"`
}

// STTMessage is a server->device recognized text notification.
type STTMessage struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	SessionID string `json:"session_id"`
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
	HasUDPProbe bool
	UDPProbe    bool
	HasAEC      bool
	AEC         bool
	HasMCP      bool
	MCP         bool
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
		var b bool
		if err := json.Unmarshal(v, &b); err != nil {
			return f, fmt.Errorf("features.udp_probe must be a boolean")
		}
		trimmed := string(bytes.TrimSpace(v))
		if trimmed != "true" && trimmed != "false" {
			return f, fmt.Errorf("features.udp_probe must be a boolean")
		}
		f.HasUDPProbe = true
		f.UDPProbe = b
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
	return f
}
