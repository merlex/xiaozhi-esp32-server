package protocol

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// OTAServerTime is the server_time block of the OTA response.
type OTAServerTime struct {
	Timestamp      int64 `json:"timestamp"`
	TimezoneOffset int   `json:"timezone_offset"`
}

// OTAFirmware is the firmware block of the OTA response.
type OTAFirmware struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	Force   int    `json:"force,omitempty"`
}

// OTAActivation is the activation block returned for unactivated devices.
type OTAActivation struct {
	Code      string `json:"code,omitempty"`
	Message   string `json:"message"`
	Challenge string `json:"challenge,omitempty"`
	TimeoutMS int    `json:"timeout_ms,omitempty"`
}

// OTAWebsocket is the websocket block of the OTA response.
type OTAWebsocket struct {
	URL     string `json:"url"`
	Token   string `json:"token"`
	Version int    `json:"version,omitempty"`
}

// OTAMQTT is the mqtt block of the OTA response.
type OTAMQTT struct {
	Endpoint       string `json:"endpoint"`
	ClientID       string `json:"client_id"`
	Username       string `json:"username"`
	Password       string `json:"password"`
	PublishTopic   string `json:"publish_topic"`
	SubscribeTopic string `json:"subscribe_topic"`
}

// OTAResponse is the POST /xiaozhi/ota/ response.
type OTAResponse struct {
	ServerTime OTAServerTime  `json:"server_time"`
	Activation *OTAActivation `json:"activation,omitempty"`
	Firmware   OTAFirmware    `json:"firmware"`
	Websocket  *OTAWebsocket  `json:"websocket,omitempty"`
	MQTT       *OTAMQTT       `json:"mqtt,omitempty"`
}

// OTAApplication describes the running firmware reported in an OTA request.
type OTAApplication struct {
	Name        string `json:"name,omitempty"`
	Version     string `json:"version,omitempty"`
	CompileTime string `json:"compile_time,omitempty"`
	IDFVersion  string `json:"idf_version,omitempty"`
	ELFSHA256   string `json:"elf_sha256,omitempty"`
}

// OTAPartitionRef identifies the currently running OTA partition label.
type OTAPartitionRef struct {
	Label string `json:"label,omitempty"`
}

// OTABoard describes board metadata reported in an OTA request.
type OTABoard struct {
	Type    string `json:"type,omitempty"`
	Name    string `json:"name,omitempty"`
	SSID    string `json:"ssid,omitempty"`
	RSSI    int    `json:"rssi,omitempty"`
	Channel int    `json:"channel,omitempty"`
	IP      string `json:"ip,omitempty"`
	MAC     string `json:"mac,omitempty"`
}

// OTADisplay describes display dimensions reported in an OTA request.
type OTADisplay struct {
	Width      int  `json:"width,omitempty"`
	Height     int  `json:"height,omitempty"`
	Monochrome bool `json:"monochrome,omitempty"`
}

// OTAPartition is one entry in partition_table of an OTA request.
type OTAPartition struct {
	Label   string `json:"label"`
	Type    int    `json:"type"`
	Subtype int    `json:"subtype"`
	Address uint32 `json:"address"`
	Size    uint32 `json:"size"`
}

// OTAProtocolFeatures carries client protocol feature flags announced in OTA.
type OTAProtocolFeatures struct {
	MCP20260728 *bool `json:"mcp_20260728,omitempty"`
}

// OTAProtocol wraps protocol capabilities reported in an OTA request.
type OTAProtocol struct {
	Features *OTAProtocolFeatures `json:"features,omitempty"`
}

// OTARequest is the (optional) JSON body of an OTA request.
type OTARequest struct {
	Version             int              `json:"version,omitempty"`
	Language            string           `json:"language,omitempty"`
	FlashSize           uint64           `json:"flash_size,omitempty"`
	MinimumFreeHeapSize json.RawMessage  `json:"minimum_free_heap_size,omitempty"`
	MACAddress          string           `json:"mac_address,omitempty"`
	UUID                string           `json:"uuid,omitempty"`
	ChipModelName       string           `json:"chip_model_name,omitempty"`
	Application         *OTAApplication  `json:"application,omitempty"`
	OTA                 *OTAPartitionRef `json:"ota,omitempty"`
	Board               *OTABoard        `json:"board,omitempty"`
	Display             *OTADisplay      `json:"display,omitempty"`
	PartitionTable      []OTAPartition   `json:"partition_table,omitempty"`
	Protocol            *OTAProtocol     `json:"protocol,omitempty"`
	Model               string           `json:"model,omitempty"`
}

// MinimumFreeHeapBytes tolerantly parses minimum_free_heap_size from either a JSON number or string.
func (r *OTARequest) MinimumFreeHeapBytes() uint64 {
	if r == nil {
		return 0
	}
	raw := bytes.TrimSpace(r.MinimumFreeHeapSize)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0
		}
		v, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return 0
		}
		return v
	}
	v, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// OTAActivateRequest is the flat JSON body sent by ESP32 v2 devices to POST /xiaozhi/ota/activate.
type OTAActivateRequest struct {
	Algorithm    string `json:"algorithm"`
	SerialNumber string `json:"serial_number"`
	Challenge    string `json:"challenge"`
	HMAC         string `json:"hmac"`
}
