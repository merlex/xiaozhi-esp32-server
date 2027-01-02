package device

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// AudioMeta stores negotiated audio parameters (never raw hello payloads).
type AudioMeta struct {
	Format        string `json:"format,omitempty"`
	SampleRate    int    `json:"sample_rate,omitempty"`
	Channels      int    `json:"channels,omitempty"`
	FrameDuration int    `json:"frame_duration,omitempty"`
}

// CapabilitiesMeta stores observed device feature flags.
type CapabilitiesMeta struct {
	AEC                bool   `json:"aec"`
	MCP                bool   `json:"mcp"`
	MCP20260728        bool   `json:"mcp_20260728,omitempty"`
	MCPProtocolVersion string `json:"mcp_protocol_version,omitempty"`
	VisionCapable      bool   `json:"vision_capable,omitempty"`
	UDPProbe           bool   `json:"udp_probe"`
	GlyphPush          bool   `json:"glyph_push,omitempty"`
}

// TextFontMeta stores the device's built-in font parameters reported in hello.text_font.
type TextFontMeta struct {
	Bundle  string `json:"bundle"`
	Charset string `json:"charset"`
	Size    int    `json:"size"`
	BPP     int    `json:"bpp"`
}

// Info describes a known device.
type Info struct {
	DeviceID            string            `json:"device_id"`
	LastSeen            int64             `json:"last_seen"`
	Sessions            int               `json:"sessions"`
	LastAddr            string            `json:"last_addr,omitempty"`
	BoardModel          string            `json:"board_model,omitempty"`
	FirmwareVersion     string            `json:"firmware_version,omitempty"`
	OTAUpdatedAt        int64             `json:"ota_updated_at,omitempty"`
	OTASource           string            `json:"ota_source,omitempty"`
	Language            string            `json:"language,omitempty"`
	ChipModel           string            `json:"chip_model,omitempty"`
	FlashSize           uint64            `json:"flash_size,omitempty"`
	OTAPartitionSize    uint64            `json:"ota_partition_size,omitempty"`
	AssetsPartitionSize uint64            `json:"assets_partition_size,omitempty"`
	RunningPartition    string            `json:"running_partition,omitempty"`
	ELFSHA256           string            `json:"elf_sha256,omitempty"`
	ActivationVersion   int               `json:"activation_version,omitempty"`
	SerialNumber        string            `json:"serial_number,omitempty"`
	ClientID            string            `json:"client_id,omitempty"`
	OTAHasMCP20260728   bool              `json:"ota_has_mcp_20260728,omitempty"`
	OTAMCP20260728      bool              `json:"ota_mcp_20260728,omitempty"`
	LastTransport       string            `json:"last_transport,omitempty"`
	WSProtocolVersion   int               `json:"ws_protocol_version,omitempty"`
	LastSessionAt       int64             `json:"last_session_at,omitempty"`
	LastRevision        string            `json:"last_revision,omitempty"`
	AudioParams         *AudioMeta        `json:"audio_params,omitempty"`
	Capabilities        *CapabilitiesMeta `json:"capabilities,omitempty"`
	TextFont            *TextFontMeta     `json:"text_font,omitempty"`
	HelloUpdatedAt      int64             `json:"hello_updated_at,omitempty"`
}

const activityFlushInterval = 10 * time.Second

// Registry is a small JSON-backed device registry with non-blocking async persistence.
type Registry struct {
	path        string
	mu          sync.Mutex
	data        map[string]*Info
	dirty       bool
	urgent      bool
	flushing    bool
	flushDone   chan struct{} // closed strictly after flushAsync finishes and releases writeMu
	lastAttempt time.Time
	writeMu     sync.Mutex
}

func NewRegistry(path string) *Registry {
	r := &Registry{path: path, data: map[string]*Info{}}
	r.load()
	return r
}

func (r *Registry) load() {
	if r.path == "" {
		return
	}
	raw, err := os.ReadFile(r.path)
	if err != nil {
		return
	}
	var m map[string]*Info
	if err := json.Unmarshal(raw, &m); err == nil && m != nil {
		for k, v := range m {
			if v == nil {
				delete(m, k)
				continue
			}
			if v.DeviceID == "" {
				v.DeviceID = k
			}
		}
		r.data = m
	}
}

func writeRegistryFile(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".registry-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (r *Registry) scheduleFlushLocked(urgent bool) {
	if r.path == "" {
		return
	}
	if urgent {
		r.urgent = true
	}
	if r.flushing {
		return
	}
	done := make(chan struct{})
	r.flushing = true
	r.flushDone = done
	r.lastAttempt = time.Now()
	go r.flushAsync(done)
}

