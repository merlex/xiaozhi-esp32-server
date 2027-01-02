package vision

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
)

// TokenManager issues and verifies short-lived HMAC tokens bound to a device ID.
// The signing key is created once per process and survives config reloads.
type TokenManager struct {
	key [32]byte
}

// NewTokenManager generates a fresh 256-bit random signing key.
func NewTokenManager() (*TokenManager, error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, fmt.Errorf("vision token key: %w", err)
	}
	return &TokenManager{key: key}, nil
}

// NewTokenManagerWithKey creates a manager with a fixed 32-byte key (for tests).
func NewTokenManagerWithKey(key []byte) (*TokenManager, error) {
	if len(key) != 32 {
		return nil, errors.New("vision token key must be 32 bytes")
	}
	tm := &TokenManager{}
	copy(tm.key[:], key)
	return tm, nil
}

// Issue creates a token bound to the normalized device ID and ttl.
func (t *TokenManager) Issue(deviceID string, ttl time.Duration) (string, time.Time, error) {
	if t == nil {
		return "", time.Time{}, errors.New("vision token manager unavailable")
	}
	deviceID = sessionreg.NormalizeDeviceID(deviceID)
	if deviceID == "" {
		return "", time.Time{}, errors.New("device id is required")
	}
	if ttl <= 0 {
		return "", time.Time{}, errors.New("vision token ttl must be positive")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", time.Time{}, err
	}
	exp := time.Now().Add(ttl)
	payload := strconv.FormatInt(exp.UnixMilli(), 10) + "." + hex.EncodeToString(nonce[:])
	sig := t.sign(deviceID, payload)
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(sig), exp, nil
}

func (t *TokenManager) sign(deviceID, payload string) []byte {
	mac := hmac.New(sha256.New, t.key[:])
	_, _ = mac.Write([]byte(deviceID))
	_, _ = mac.Write([]byte("|"))
	_, _ = mac.Write([]byte(payload))
	return mac.Sum(nil)
}

// Verify checks token signature, expiry, and normalized device ID binding.
func (t *TokenManager) Verify(deviceID, token string) bool {
	if t == nil {
		return false
	}
	deviceID = sessionreg.NormalizeDeviceID(deviceID)
	if deviceID == "" || token == "" {
		return false
	}
	i := strings.IndexByte(token, '.')
	if i <= 0 || i == len(token)-1 || strings.IndexByte(token[i+1:], '.') >= 0 {
		return false
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(token[:i])
	if err != nil {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(token[i+1:])
	if err != nil {
		return false
	}
	parts := strings.SplitN(string(payloadRaw), ".", 2)
	if len(parts) != 2 {
		return false
	}
	expMillis, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().UnixMilli() >= expMillis {
		return false
	}
	expected := t.sign(deviceID, string(payloadRaw))
	return hmac.Equal(sig, expected)
}
