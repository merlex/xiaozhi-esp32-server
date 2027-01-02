package ota

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
)

// ActivationOverview is the Admin API view for GET /admin/api/ota/activations.
type ActivationOverview struct {
	Enabled          bool                `json:"enabled"`
	Mode             string              `json:"mode"`
	EnforceTransport bool                `json:"enforce_transport"`
	HasMasterKey     bool                `json:"has_master_key"`
	Pending          []PendingActivation `json:"pending"`
	Activated        []ActivatedDevice   `json:"activated"`
}

// ActivateInput holds validated request data for POST /xiaozhi/ota/activate.
type ActivateInput struct {
	ClientIP          string
	DeviceID          string
	ActivationVersion int
	SerialNumber      string
	Algorithm         string
	PayloadSerial     string
	Challenge         string
	HMAC              string
}

// ActivateResult describes the HTTP status and message to return from /activate.
type ActivateResult struct {
	HTTPStatus int
	Message    string
	ErrCode    string
}

// IsDeviceActivated returns true if the device is activated or present in allowed_devices.
func (m *Manager) IsDeviceActivated(deviceID string, auth config.AuthConfig) bool {
	if auth.HasAllowedDevice(deviceID) {
		return true
	}
	norm := normDev(deviceID)
	if norm == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.active[norm]
	return ok
}

func (m *Manager) prunePendingLocked(nowMS int64) bool {
	changed := false
	for k, p := range m.pending {
		if p == nil || (p.ExpiresAt > 0 && nowMS >= p.ExpiresAt) {
			delete(m.pending, k)
			changed = true
		}
	}
	return changed
}

func (m *Manager) evictOldestPendingLocked() {
	var oldestKey string
	var oldestTime int64
	for k, p := range m.pending {
		if oldestKey == "" || p.CreatedAt < oldestTime {
			oldestKey = k
			oldestTime = p.CreatedAt
		}
	}
	if oldestKey != "" {
		delete(m.pending, oldestKey)
	}
}

func (m *Manager) resolveV2KeyLocked(serial string) ([]byte, bool) {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return nil, false
	}
	if entry, ok := m.v2Keys[serial]; ok && entry != nil {
		raw, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(entry.KeyHex)))
		if err == nil && len(raw) == 32 {
			return raw, true
		}
	}
	master := m.cfg().Activation.HMACMasterKey
	if master != "" {
		mac := hmac.New(sha256.New, []byte(master))
		mac.Write([]byte(serial))
		return mac.Sum(nil), true
	}
	return nil, false
}

func formatActivationMessage(lang, code, tmpl string) string {
	l := strings.ToLower(strings.TrimSpace(lang))
	if tmpl != "" {
		if code != "" {
			return strings.ReplaceAll(tmpl, "{code}", code)
		}
		return strings.TrimSpace(strings.ReplaceAll(tmpl, "{code}", ""))
	}
	if code == "" {
		switch {
		case strings.HasPrefix(l, "ru"):
			return "Устройство ожидает активации"
		case strings.HasPrefix(l, "zh"):
			return "设备等待激活"
		default:
			return "Device is waiting for activation"
		}
	}
	switch {
	case strings.HasPrefix(l, "ru"):
		return "Введите код активации в панели управления: " + code
	case strings.HasPrefix(l, "zh"):
		return "请在管理面板输入激活码: " + code
	default:
		return "Enter the activation code in the admin panel: " + code
	}
}

func (m *Manager) uniquePendingCodeLocked() (string, error) {
	for i := 0; i < 32; i++ {
		code, err := random6Digits()
		if err != nil {
			return "", err
		}
		used := false
		for _, p := range m.pending {
			if p != nil && p.Code == code {
				used = true
				break
			}
		}
		if !used {
			return code, nil
		}
	}
	return "", fmt.Errorf("failed to allocate unique activation code")
}

