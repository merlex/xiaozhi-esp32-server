// Package ota provides persistent device activation (v1 6-digit code and v2
// eFuse HMAC-SHA256 challenge-response), firmware release management, and
// streaming firmware/asset hosting for xiaozhi-esp32 devices.
package ota

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
)

const (
	// MaxURLLength matches Ota::kMaxUrlLength (main/ota.h:18).
	MaxURLLength = 255
	// MaxRateLimitEntries bounds the activation failure rate-limiter map.
	MaxRateLimitEntries = 4096
	// MaxActivateFailuresPerMin is the per-(ip, device_id) threshold before returning 429.
	MaxActivateFailuresPerMin = 20
)

var (
	ErrNotFound         = errors.New("ota: not found")
	ErrConflict         = errors.New("ota: conflict")
	ErrUnauthorized     = errors.New("ota: unauthorized")
	ErrForbidden        = errors.New("ota: forbidden")
	ErrBadRequest       = errors.New("ota: bad request")
	ErrTooLarge         = errors.New("ota: file too large")
	ErrInsufficientDisk = errors.New("ota: storage quota exceeded")
	ErrTooManyRequests  = errors.New("ota: too many requests")

	hex32BinRe = regexp.MustCompile(`^[0-9a-f]{32}\.bin$`)
	hex64Re    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// PendingActivation holds an active code/challenge waiting for confirmation.
type PendingActivation struct {
	DeviceID          string `json:"device_id"`
	Code              string `json:"code,omitempty"`
	Challenge         string `json:"challenge"`
	ActivationVersion int    `json:"activation_version"`
	SerialNumber      string `json:"serial_number,omitempty"`
	Language          string `json:"language,omitempty"`
	V2Verified        bool   `json:"v2_verified,omitempty"`
	CreatedAt         int64  `json:"created_at"`
	ExpiresAt         int64  `json:"expires_at"`
}

// ActivatedDevice records an activated device.
type ActivatedDevice struct {
	DeviceID          string `json:"device_id"`
	Method            string `json:"method"` // code | hmac_auto | strict_v2
	ActivationVersion int    `json:"activation_version,omitempty"`
	SerialNumber      string `json:"serial_number,omitempty"`
	V2Verified        bool   `json:"v2_verified,omitempty"`
	ActivatedAt       int64  `json:"activated_at"`
}

// V2KeyEntry stores a per-serial 32-byte eFuse HMAC_KEY0 (never exposed in API).
type V2KeyEntry struct {
	SerialNumber string `json:"serial_number"`
	KeyHex       string `json:"key_hex"`
	UpdatedAt    int64  `json:"updated_at"`
}

// V2KeyView is the secret-free Admin API representation of a v2 key.
type V2KeyView struct {
	SerialNumber string `json:"serial_number"`
	UpdatedAt    int64  `json:"updated_at"`
}

// FirmwareEntry stores metadata for an uploaded ESP-IDF firmware binary.
type FirmwareEntry struct {
	ID          string `json:"id"`
	BoardModel  string `json:"board_model"`
	ChipModel   string `json:"chip_model,omitempty"`
	Version     string `json:"version"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	ELFSHA256   string `json:"elf_sha256"`
	ProjectName string `json:"project_name,omitempty"`
	IDFVersion  string `json:"idf_version,omitempty"`
	Status      string `json:"status"` // draft | active
	Notes       string `json:"notes,omitempty"`
	CreatedAt   int64  `json:"created_at"`
}

// AssetEntry stores metadata for an uploaded assets bundle binary.
type AssetEntry struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	BoardModel string `json:"board_model,omitempty"`
	Format     string `json:"format"` // lvgl | bundlefs | raw
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	ChecksumOK bool   `json:"checksum_ok"`
	Warning    string `json:"warning,omitempty"`
	Notes      string `json:"notes,omitempty"`
	CreatedAt  int64  `json:"created_at"`
}

// DeviceTarget assigns a specific firmware release to one device with optional one-shot force.
type DeviceTarget struct {
	FirmwareID string `json:"firmware_id"`
	Version    string `json:"version"`
	ELFSHA256  string `json:"elf_sha256,omitempty"`
	Force      bool   `json:"force"`
	OfferedAt  int64  `json:"offered_at,omitempty"`
	UpdatedAt  int64  `json:"updated_at"`
}

type activationsFile struct {
	Pending   map[string]*PendingActivation `json:"pending"`
	Activated map[string]*ActivatedDevice   `json:"activated"`
}

type v2KeysFile struct {
	Keys map[string]*V2KeyEntry `json:"keys"`
}

type catalogFile struct {
	Firmware      map[string]*FirmwareEntry `json:"firmware"`
	Assets        map[string]*AssetEntry    `json:"assets"`
	DeviceTargets map[string]*DeviceTarget  `json:"device_targets"`
}

type rateEntry struct {
	failures []int64
	lastSeen int64
}

// Manager owns persistent activation state, v2 keys, and the firmware/asset catalog.
// It is created once per App lifetime and reads dynamic config via cfgFn on every call.
type Manager struct {
	dir   string
	cfgFn func() config.OTAConfig
	nowFn func() time.Time

	mu      sync.Mutex
	pending map[string]*PendingActivation
	active  map[string]*ActivatedDevice
	v2Keys  map[string]*V2KeyEntry
	fw      map[string]*FirmwareEntry
	assets  map[string]*AssetEntry
	targets map[string]*DeviceTarget
	rates   map[string]*rateEntry
}

// NewManager initializes the OTA storage directory and loads persisted state.
func NewManager(dir string, cfgFn func() config.OTAConfig) (*Manager, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		dir = "data/ota"
	}
	if err := os.MkdirAll(filepath.Join(dir, "firmware"), 0o755); err != nil {
		return nil, fmt.Errorf("create ota firmware dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		return nil, fmt.Errorf("create ota assets dir: %w", err)
	}
	m := &Manager{
		dir:     dir,
		cfgFn:   cfgFn,
		nowFn:   time.Now,
		pending: map[string]*PendingActivation{},
		active:  map[string]*ActivatedDevice{},
		v2Keys:  map[string]*V2KeyEntry{},
		fw:      map[string]*FirmwareEntry{},
		assets:  map[string]*AssetEntry{},
		targets: map[string]*DeviceTarget{},
		rates:   map[string]*rateEntry{},
	}
	if err := m.load(); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Manager) cfg() config.OTAConfig {
	if m.cfgFn == nil {
		return config.Default().OTA
	}
	return m.cfgFn()
}

func (m *Manager) now() time.Time {
	if m.nowFn == nil {
		return time.Now()
	}
	return m.nowFn()
}

func (m *Manager) activationsPath() string { return filepath.Join(m.dir, "activations.json") }
func (m *Manager) v2KeysPath() string      { return filepath.Join(m.dir, "v2_keys.json") }
func (m *Manager) catalogPath() string     { return filepath.Join(m.dir, "catalog.json") }
func (m *Manager) firmwareDir() string     { return filepath.Join(m.dir, "firmware") }
func (m *Manager) assetsDir() string       { return filepath.Join(m.dir, "assets") }

func (m *Manager) load() error {
	var af activationsFile
	if err := readJSONFile(m.activationsPath(), &af); err != nil {
		return fmt.Errorf("load activations: %w", err)
	}
	if af.Pending != nil {
		m.pending = af.Pending
	}
	if af.Activated != nil {
		m.active = af.Activated
	}

	var kf v2KeysFile
	if err := readJSONFile(m.v2KeysPath(), &kf); err != nil {
		return fmt.Errorf("load v2_keys: %w", err)
	}
	if kf.Keys != nil {
		m.v2Keys = kf.Keys
	}

	var cf catalogFile
	if err := readJSONFile(m.catalogPath(), &cf); err != nil {
		return fmt.Errorf("load catalog: %w", err)
	}
	if cf.Firmware != nil {
		m.fw = cf.Firmware
	}
	if cf.Assets != nil {
		m.assets = cf.Assets
	}
	if cf.DeviceTargets != nil {
		m.targets = cf.DeviceTargets
	}
	return nil
}

func readJSONFile(path string, dst any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func writeJSONAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".ota-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := f.Write(b); err != nil {
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		cleanup()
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

func (m *Manager) saveActivationsLocked() error {
	return writeJSONAtomic(m.activationsPath(), activationsFile{
		Pending:   m.pending,
		Activated: m.active,
	})
}

func (m *Manager) saveV2KeysLocked() error {
	return writeJSONAtomic(m.v2KeysPath(), v2KeysFile{Keys: m.v2Keys})
}

func (m *Manager) saveCatalogLocked() error {
	return writeJSONAtomic(m.catalogPath(), catalogFile{
		Firmware:      m.fw,
		Assets:        m.assets,
		DeviceTargets: m.targets,
	})
}

func normDev(id string) string {
	return sessionreg.NormalizeDeviceID(id)
}

func randomHex16() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func randomUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func random6Digits() (string, error) {
	var out [6]byte
	for i := range out {
		var buf [1]byte
		for {
			if _, err := rand.Read(buf[:]); err != nil {
				return "", err
			}
			// Rejection sample to avoid modulo bias.
			if buf[0] < 250 {
				out[i] = '0' + (buf[0] % 10)
				break
			}
		}
	}
	return string(out[:]), nil
}

// Counts returns lightweight summary counts for GET /admin/api/status.
func (m *Manager) Counts() (pending, activated, firmware, assets int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prunePendingLocked(m.now().UnixMilli())
	return len(m.pending), len(m.active), len(m.fw), len(m.assets)
}

// ActivationStatus returns "activated", "pending", "whitelisted", or "unactivated".
func (m *Manager) ActivationStatus(deviceID string, auth config.AuthConfig) string {
	if auth.HasAllowedDevice(deviceID) {
		return "whitelisted"
	}
	norm := normDev(deviceID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.active[norm]; ok {
		return "activated"
	}
	m.prunePendingLocked(m.now().UnixMilli())
	if _, ok := m.pending[norm]; ok {
		return "pending"
	}
	return "unactivated"
}

// DeviceTargetFor returns a copy of the per-device firmware override, if any.
func (m *Manager) DeviceTargetFor(deviceID string) (*DeviceTarget, bool) {
	norm := normDev(deviceID)
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.targets[norm]
	if !ok || t == nil {
		return nil, false
	}
	cp := *t
	return &cp, true
}

func (m *Manager) checkStorageQuotaLocked(additional int64) error {
	limit := m.cfg().MaxStorageBytes
	if limit <= 0 {
		return nil
	}
	var used int64
	for _, f := range m.fw {
		used += f.Size
	}
	for _, a := range m.assets {
		used += a.Size
	}
	if used+additional > limit {
		return ErrInsufficientDisk
	}
	return nil
}

func isValidBinFilename(name string) bool {
	return hex32BinRe.MatchString(name)
}
