package protocol

import (
	"encoding/json"
	"testing"
)

func TestOTARequestExtendedParsing(t *testing.T) {
	rawStr := `{
		"version": 2,
		"language": "ru-RU",
		"flash_size": 16777216,
		"minimum_free_heap_size": "214560",
		"mac_address": "aa:bb:cc:dd:ee:ff",
		"uuid": "uuid-1",
		"chip_model_name": "esp32s3",
		"application": {
			"name": "xiaozhi",
			"version": "1.6.2",
			"compile_time": "Jan 2 2027",
			"idf_version": "v6.0.1",
			"elf_sha256": "deadbeef"
		},
		"ota": {"label": "ota_0"},
		"board": {"type": "bread-compact-wifi", "name": "bread-compact-wifi"},
		"partition_table": [
			{"label": "ota_0", "type": 0, "subtype": 16, "address": 131072, "size": 4194304},
			{"label": "ota_1", "type": 0, "subtype": 17, "address": 4325376, "size": 4194304},
			{"label": "assets", "type": 1, "subtype": 130, "address": 8519680, "size": 2097152}
		],
		"protocol": {"features": {"mcp_20260728": false}}
	}`
	var req OTARequest
	if err := json.Unmarshal([]byte(rawStr), &req); err != nil {
		t.Fatalf("unmarshal string heap: %v", err)
	}
	if got := req.MinimumFreeHeapBytes(); got != 214560 {
		t.Fatalf("heap = %d, want 214560", got)
	}
	if req.Protocol == nil || req.Protocol.Features == nil || req.Protocol.Features.MCP20260728 == nil || *req.Protocol.Features.MCP20260728 {
		t.Fatalf("expected explicit mcp_20260728=false, got %+v", req.Protocol)
	}

	rawNum := `{"minimum_free_heap_size": 123456}`
	var reqNum OTARequest
	if err := json.Unmarshal([]byte(rawNum), &reqNum); err != nil {
		t.Fatalf("unmarshal numeric heap: %v", err)
	}
	if got := reqNum.MinimumFreeHeapBytes(); got != 123456 {
		t.Fatalf("numeric heap = %d, want 123456", got)
	}
}
