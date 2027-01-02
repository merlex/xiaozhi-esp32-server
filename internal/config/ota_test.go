package config

import (
	"testing"
	"time"
)

func TestOTAConfigDefaultsValidationAndMasking(t *testing.T) {
	c := Default()
	if c.OTA.StorageDir != "data/ota" {
		t.Fatalf("StorageDir = %q", c.OTA.StorageDir)
	}
	if !c.OTA.Activation.EnforceTransport {
		t.Fatal("expected EnforceTransport default true")
	}
	if c.OTA.Activation.Mode != "code" {
		t.Fatalf("Mode = %q", c.OTA.Activation.Mode)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("default validate failed: %v", err)
	}

	c.OTA.Activation.Mode = "invalid"
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for invalid ota.activation.mode")
	}
	c.OTA.Activation.Mode = "strict_v2"
	c.OTA.Activation.CodeTTL = Duration(10 * time.Second)
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for code_ttl < 30s")
	}
	c.OTA.Activation.CodeTTL = Duration(5 * time.Minute)
	c.OTA.MaxFirmwareBytes = 1024
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for max_firmware_bytes < 64 KiB")
	}
	c.OTA.MaxFirmwareBytes = 8 << 20
	c.OTA.MaxStorageBytes = 4 << 20
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for max_storage_bytes < max_firmware_bytes")
	}
	c.OTA.MaxStorageBytes = 64 << 20
	c.OTA.Activation.HMACMasterKey = "super-secret-master"
	if err := c.Validate(); err != nil {
		t.Fatalf("valid OTA config rejected: %v", err)
	}
	masked := c.Masked()
	otaMap, _ := masked["ota"].(map[string]any)
	actMap, _ := otaMap["activation"].(map[string]any)
	if got := actMap["hmac_master_key"]; got != "***" {
		t.Fatalf("hmac_master_key not masked: %v", got)
	}

	// Normalized HasAllowedDevice
	auth := AuthConfig{AllowedDevices: []string{"AA:BB:CC:DD:EE:FF"}}
	if !auth.HasAllowedDevice("aa_bb_cc_dd_ee_ff") || !auth.HasAllowedDevice("aa:bb:cc:dd:ee:ff") {
		t.Fatal("HasAllowedDevice failed to normalize case and separators")
	}
	if auth.HasAllowedDevice("11:22:33:44:55:66") {
		t.Fatal("unexpected match for non-whitelisted device")
	}
}

func TestOTAEnvOverride(t *testing.T) {
	t.Setenv("XIAOZHI_OTA_HMAC_MASTER_KEY", "env-master-key")
	c := Default()
	locked := ApplyEnv(c)
	if !locked["ota.activation.hmac_master_key"] {
		t.Fatal("expected ota.activation.hmac_master_key env lock")
	}
	if c.OTA.Activation.HMACMasterKey != "env-master-key" {
		t.Fatalf("got %q", c.OTA.Activation.HMACMasterKey)
	}
}