func (r *Registry) waitAsyncFlush() {
	r.mu.Lock()
	done := r.flushDone
	r.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (r *Registry) flushAsync(done chan struct{}) {
	// Register close(done) before locking writeMu so deferred calls execute as:
	// writeMu.Unlock() -> close(done).
	defer close(done)
	r.writeMu.Lock()
	defer r.writeMu.Unlock()

	for {
		r.mu.Lock()
		if !r.dirty || r.path == "" {
			r.dirty = false
			r.urgent = false
			r.flushing = false
			r.flushDone = nil
			r.mu.Unlock()
			return
		}
		path := r.path
		b, err := json.MarshalIndent(r.data, "", "  ")
		if err != nil {
			r.flushing = false
			r.flushDone = nil
			r.lastAttempt = time.Now()
			r.mu.Unlock()
			return
		}
		r.dirty = false
		r.urgent = false
		r.lastAttempt = time.Now()
		r.mu.Unlock()

		if err := writeRegistryFile(path, b); err != nil {
			r.mu.Lock()
			r.dirty = true
			r.urgent = false
			r.lastAttempt = time.Now()
			r.flushing = false
			r.flushDone = nil
			r.mu.Unlock()
			return
		}

		r.mu.Lock()
		if !r.dirty || !r.urgent {
			r.flushing = false
			r.flushDone = nil
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
	}
}

func normalizeDeviceID(id string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(id), ":", "_"))
}

func (r *Registry) lookupKeyLocked(deviceID string) (string, *Info, bool) {
	if v, ok := r.data[deviceID]; ok && v != nil {
		return deviceID, v, true
	}
	norm := normalizeDeviceID(deviceID)
	for k, v := range r.data {
		if v != nil && normalizeDeviceID(k) == norm {
			return k, v, true
		}
	}
	return deviceID, nil, false
}

func (r *Registry) ensureLocked(deviceID string) *Info {
	if _, info, ok := r.lookupKeyLocked(deviceID); ok {
		return info
	}
	info := &Info{DeviceID: deviceID}
	r.data[deviceID] = info
	return info
}

// ObserveMQTTOnline records an idle MQTT P2P subscription without incrementing Sessions.
func (r *Registry) ObserveMQTTOnline(deviceID, addr string) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return
	}
	now := time.Now().UnixMilli()
	r.mu.Lock()
	defer r.mu.Unlock()
	info := r.ensureLocked(deviceID)
	info.LastSeen = now
	if a := strings.TrimSpace(addr); a != "" {
		info.LastAddr = a
	}
	if info.LastTransport == "" {
		info.LastTransport = "mqtt"
	}
	r.dirty = true
	r.scheduleFlushLocked(false)
}

// OTAPatch carries metadata extracted from an OTA request.
// Omitted (empty/zero) fields never overwrite previously known values,
// except OTAHasMCP20260728/OTAMCP20260728 which always reflect the latest OTA request.
type OTAPatch struct {
	Addr                string
	BoardModel          string
	FirmwareVersion     string
	Language            string
	ChipModel           string
	FlashSize           uint64
	OTAPartitionSize    uint64
	AssetsPartitionSize uint64
	RunningPartition    string
	ELFSHA256           string
	ActivationVersion   int
	SerialNumber        string
	ClientID            string
	HasMCP20260728      bool
	MCP20260728         bool
}

// ObserveOTA records metadata actually supplied in an OTA request without
// incrementing the session counter or overwriting existing values with blanks.
func (r *Registry) ObserveOTA(deviceID, addr, model, version string) {
	r.ObserveOTAPatch(deviceID, OTAPatch{
		Addr:            addr,
		BoardModel:      model,
		FirmwareVersion: version,
	})
}