// EnsurePending creates or reuses a pending activation record inside code_ttl.
// Returns (nil, nil) if activation is disabled or the device is already activated/whitelisted.
// Returns ErrForbidden for v1 requests when mode == "strict_v2".
func (m *Manager) EnsurePending(deviceID string, actVersion int, serial, lang string, auth config.AuthConfig) (*protocol.OTAActivation, error) {
	cfg := m.cfg().Activation
	if !cfg.Enabled || auth.HasAllowedDevice(deviceID) {
		return nil, nil
	}
	if actVersion != 2 {
		actVersion = 1
	}
	norm := normDev(deviceID)
	if norm == "" {
		return nil, ErrBadRequest
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = "code"
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.active[norm]; ok {
		return nil, nil
	}
	if mode == "strict_v2" && actVersion < 2 {
		return nil, ErrForbidden
	}

	now := m.now()
	nowMS := now.UnixMilli()
	prevPending := clonePendingMap(m.pending)
	dirty := m.prunePendingLocked(nowMS)

	ttl := cfg.CodeTTL.D()
	if ttl < 30*time.Second {
		ttl = 10 * time.Minute
	}
	needCode := mode == "code" || (mode == "hmac_auto" && actVersion == 1)

	p, ok := m.pending[norm]
	if !ok || p.ActivationVersion != actVersion || (serial != "" && p.SerialNumber != serial) || (needCode && p.Code == "") {
		maxPending := cfg.MaxPending
		if maxPending < 1 {
			maxPending = 256
		}
		if !ok && len(m.pending) >= maxPending {
			m.evictOldestPendingLocked()
		}
		challenge, err := randomUUIDv4()
		if err != nil {
			m.pending = prevPending
			return nil, err
		}
		code := ""
		if needCode {
			code, err = m.uniquePendingCodeLocked()
			if err != nil {
				m.pending = prevPending
				return nil, err
			}
		}
		p = &PendingActivation{
			DeviceID:          norm,
			Code:              code,
			Challenge:         challenge,
			ActivationVersion: actVersion,
			SerialNumber:      strings.TrimSpace(serial),
			Language:          strings.TrimSpace(lang),
			CreatedAt:         nowMS,
			ExpiresAt:         now.Add(ttl).UnixMilli(),
		}
		m.pending[norm] = p
		dirty = true
	} else {
		if l := strings.TrimSpace(lang); l != "" && p.Language != l {
			p.Language = l
			dirty = true
		}
		if !needCode && p.Code != "" {
			p.Code = ""
			dirty = true
		}
	}

	if dirty {
		if err := m.saveActivationsLocked(); err != nil {
			m.pending = prevPending
			return nil, err
		}
	}

	outCode := ""
	if needCode {
		outCode = p.Code
	}
	return &protocol.OTAActivation{
		Code:      outCode,
		Message:   formatActivationMessage(lang, outCode, cfg.MessageTemplate),
		Challenge: p.Challenge,
		TimeoutMS: 30000,
	}, nil
}

func (m *Manager) rateKey(ip, deviceID string) string {
	return strings.TrimSpace(ip) + "|" + normDev(deviceID)
}

func (m *Manager) isRateLimitedLocked(key string, nowMS int64) bool {
	e, ok := m.rates[key]
	if !ok {
		return false
	}
	cutoff := nowMS - 60_000
	kept := e.failures[:0]
	for _, ts := range e.failures {
		if ts >= cutoff {
			kept = append(kept, ts)
		}
	}
	e.failures = kept
	if len(kept) == 0 {
		delete(m.rates, key)
		return false
	}
	return len(kept) >= MaxActivateFailuresPerMin
}

func (m *Manager) recordRateFailureLocked(key string, nowMS int64) {
	cutoff := nowMS - 60_000
	if _, ok := m.rates[key]; !ok && len(m.rates) >= MaxRateLimitEntries {
		// Prune expired entries first, then evict oldest.
		var oldestKey string
		var oldestTS int64
		for k, e := range m.rates {
			kept := e.failures[:0]
			for _, ts := range e.failures {
				if ts >= cutoff {
					kept = append(kept, ts)
				}
			}
			e.failures = kept
			if len(kept) == 0 {
				delete(m.rates, k)
				continue
			}
			if oldestKey == "" || e.lastSeen < oldestTS {
				oldestKey = k
				oldestTS = e.lastSeen
			}
		}
		if len(m.rates) >= MaxRateLimitEntries && oldestKey != "" {
			delete(m.rates, oldestKey)
		}
	}
	e, ok := m.rates[key]
	if !ok {
		e = &rateEntry{}
		m.rates[key] = e
	}
	e.failures = append(e.failures, nowMS)
	e.lastSeen = nowMS
}

// HandleActivate processes POST /xiaozhi/ota/activate for v1 and v2 clients.
func (m *Manager) HandleActivate(in ActivateInput, auth config.AuthConfig) ActivateResult {
	cfg := m.cfg().Activation
	if !cfg.Enabled || auth.HasAllowedDevice(in.DeviceID) {
		return ActivateResult{HTTPStatus: 200, Message: "Device activated"}
	}
	norm := normDev(in.DeviceID)
	if norm == "" {
		return ActivateResult{HTTPStatus: 400, Message: "Device-Id header is required", ErrCode: "missing_device_id"}
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = "code"
	}
	actVersion := in.ActivationVersion
	if actVersion != 2 {
		actVersion = 1
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	nowMS := now.UnixMilli()
	if _, ok := m.active[norm]; ok {
		return ActivateResult{HTTPStatus: 200, Message: "Device activated"}
	}

	rk := m.rateKey(in.ClientIP, norm)
	if m.isRateLimitedLocked(rk, nowMS) {
		return ActivateResult{HTTPStatus: 429, Message: "Too many activation attempts", ErrCode: "rate_limited"}
	}

	if prevPending := clonePendingMap(m.pending); m.prunePendingLocked(nowMS) {
		if err := m.saveActivationsLocked(); err != nil {
			m.pending = prevPending
		}
	}

	if actVersion == 1 {
		if mode == "strict_v2" {
			m.recordRateFailureLocked(rk, nowMS)
			return ActivateResult{HTTPStatus: 403, Message: "Activation v2 is required", ErrCode: "v2_required"}
		}
		if _, ok := m.pending[norm]; !ok {
			m.recordRateFailureLocked(rk, nowMS)
			return ActivateResult{HTTPStatus: 400, Message: "No pending activation for device", ErrCode: "no_pending"}
		}
		return ActivateResult{HTTPStatus: 202, Message: "Device activation pending"}
	}

	// Activation v2 (HMAC-SHA256 challenge-response)
	p, ok := m.pending[norm]
	if !ok {
		m.recordRateFailureLocked(rk, nowMS)
		return ActivateResult{HTTPStatus: 400, Message: "No pending activation for device", ErrCode: "no_pending"}
	}

	serial := strings.TrimSpace(in.SerialNumber)
	if serial == "" {
		serial = strings.TrimSpace(in.PayloadSerial)
	}
	if p.SerialNumber != "" && serial != "" && serial != p.SerialNumber {
		m.recordRateFailureLocked(rk, nowMS)
		return ActivateResult{HTTPStatus: 401, Message: "Serial number mismatch", ErrCode: "serial_mismatch"}
	}
	key, hasKey := m.resolveV2KeyLocked(serial)
	if !hasKey {
		if mode == "code" {
			// Do not let an unauthenticated request clear V2Verified on an existing pending record.
			return ActivateResult{HTTPStatus: 202, Message: "Device activation pending"}
		}
		m.recordRateFailureLocked(rk, nowMS)
		return ActivateResult{HTTPStatus: 401, Message: "Unknown device serial key", ErrCode: "unknown_v2_key"}
	}

	if strings.ToLower(strings.TrimSpace(in.Algorithm)) != "hmac-sha256" ||
		strings.TrimSpace(in.PayloadSerial) == "" ||
		(strings.TrimSpace(in.SerialNumber) != "" && strings.TrimSpace(in.PayloadSerial) != strings.TrimSpace(in.SerialNumber)) ||
		strings.TrimSpace(in.Challenge) != p.Challenge ||
		!hex64Re.MatchString(in.HMAC) {
		m.recordRateFailureLocked(rk, nowMS)
		return ActivateResult{HTTPStatus: 401, Message: "Invalid activation proof", ErrCode: "invalid_hmac"}
	}

	gotMAC, err := hex.DecodeString(in.HMAC)
	if err != nil {
		m.recordRateFailureLocked(rk, nowMS)
		return ActivateResult{HTTPStatus: 401, Message: "Invalid activation proof", ErrCode: "invalid_hmac"}
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(p.Challenge))
	wantMAC := mac.Sum(nil)
	if !hmac.Equal(gotMAC, wantMAC) {
		m.recordRateFailureLocked(rk, nowMS)
		return ActivateResult{HTTPStatus: 401, Message: "Invalid activation signature", ErrCode: "invalid_hmac"}
	}

	if mode == "code" {
		// Keep challenge valid across ESP32's 202 polling retries (up to 10x every 3s).
		if !p.V2Verified || p.SerialNumber != serial {
			prevVerified, prevSerial := p.V2Verified, p.SerialNumber
			p.V2Verified = true
			p.SerialNumber = serial
			if err := m.saveActivationsLocked(); err != nil {
				p.V2Verified = prevVerified
				p.SerialNumber = prevSerial
				return ActivateResult{HTTPStatus: 500, Message: "Failed to persist activation", ErrCode: "storage_error"}
			}
		}
		return ActivateResult{HTTPStatus: 202, Message: "Device activation pending"}
	}

	// hmac_auto or strict_v2: burn pending/challenge immediately to prevent replay.
	prevPendingEntry := m.pending[norm]
	prevActiveEntry, hadActive := m.active[norm]
	delete(m.pending, norm)
	m.active[norm] = &ActivatedDevice{
		DeviceID:          norm,
		Method:            mode,
		ActivationVersion: 2,
		SerialNumber:      serial,
		V2Verified:        true,
		ActivatedAt:       nowMS,
	}
	if err := m.saveActivationsLocked(); err != nil {
		if prevPendingEntry != nil {
			m.pending[norm] = prevPendingEntry
		}
		if hadActive {
			m.active[norm] = prevActiveEntry
		} else {
			delete(m.active, norm)
		}
		return ActivateResult{HTTPStatus: 500, Message: "Failed to persist activation", ErrCode: "storage_error"}
	}
	delete(m.rates, rk)
	return ActivateResult{HTTPStatus: 200, Message: "Device activated"}
}

// ListActivations returns pending and activated device records for the Admin API.
func (m *Manager) ListActivations() ActivationOverview {
	cfg := m.cfg().Activation
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = "code"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.prunePendingLocked(m.now().UnixMilli()) {
		_ = m.saveActivationsLocked()
	}
	pending := make([]PendingActivation, 0, len(m.pending))
	for _, p := range m.pending {
		if p != nil {
			cp := *p
			cp.Challenge = "" // never expose raw challenge in Admin API
			pending = append(pending, cp)
		}
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].CreatedAt > pending[j].CreatedAt })

	activated := make([]ActivatedDevice, 0, len(m.active))
	for _, a := range m.active {
		if a != nil {
			activated = append(activated, *a)
		}
	}
	sort.Slice(activated, func(i, j int) bool { return activated[i].ActivatedAt > activated[j].ActivatedAt })

	return ActivationOverview{
		Enabled:          cfg.Enabled,
		Mode:             mode,
		EnforceTransport: cfg.EnforceTransport,
		HasMasterKey:     cfg.HMACMasterKey != "",
		Pending:          pending,
		Activated:        activated,
	}
}

