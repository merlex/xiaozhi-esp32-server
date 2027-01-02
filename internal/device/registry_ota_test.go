package device

import (
	"path/filepath"
	"testing"
)

func TestObserveOTAPatchPreservesHelloCapabilities(t *testing.T) {
	r := NewRegistry(filepath.Join(t.TempDir(), "reg.json"))
	mcp2026 := true
	r.ObserveHelloPatch("aa:bb:cc:dd:ee:01", HelloPatch{
		Transport:   "ws",
		MCP20260728: &mcp2026,
	})
	before, ok := r.Get("aa:bb:cc:dd:ee:01")
	if !ok {
		t.Fatal("device missing after hello")
	}

	r.ObserveOTAPatch("aa:bb:cc:dd:ee:01", OTAPatch{
		Addr:                "10.0.0.9",
		BoardModel:          "esp32s3-box",
		FirmwareVersion:     "1.5.0",
		Language:            "ru-RU",
		ChipModel:           "esp32s3",
		FlashSize:           16 << 20,
		OTAPartitionSize:    4 << 20,
		AssetsPartitionSize: 2 << 20,
		RunningPartition:    "ota_0",
		ELFSHA256:           "ABCDEF",
		ActivationVersion:   2,
		SerialNumber:        "SN-123",
		ClientID:            "cid-1",
		HasMCP20260728:      true,
		MCP20260728:         false,
	})
	after, ok := r.Get("aa:bb:cc:dd:ee:01")
	if !ok {
		t.Fatal("device missing after ota")
	}
	if after.HelloUpdatedAt != before.HelloUpdatedAt {
		t.Fatalf("HelloUpdatedAt changed: %d -> %d", before.HelloUpdatedAt, after.HelloUpdatedAt)
	}
	if after.Capabilities == nil || !after.Capabilities.MCP20260728 {
		t.Fatalf("Capabilities.MCP20260728 overwritten: %+v", after.Capabilities)
	}
	if !after.OTAHasMCP20260728 || after.OTAMCP20260728 {
		t.Fatalf("unexpected OTA MCP hint: has=%v val=%v", after.OTAHasMCP20260728, after.OTAMCP20260728)
	}
	if after.ELFSHA256 != "abcdef" {
		t.Fatalf("ELFSHA256 = %q, want lowercase abcdef", after.ELFSHA256)
	}
	if after.OTAPartitionSize != 4<<20 || after.AssetsPartitionSize != 2<<20 {
		t.Fatalf("partition sizes mismatch: ota=%d assets=%d", after.OTAPartitionSize, after.AssetsPartitionSize)
	}

	// Second OTA without protocol.features clears OTA hint, keeps non-empty metadata.
	r.ObserveOTAPatch("aa:bb:cc:dd:ee:01", OTAPatch{Addr: "10.0.0.10"})
	after2, _ := r.Get("aa:bb:cc:dd:ee:01")
	if after2.OTAHasMCP20260728 || after2.OTAMCP20260728 {
		t.Fatalf("expected OTA MCP hint cleared, got has=%v val=%v", after2.OTAHasMCP20260728, after2.OTAMCP20260728)
	}
	if after2.BoardModel != "esp32s3-box" || after2.Language != "ru-RU" || after2.SerialNumber != "SN-123" {
		t.Fatalf("existing metadata lost: %+v", after2)
	}
	r.Flush()
}
