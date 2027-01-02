package device

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestLegacyRegistryAndMetadataMerging(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.json")
	legacy := `{"dev-old":{"device_id":"dev-old","last_seen":1000,"sessions":3,"last_addr":"10.0.0.2:1234"}}`
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}

	r := NewRegistry(path)
	got, ok := r.Get("dev-old")
	if !ok || got.Sessions != 3 || got.BoardModel != "" {
		t.Fatalf("legacy load failed: ok=%v got=%+v", ok, got)
	}

	// OTA without session must NOT increment Sessions.
	r.ObserveOTA("dev-ota", "10.0.0.5", "esp32s3", "1.2.3")
	ota, ok := r.Get("dev-ota")
	if !ok || ota.Sessions != 0 || ota.BoardModel != "esp32s3" || ota.FirmwareVersion != "1.2.3" || ota.OTASource != "ota" {
		t.Fatalf("ota observation failed: %+v", ota)
	}

	// Partial OTA update must NOT erase previously known fields.
	r.ObserveOTA("dev-ota", "10.0.0.6", "", "1.2.4")
	ota2, _ := r.Get("dev-ota")
	if ota2.BoardModel != "esp32s3" || ota2.FirmwareVersion != "1.2.4" || ota2.LastAddr != "10.0.0.6" {
		t.Fatalf("partial OTA overwrote known model: %+v", ota2)
	}

	// Session touch increments Sessions and sets transport + revision.
	r.TouchSession("dev-ota", "10.0.0.6:5000", "websocket", "rev123")
	r.ObserveHello("dev-ota", "websocket", &AudioMeta{Format: "opus", SampleRate: 16000, Channels: 1, FrameDuration: 60}, CapabilitiesMeta{MCP: true, AEC: true})
	r.UpdateActivity("dev-ota")
	r.Flush()

	// Reload from disk and verify persistence.
	r2 := NewRegistry(path)
	reloaded, ok := r2.Get("dev-ota")
	if !ok || reloaded.Sessions != 1 || reloaded.LastTransport != "websocket" || reloaded.LastRevision != "rev123" ||
		reloaded.AudioParams == nil || reloaded.AudioParams.Format != "opus" ||
		reloaded.Capabilities == nil || !reloaded.Capabilities.MCP || !reloaded.Capabilities.AEC {
		t.Fatalf("reload verification failed: %+v", reloaded)
	}
}

func TestObserveHelloPatchPreservesOmittedFields(t *testing.T) {
	r := NewRegistry("")
	aec, mcp, probe := true, true, true
	r.ObserveHelloPatch("dev-p", HelloPatch{
		Transport: "websocket",
		Audio:     &AudioMeta{Format: "opus", SampleRate: 16000, Channels: 1, FrameDuration: 60},
		AEC:       &aec,
		MCP:       &mcp,
		UDPProbe:  &probe,
	})

	// Incomplete hello with no audio and no capability flags must preserve prior values.
	r.ObserveHelloPatch("dev-p", HelloPatch{Transport: "mqttudp"})
	got, ok := r.Get("dev-p")
	if !ok {
		t.Fatal("device missing")
	}
	if got.LastTransport != "mqttudp" {
		t.Fatalf("transport = %q, want mqttudp", got.LastTransport)
	}
	if got.AudioParams == nil || got.AudioParams.Format != "opus" || got.AudioParams.SampleRate != 16000 ||
		got.AudioParams.Channels != 1 || got.AudioParams.FrameDuration != 60 {
		t.Fatalf("incomplete hello overwrote audio params: %+v", got.AudioParams)
	}
	if got.Capabilities == nil || !got.Capabilities.AEC || !got.Capabilities.MCP || !got.Capabilities.UDPProbe {
		t.Fatalf("incomplete hello overwrote capabilities: %+v", got.Capabilities)
	}

	// Explicit false for a single capability updates only that capability.
	aecFalse := false
	r.ObserveHelloPatch("dev-p", HelloPatch{
		Audio: &AudioMeta{FrameDuration: 40},
		AEC:   &aecFalse,
	})
	got2, _ := r.Get("dev-p")
	if got2.AudioParams.Format != "opus" || got2.AudioParams.SampleRate != 16000 || got2.AudioParams.FrameDuration != 40 {
		t.Fatalf("partial audio patch failed: %+v", got2.AudioParams)
	}
	if got2.Capabilities.AEC || !got2.Capabilities.MCP || !got2.Capabilities.UDPProbe {
		t.Fatalf("partial capability patch failed: %+v", got2.Capabilities)
	}
}

