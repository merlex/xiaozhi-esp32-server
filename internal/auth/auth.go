package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Manager implements the upstream WebSocket HMAC token (core/auth.py):
// token = base64url_nopad(HMAC-SHA256(secret, client_id|device_id|ts)) + "." + ts.
type Manager struct {
	secret string
	expire time.Duration
}

func NewManager(secret string, expire time.Duration) *Manager {
	if expire <= 0 {
		expire = 30 * 24 * time.Hour
	}
	return &Manager{secret: secret, expire: expire}
}

func (m *Manager) sign(content string) string {
	mac := hmac.New(sha256.New, []byte(m.secret))
	mac.Write([]byte(content))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// GenerateToken issues a token for clientID/deviceID at the current time.
func (m *Manager) GenerateToken(clientID, deviceID string) string {
	ts := time.Now().Unix()
	return m.sign(fmt.Sprintf("%s|%s|%d", clientID, deviceID, ts)) + "." + strconv.FormatInt(ts, 10)
}

// VerifyToken checks the signature and expiry of a token.
func (m *Manager) VerifyToken(token, clientID, deviceID string) bool {
	sigPart, tsPart, ok := strings.Cut(token, ".")
	if !ok || sigPart == "" || tsPart == "" {
		return false
	}
	ts, err := strconv.ParseInt(tsPart, 10, 64)
	if err != nil {
		return false
	}
	if time.Since(time.Unix(ts, 0)) > m.expire {
		return false
	}
	expected := m.sign(fmt.Sprintf("%s|%s|%d", clientID, deviceID, ts))
	return hmac.Equal([]byte(sigPart), []byte(expected))
}

// SignMQTTPassword returns StdEncoding Base64 of HMAC-SHA256(key, clientID+"|"+username).
// Mirrors upstream generate_password_signature (ota_handler.py:105-125) and
// gateway mqtt_config_v2.js:6-19.
func SignMQTTPassword(signatureKey, clientID, username string) string {
	mac := hmac.New(sha256.New, []byte(signatureKey))
	mac.Write([]byte(clientID + "|" + username))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// VerifyMQTTPassword checks the MQTT password signature in constant time.
func VerifyMQTTPassword(signatureKey, clientID, username, password string) bool {
	expected := SignMQTTPassword(signatureKey, clientID, username)
	return hmac.Equal([]byte(expected), []byte(password))
}
