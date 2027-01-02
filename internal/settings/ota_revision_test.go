package settings

import (
	"testing"
)

func TestComputeRevisionChangesOnOTAMasterKeyEnv(t *testing.T) {
	basePath, _ := setupBase(t, "")

	t.Setenv("XIAOZHI_OTA_HMAC_MASTER_KEY", "master-key-one")
	loaded1, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded1.EnvLocked["ota.activation.hmac_master_key"] {
		t.Fatal("expected ota.activation.hmac_master_key env locked")
	}
	meta := loaded1.Provenance["ota.activation.hmac_master_key"]
	if meta.Origin != "env" || !meta.EnvLocked || meta.SecretSet == nil || !*meta.SecretSet {
		t.Fatalf("unexpected provenance for master key: %+v", meta)
	}
	if got := loaded1.Provenance["ota.storage_dir"].Applicability; got != "restart_required" {
		t.Fatalf("ota.storage_dir applicability = %q, want restart_required", got)
	}
	if got := loaded1.Provenance["ota.activation.mode"].Applicability; got != "immediate_global" {
		t.Fatalf("ota.activation.mode applicability = %q, want immediate_global", got)
	}

	t.Setenv("XIAOZHI_OTA_HMAC_MASTER_KEY", "master-key-two")
	loaded2, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded1.Revision == loaded2.Revision {
		t.Fatalf("expected revision to change when XIAOZHI_OTA_HMAC_MASTER_KEY changes (both %q)", loaded1.Revision)
	}
}