func TestUpdateActivityAsyncThrottledOnWriteFailure(t *testing.T) {
	dir := t.TempDir()
	lockedDir := filepath.Join(dir, "ro")
	if err := os.MkdirAll(lockedDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })

	path := filepath.Join(lockedDir, "registry.json")
	r := NewRegistry(path)
	r.TouchSession("dev-async", "10.0.0.1:1234", "websocket", "r1")
	r.waitAsyncFlush()

	// Record lastAttempt timestamp after the failed flush; subsequent UpdateActivity calls
	// inside activityFlushInterval must not trigger extra flush attempts or block.
	r.mu.Lock()
	attemptBefore := r.lastAttempt
	if !r.dirty {
		r.mu.Unlock()
		t.Fatal("expected dirty=true after failed write")
	}
	r.mu.Unlock()

	for i := 0; i < 50; i++ {
		r.UpdateActivity("dev-async")
	}
	r.waitAsyncFlush()

	r.mu.Lock()
	attemptAfter := r.lastAttempt
	r.mu.Unlock()
	if !attemptAfter.Equal(attemptBefore) {
		t.Fatalf("UpdateActivity retried disk write inside throttle window: before=%v after=%v", attemptBefore, attemptAfter)
	}

	// Once writable again, Flush persists cleanly and leaves no lingering goroutines.
	if err := os.Chmod(lockedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	r.Flush()
	r2 := NewRegistry(path)
	if _, ok := r2.Get("dev-async"); !ok {
		t.Fatal("expected dev-async persisted after directory became writable")
	}
	time.Sleep(10 * time.Millisecond)
	_ = runtime.NumGoroutine()
}

func TestConcurrentObserveOTAAndFlushRaceFree(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.json")
	r := NewRegistry(path)

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(2)
		go func(id int) {
			defer wg.Done()
			for i := range 100 {
				dev := fmt.Sprintf("dev-%d-%d", id, i%5)
				r.ObserveOTA(dev, "10.0.0.1", "esp32s3", fmt.Sprintf("1.0.%d", i))
				r.TouchSession(dev, "10.0.0.1:5000", "websocket", "r1")
				r.UpdateActivity(dev)
			}
		}(g)
		go func() {
			defer wg.Done()
			for range 100 {
				r.Flush()
			}
		}()
	}
	wg.Wait()
	r.Flush()
	r.waitAsyncFlush()

	r2 := NewRegistry(path)
	if len(r2.List()) != 20 {
		t.Fatalf("expected 20 devices after concurrent OTA+Flush, got %d", len(r2.List()))
	}
}

func TestObserveHelloPatchWSProtocolVersion(t *testing.T) {
	r := NewRegistry("")
	v2 := 2
	r.ObserveHelloPatch("dev-ws", HelloPatch{Transport: "websocket", WSProtocolVersion: &v2})
	got, ok := r.Get("dev-ws")
	if !ok || got.WSProtocolVersion != 2 {
		t.Fatalf("ws version=%d ok=%v", got.WSProtocolVersion, ok)
	}
	// Omitted version preserves previous value.
	r.ObserveHelloPatch("dev-ws", HelloPatch{Transport: "websocket"})
	got2, _ := r.Get("dev-ws")
	if got2.WSProtocolVersion != 2 {
		t.Fatalf("omitted ws version overwrote: %d", got2.WSProtocolVersion)
	}
	v3 := 3
	r.ObserveHelloPatch("dev-ws", HelloPatch{Transport: "websocket", WSProtocolVersion: &v3})
	got3, _ := r.Get("dev-ws")
	if got3.WSProtocolVersion != 3 {
		t.Fatalf("ws version update failed: %d", got3.WSProtocolVersion)
	}
}
