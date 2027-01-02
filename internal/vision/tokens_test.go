package vision

import (
	"crypto/rand"
	"strings"
	"testing"
	"time"
)

func TestTokenManagerIssueVerifyNormalizationAndExpiry(t *testing.T) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	tm, err := NewTokenManagerWithKey(key)
	if err != nil {
		t.Fatal(err)
	}
	tok, exp, err := tm.Issue("AA:BB:CC:DD:EE:FF", time.Minute)
	if err != nil || tok == "" || exp.Before(time.Now()) {
		t.Fatalf("Issue: %q %v %v", tok, exp, err)
	}
	if !tm.Verify("aa_bb_cc_dd_ee_ff", tok) {
		t.Fatal("normalized device id must verify")
	}
	if tm.Verify("aa_bb_cc_dd_ee_00", tok) {
		t.Fatal("token must be bound to device id")
	}
	if tm.Verify("aa:bb:cc:dd:ee:ff", tok+"x") {
		t.Fatal("tampered token must fail")
	}
	if _, _, err := tm.Issue("", time.Minute); err == nil {
		t.Fatal("empty device id must fail")
	}
	short, _, err := tm.Issue("dev", time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if tm.Verify("dev", short) {
		t.Fatal("expired token must fail")
	}
	if !strings.Contains(tok, ".") {
		t.Fatalf("unexpected token format %q", tok)
	}
	other, _ := NewTokenManager()
	if other.Verify("AA:BB:CC:DD:EE:FF", tok) {
		t.Fatal("token must fail with another key")
	}
}
