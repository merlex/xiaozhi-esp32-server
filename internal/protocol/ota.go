package protocol

// OTAServerTime is the server_time block of the OTA response.
type OTAServerTime struct {
	Timestamp      int64 `json:"timestamp"`
	TimezoneOffset int   `json:"timezone_offset"`
}

// OTAFirmware is the firmware block of the OTA response.
type OTAFirmware struct {
	Version string `json:"version"`
	URL     string `json:"url"`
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
	ServerTime OTAServerTime `json:"server_time"`
	Firmware   OTAFirmware   `json:"firmware"`
	Websocket  *OTAWebsocket `json:"websocket,omitempty"`
	MQTT       *OTAMQTT      `json:"mqtt,omitempty"`
}

// OTARequest is the (optional) JSON body of an OTA request.
type OTARequest struct {
	Board *struct {
		Type string `json:"type"`
	} `json:"board"`
	Application *struct {
		Version string `json:"version"`
	} `json:"application"`
	Model string `json:"model"`
}