// Bind activates a pending device by 6-digit code or device_id.
// In mode "code", a v2 device that has a provisioned key requires v2_verified == true.
func (m *Manager) Bind(code, deviceID string) (*ActivatedDevice, error) {
	code = strings.TrimSpace(code)
	deviceID = strings.TrimSpace(deviceID)
	if code == "" && deviceID == "" {
		return nil, fmt.Errorf("%w: code or device_id is required", ErrBadRequest)
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	nowMS := m.now().UnixMilli()
	prevPendingMap := clonePendingMap(m.pending)
	if m.prunePendingLocked(nowMS) {
		if err := m.saveActivationsLocked(); err != nil {
			m.pending = prevPendingMap
			return nil, err
		}
	}

	var target *PendingActivation
	var targetKey string
	if deviceID != "" {
		k := normDev(deviceID)
		target = m.pending[k]
		targetKey = k
		if target == nil {
			if existing, ok := m.active[k]; ok {
				cp := *existing
				return &cp, nil
			}
			return nil, fmt.Errorf("%w: no pending activation for device", ErrNotFound)
		}
	} else {
		for k, p := range m.pending {
			if p != nil && p.Code != "" && p.Code == code {
				target = p
				targetKey = k
				break
			}
		}
		if target == nil {
			return nil, fmt.Errorf("%w: activation code not found or expired", ErrNotFound)
		}
	}

	mode := strings.ToLower(strings.TrimSpace(m.cfg().Activation.Mode))
	if mode == "" {
		mode = "code"
	}
	if mode == "code" && target.ActivationVersion == 2 {
		if _, hasKey := m.resolveV2KeyLocked(target.SerialNumber); hasKey && !target.V2Verified {
			return nil, fmt.Errorf("%w: v2 device has not completed HMAC verification yet", ErrConflict)
		}
	}

	prevPending := m.pending[targetKey]
	prevActive, hadActive := m.active[targetKey]
	delete(m.pending, targetKey)
	rec := &ActivatedDevice{
		DeviceID:          targetKey,
		Method:            "code",
		ActivationVersion: target.ActivationVersion,
		SerialNumber:      target.SerialNumber,
		V2Verified:        target.V2Verified,
		ActivatedAt:       nowMS,
	}
	m.active[targetKey] = rec
	if err := m.saveActivationsLocked(); err != nil {
		if prevPending != nil {
			m.pending[targetKey] = prevPending
		}
		if hadActive {
			m.active[targetKey] = prevActive
		} else {
			delete(m.active, targetKey)
		}
		return nil, err
	}
	m.clearDeviceRatesLocked(targetKey)
	cp := *rec
	return &cp, nil
}

// Revoke removes a device from activated and pending lists.
func (m *Manager) Revoke(deviceID string) error {
	norm := normDev(deviceID)
	if norm == "" {
		return ErrBadRequest
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	prevActive, inActive := m.active[norm]
	prevPending, inPending := m.pending[norm]
	if !inActive && !inPending {
		return ErrNotFound
	}
	delete(m.active, norm)
	delete(m.pending, norm)
	if err := m.saveActivationsLocked(); err != nil {
		if inActive {
			m.active[norm] = prevActive
		}
		if inPending {
			m.pending[norm] = prevPending
		}
		return err
	}
	return nil
}

func clonePendingMap(src map[string]*PendingActivation) map[string]*PendingActivation {
	cp := make(map[string]*PendingActivation, len(src))
	for k, v := range src {
		if v != nil {
			item := *v
			cp[k] = &item
		}
	}
	return cp
}

func (m *Manager) clearDeviceRatesLocked(normDeviceID string) {
	suffix := "|" + normDeviceID
	for k := range m.rates {
		if strings.HasSuffix(k, suffix) {
			delete(m.rates, k)
		}
	}
}

// ListV2Keys returns serial numbers and timestamps without exposing key values.
func (m *Manager) ListV2Keys() []V2KeyView {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]V2KeyView, 0, len(m.v2Keys))
	for _, k := range m.v2Keys {
		if k != nil {
			out = append(out, V2KeyView{SerialNumber: k.SerialNumber, UpdatedAt: k.UpdatedAt})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SerialNumber < out[j].SerialNumber })
	return out
}