// ObserveOTAPatch merges OTA metadata into the device record without modifying
// Capabilities.MCP20260728 or HelloUpdatedAt.
func (r *Registry) ObserveOTAPatch(deviceID string, patch OTAPatch) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return
	}
	now := time.Now().UnixMilli()
	r.mu.Lock()
	defer r.mu.Unlock()
	info := r.ensureLocked(deviceID)
	info.LastSeen = now
	if a := strings.TrimSpace(patch.Addr); a != "" {
		info.LastAddr = a
	}
	if m := strings.TrimSpace(patch.BoardModel); m != "" {
		info.BoardModel = m
	}
	if v := strings.TrimSpace(patch.FirmwareVersion); v != "" {
		info.FirmwareVersion = v
	}
	if l := strings.TrimSpace(patch.Language); l != "" {
		info.Language = l
	}
	if cm := strings.TrimSpace(patch.ChipModel); cm != "" {
		info.ChipModel = cm
	}
	if patch.FlashSize > 0 {
		info.FlashSize = patch.FlashSize
	}
	if patch.OTAPartitionSize > 0 {
		info.OTAPartitionSize = patch.OTAPartitionSize
	}
	if patch.AssetsPartitionSize > 0 {
		info.AssetsPartitionSize = patch.AssetsPartitionSize
	}
	if rp := strings.TrimSpace(patch.RunningPartition); rp != "" {
		info.RunningPartition = rp
	}
	if es := strings.ToLower(strings.TrimSpace(patch.ELFSHA256)); es != "" {
		info.ELFSHA256 = es
	}
	if patch.ActivationVersion > 0 {
		info.ActivationVersion = patch.ActivationVersion
	}
	if sn := strings.TrimSpace(patch.SerialNumber); sn != "" {
		info.SerialNumber = sn
	}
	if cid := strings.TrimSpace(patch.ClientID); cid != "" {
		info.ClientID = cid
	}
	info.OTAHasMCP20260728 = patch.HasMCP20260728
	if patch.HasMCP20260728 {
		info.OTAMCP20260728 = patch.MCP20260728
	} else {
		info.OTAMCP20260728 = false
	}
	info.OTAUpdatedAt = now
	info.OTASource = "ota"
	r.dirty = true
	r.scheduleFlushLocked(true)
}

// Touch records a device session connection (backward-compatible wrapper).
func (r *Registry) Touch(deviceID, addr string) {
	r.TouchSession(deviceID, addr, "", "")
}

// TouchSession records a new device session connection, incrementing Sessions.
func (r *Registry) TouchSession(deviceID, addr, transport, revision string) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return
	}
	now := time.Now().UnixMilli()
	r.mu.Lock()
	defer r.mu.Unlock()
	info := r.ensureLocked(deviceID)
	info.LastSeen = now
	info.LastSessionAt = now
	info.Sessions++
	if a := strings.TrimSpace(addr); a != "" {
		info.LastAddr = a
	}
	if t := strings.TrimSpace(transport); t != "" {
		info.LastTransport = t
	}
	if rev := strings.TrimSpace(revision); rev != "" {
		info.LastRevision = rev
	}
	r.dirty = true
	r.scheduleFlushLocked(true)
}

// HelloPatch carries only the metadata fields actually present in a hello handshake.
// Omitted (nil/zero) fields never overwrite previously known device characteristics.
type HelloPatch struct {
	Transport         string
	WSProtocolVersion *int
	Audio             *AudioMeta
	AEC               *bool
	MCP               *bool
	MCP20260728       *bool
	UDPProbe          *bool
	GlyphPush         *bool
	TextFont          *TextFontMeta
	ClearTextFont     bool
}

// ObserveHello records normalized audio params and capability flags from a hello handshake.
func (r *Registry) ObserveHello(deviceID, transport string, audio *AudioMeta, caps CapabilitiesMeta) {
	aec, mcp, probe := caps.AEC, caps.MCP, caps.UDPProbe
	r.ObserveHelloPatch(deviceID, HelloPatch{
		Transport: transport,
		Audio:     audio,
		AEC:       &aec,
		MCP:       &mcp,
		UDPProbe:  &probe,
	})
}

// ObserveHelloPatch merges only explicitly supplied hello metadata into the device record.
func (r *Registry) ObserveHelloPatch(deviceID string, patch HelloPatch) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return
	}
	now := time.Now().UnixMilli()
	r.mu.Lock()
	defer r.mu.Unlock()
	info := r.ensureLocked(deviceID)
	info.LastSeen = now
	if t := strings.TrimSpace(patch.Transport); t != "" {
		info.LastTransport = t
	}
	updatedMeta := false
	if patch.WSProtocolVersion != nil && *patch.WSProtocolVersion > 0 {
		info.WSProtocolVersion = *patch.WSProtocolVersion
		updatedMeta = true
	}
	if patch.Audio != nil {
		if info.AudioParams == nil {
			info.AudioParams = &AudioMeta{}
		}
		if f := strings.TrimSpace(patch.Audio.Format); f != "" {
			info.AudioParams.Format = f
			updatedMeta = true
		}
		if patch.Audio.SampleRate > 0 {
			info.AudioParams.SampleRate = patch.Audio.SampleRate
			updatedMeta = true
		}
		if patch.Audio.Channels > 0 {
			info.AudioParams.Channels = patch.Audio.Channels
			updatedMeta = true
		}
		if patch.Audio.FrameDuration > 0 {
			info.AudioParams.FrameDuration = patch.Audio.FrameDuration
			updatedMeta = true
		}
	}
	if patch.AEC != nil || patch.MCP != nil || patch.MCP20260728 != nil || patch.UDPProbe != nil || patch.GlyphPush != nil {
		if info.Capabilities == nil {
			info.Capabilities = &CapabilitiesMeta{}
		}
		if patch.AEC != nil {
			info.Capabilities.AEC = *patch.AEC
			updatedMeta = true
		}
		if patch.MCP != nil {
			info.Capabilities.MCP = *patch.MCP
			updatedMeta = true
		}
		if patch.MCP20260728 != nil {
			info.Capabilities.MCP20260728 = *patch.MCP20260728
			updatedMeta = true
		}
		if patch.UDPProbe != nil {
			info.Capabilities.UDPProbe = *patch.UDPProbe
			updatedMeta = true
		}
		if patch.GlyphPush != nil {
			info.Capabilities.GlyphPush = *patch.GlyphPush
			updatedMeta = true
		}
	}
	if patch.ClearTextFont {
		info.TextFont = nil
		updatedMeta = true
	} else if patch.TextFont != nil {
		tf := *patch.TextFont
		info.TextFont = &tf
		updatedMeta = true
	}
	if updatedMeta {
		info.HelloUpdatedAt = now
	}
	r.dirty = true
	r.scheduleFlushLocked(true)
}

