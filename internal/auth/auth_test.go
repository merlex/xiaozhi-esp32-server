package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strconv"
	"testing"
	"time"
)

func TestTokenGenerateVerify(t *testing.T) {
	m := NewManager("topsecret", 30*24*time.Hour)
	tok := m.GenerateToken("client-1", "device-1")
	if !m.VerifyToken(tok, "client-1", "device-1") {
		t.Fatal("valid token rejected")
	}
	if m.VerifyToken(tok, "client-2", "device-1") {
		t.Fatal("wrong client accepted")
	}
	if m.VerifyToken(tok, "client-1", "device-2") {
		t.Fatal("wrong device accepted")
	}
	if m.VerifyToken(tok+"x", "client-1", "device-1") {
		t.Fatal("tampered token accepted")
	}
	if m.VerifyToken("no-dot", "client-1", "device-1") {
		t.Fatal("malformed token accepted")
	}
	m2 := NewManager("othersecret", time.Hour)
	if m2.VerifyToken(tok, "client-1", "device-1") {
		t.Fatal("token from another secret accepted")
	}
}

func TestTokenExpired(t *testing.T) {
	m := NewManager("topsecret", time.Minute)
	oldTs := time.Now().Add(-2 * time.Minute).Unix()
	sig := m.sign(fmt.Sprintf("c|d|%d", oldTs))
	expired := sig + "." + strconv.FormatInt(oldTs, 10)
	if m.VerifyToken(expired, "c", "d") {
		t.Fatal("expired token accepted")
	}
	// Exact upstream format check (base64url without padding + "." + ts).
	m3 := NewManager("s3", time.Hour)
	mac := hmac.New(sha256.New, []byte("s3"))
	mac.Write([]byte("cl|dev|1700000000"))
	wantSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if m3.sign("cl|dev|1700000000") != wantSig {
		t.Fatal("signature format differs from upstream")
	}
}

func TestMQTTPasswordSignature(t *testing.T) {
	key := "secret-key"
	clientID := "GID_dev@@@11_22_33@@@11_22_33"
	username := "eyJpcCI6InVua25vd24ifQ=="
	// Expected value computed independently with Python hmac/base64.
	want := "DQoDGe83G9vGqC9ntde9YvpinFCiCXeXP9nPxwocO98="
	if got := SignMQTTPassword(key, clientID, username); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if !VerifyMQTTPassword(key, clientID, username, want) {
		t.Fatal("valid password rejected")
	}
	if VerifyMQTTPassword(key, clientID, username, "bad") {
		t.Fatal("invalid password accepted")
	}
	if VerifyMQTTPassword("other", clientID, username, want) {
		t.Fatal("password accepted with wrong key")
	}
}