// SetV2Key saves a 32-byte (64 hex chars) per-serial eFuse HMAC_KEY0.
func (m *Manager) SetV2Key(serial, keyHex string) error {
	serial = strings.TrimSpace(serial)
	keyHex = strings.ToLower(strings.TrimSpace(keyHex))
	if serial == "" || len(serial) > 64 {
		return fmt.Errorf("%w: serial_number must be 1..64 chars", ErrBadRequest)
	}
	if !hex64Re.MatchString(keyHex) {
		return fmt.Errorf("%w: key_hex must be exactly 64 hex characters", ErrBadRequest)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, hadPrev := m.v2Keys[serial]
	m.v2Keys[serial] = &V2KeyEntry{
		SerialNumber: serial,
		KeyHex:       keyHex,
		UpdatedAt:    m.now().UnixMilli(),
	}
	if err := m.saveV2KeysLocked(); err != nil {
		if hadPrev {
			m.v2Keys[serial] = prev
		} else {
			delete(m.v2Keys, serial)
		}
		return err
	}
	return nil
}

// DeleteV2Key removes a per-serial eFuse key.
func (m *Manager) DeleteV2Key(serial string) error {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return ErrBadRequest
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, ok := m.v2Keys[serial]
	if !ok {
		return ErrNotFound
	}
	delete(m.v2Keys, serial)
	if err := m.saveV2KeysLocked(); err != nil {
		m.v2Keys[serial] = prev
		return err
	}
	return nil
}