// ObserveMCPInfo records the negotiated MCP protocol revision and whether the
// device advertised the vision capability during discovery.
func (r *Registry) ObserveMCPInfo(deviceID, protocolVersion string, visionCapable bool) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return
	}
	now := time.Now().UnixMilli()
	r.mu.Lock()
	defer r.mu.Unlock()
	info := r.ensureLocked(deviceID)
	if info.Capabilities == nil {
		info.Capabilities = &CapabilitiesMeta{}
	}
	changed := false
	if pv := strings.TrimSpace(protocolVersion); pv != "" && info.Capabilities.MCPProtocolVersion != pv {
		info.Capabilities.MCPProtocolVersion = pv
		changed = true
	}
	if info.Capabilities.VisionCapable != visionCapable {
		info.Capabilities.VisionCapable = visionCapable
		changed = true
	}
	if !changed {
		return
	}
	info.HelloUpdatedAt = now
	r.dirty = true
	r.scheduleFlushLocked(true)
}

// UpdateActivity updates LastSeen in memory and schedules a throttled async disk flush.
func (r *Registry) UpdateActivity(deviceID string) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	info, ok := r.data[deviceID]
	if !ok {
		_, info, ok = r.lookupKeyLocked(deviceID)
		if !ok {
			return
		}
	}
	info.LastSeen = now.UnixMilli()
	r.dirty = true
	if r.path != "" && !r.flushing && (r.lastAttempt.IsZero() || now.Sub(r.lastAttempt) >= activityFlushInterval) {
		r.scheduleFlushLocked(false)
	}
}

// Flush waits for any in-flight async flush and synchronously persists pending updates to disk.
func (r *Registry) Flush() {
	r.waitAsyncFlush()
	r.writeMu.Lock()
	defer r.writeMu.Unlock()

	r.mu.Lock()
	if !r.dirty || r.path == "" {
		r.mu.Unlock()
		return
	}
	path := r.path
	b, err := json.MarshalIndent(r.data, "", "  ")
	if err != nil {
		r.mu.Unlock()
		return
	}
	r.dirty = false
	r.urgent = false
	r.lastAttempt = time.Now()
	r.mu.Unlock()

	if err := writeRegistryFile(path, b); err != nil {
		r.mu.Lock()
		r.dirty = true
		r.lastAttempt = time.Now()
		r.mu.Unlock()
	}
}

func cloneInfo(v *Info) Info {
	cp := *v
	if v.AudioParams != nil {
		a := *v.AudioParams
		cp.AudioParams = &a
	}
	if v.Capabilities != nil {
		c := *v.Capabilities
		cp.Capabilities = &c
	}
	if v.TextFont != nil {
		tf := *v.TextFont
		cp.TextFont = &tf
	}
	return cp
}

// Get returns a copy of the device info for deviceID (normalizing ":" and "_").
func (r *Registry) Get(deviceID string) (Info, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, v, ok := r.lookupKeyLocked(deviceID)
	if !ok || v == nil {
		return Info{}, false
	}
	return cloneInfo(v), true
}

// List returns known devices sorted by last seen (newest first).
func (r *Registry) List() []Info {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Info, 0, len(r.data))
	for _, v := range r.data {
		if v == nil {
			continue
		}
		out = append(out, cloneInfo(v))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen > out[j].LastSeen })
	return out
}
