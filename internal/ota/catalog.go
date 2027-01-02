package ota

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// FirmwareSelection describes the OTA firmware decision for a device request.
type FirmwareSelection struct {
	Entry *FirmwareEntry
	Force bool
	URL   string
}

// FirmwareUploadResult is returned by UploadFirmware.
type FirmwareUploadResult struct {
	Entry *FirmwareEntry
}

// AssetUploadResult is returned by UploadAsset.
type AssetUploadResult struct {
	Entry *AssetEntry
}

func multipartBoundary(contentType string) (string, error) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(strings.ToLower(mediaType), "multipart/") {
		return "", fmt.Errorf("%w: expected multipart/form-data", ErrBadRequest)
	}
	b := strings.TrimSpace(params["boundary"])
	if b == "" {
		return "", fmt.Errorf("%w: missing multipart boundary", ErrBadRequest)
	}
	return b, nil
}

func isMaxBytesErr(err error) bool {
	var mbe *http.MaxBytesError
	return errors.As(err, &mbe)
}

func streamPartToTemp(dir string, r io.Reader, maxBytes int64) (tmpPath string, size int64, shaHex string, err error) {
	f, err := os.CreateTemp(dir, ".upload-*.tmp")
	if err != nil {
		return "", 0, "", err
	}
	tmpPath = f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}
	if err := f.Chmod(0o600); err != nil {
		cleanup()
		return "", 0, "", err
	}
	h := sha256.New()
	limited := io.LimitReader(r, maxBytes+1)
	n, err := io.Copy(io.MultiWriter(f, h), limited)
	if err != nil {
		cleanup()
		if isMaxBytesErr(err) {
			return "", 0, "", fmt.Errorf("%w: upload exceeds limit", ErrTooLarge)
		}
		return "", 0, "", err
	}
	if n > maxBytes {
		cleanup()
		return "", 0, "", fmt.Errorf("%w: exceeds limit of %d bytes", ErrTooLarge, maxBytes)
	}
	if n == 0 {
		cleanup()
		return "", 0, "", fmt.Errorf("%w: uploaded file is empty", ErrBadRequest)
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return "", 0, "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, "", err
	}
	return tmpPath, n, hex.EncodeToString(h.Sum(nil)), nil
}

func readSmallFormValue(r io.Reader, max int64) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		if isMaxBytesErr(err) {
			return "", fmt.Errorf("%w: upload exceeds limit", ErrTooLarge)
		}
		return "", err
	}
	if int64(len(b)) > max {
		return "", fmt.Errorf("%w: form field too large", ErrBadRequest)
	}
	return strings.TrimSpace(string(b)), nil
}

// UploadFirmware streams a multipart firmware upload to disk, validates esp_app_desc_t,
// enforces size/storage quotas, and registers a draft release.
func (m *Manager) UploadFirmware(contentType string, body io.Reader) (*FirmwareEntry, error) {
	boundary, err := multipartBoundary(contentType)
	if err != nil {
		return nil, err
	}
	maxBytes := m.cfg().MaxFirmwareBytes
	if maxBytes <= 0 {
		maxBytes = 8 * 1024 * 1024
	}
	mr := multipart.NewReader(body, boundary)

	var (
		boardModel   string
		chipModel    string
		notes        string
		versionLabel string
		tmpPath      string
		size         int64
		shaHex       string
		hasFile      bool
	)
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if isMaxBytesErr(err) {
				return nil, fmt.Errorf("%w: upload exceeds limit", ErrTooLarge)
			}
			return nil, fmt.Errorf("%w: invalid multipart upload: %v", ErrBadRequest, err)
		}
		name := part.FormName()
		switch name {
		case "file":
			if hasFile {
				_ = part.Close()
				return nil, fmt.Errorf("%w: duplicate file field", ErrBadRequest)
			}
			tmpPath, size, shaHex, err = streamPartToTemp(m.firmwareDir(), part, maxBytes)
			_ = part.Close()
			if err != nil {
				return nil, err
			}
			hasFile = true
		case "board_model":
			boardModel, err = readSmallFormValue(part, 128)
			_ = part.Close()
			if err != nil {
				return nil, err
			}
		case "chip_model":
			chipModel, err = readSmallFormValue(part, 64)
			_ = part.Close()
			if err != nil {
				return nil, err
			}
		case "version":
			versionLabel, err = readSmallFormValue(part, 64)
			_ = part.Close()
			if err != nil {
				return nil, err
			}
		case "notes":
			notes, err = readSmallFormValue(part, 512)
			_ = part.Close()
			if err != nil {
				return nil, err
			}
		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 64*1024))
			_ = part.Close()
		}
	}

	if !hasFile {
		return nil, fmt.Errorf("%w: missing file field", ErrBadRequest)
	}
	if boardModel == "" {
		return nil, fmt.Errorf("%w: board_model is required", ErrBadRequest)
	}

	meta, err := InspectFirmwareFile(tmpPath)
	if err != nil {
		return nil, err
	}
	if versionLabel != "" && versionLabel != meta.Version {
		return nil, fmt.Errorf("%w: form version %q does not match binary version %q", ErrBadRequest, versionLabel, meta.Version)
	}

	id, err := randomHex16()
	if err != nil {
		return nil, err
	}
	destPath := filepath.Join(m.firmwareDir(), id+".bin")

	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkStorageQuotaLocked(size); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return nil, err
	}
	tmpPath = "" // moved cleanly

	entry := &FirmwareEntry{
		ID:          id,
		BoardModel:  boardModel,
		ChipModel:   chipModel,
		Version:     meta.Version,
		Size:        size,
		SHA256:      shaHex,
		ELFSHA256:   meta.ELFSHA256,
		ProjectName: meta.ProjectName,
		IDFVersion:  meta.IDFVersion,
		Status:      "draft",
		Notes:       notes,
		CreatedAt:   m.now().UnixMilli(),
	}
	m.fw[id] = entry
	if err := m.saveCatalogLocked(); err != nil {
		delete(m.fw, id)
		_ = os.Remove(destPath)
		return nil, err
	}
	cp := *entry
	return &cp, nil
}

// ListFirmware returns firmware entries sorted newest first.
func (m *Manager) ListFirmware() []FirmwareEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]FirmwareEntry, 0, len(m.fw))
	for _, f := range m.fw {
		if f != nil {
			out = append(out, *f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

// GetFirmware returns a copy of a firmware entry by ID.
func (m *Manager) GetFirmware(id string) (*FirmwareEntry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.fw[strings.TrimSpace(id)]
	if !ok || f == nil {
		return nil, false
	}
	cp := *f
	return &cp, true
}

// SetFirmwareStatus transitions a release between "draft" and "active".
// Activating a release automatically demotes the previous active release for the same (board_model, chip_model).
func (m *Manager) SetFirmwareStatus(id, status string) (*FirmwareEntry, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	if status != "active" && status != "draft" {
		return nil, fmt.Errorf("%w: status must be \"active\" or \"draft\"", ErrBadRequest)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.fw[strings.TrimSpace(id)]
	if !ok || entry == nil {
		return nil, ErrNotFound
	}
	prevStatuses := make(map[string]string, len(m.fw))
	for k, f := range m.fw {
		if f != nil {
			prevStatuses[k] = f.Status
		}
	}
	if status == "active" {
		for otherID, other := range m.fw {
			if otherID == entry.ID || other == nil {
				continue
			}
			if other.Status == "active" &&
				strings.EqualFold(other.BoardModel, entry.BoardModel) &&
				strings.EqualFold(other.ChipModel, entry.ChipModel) {
				other.Status = "draft"
			}
		}
	}
	entry.Status = status
	if err := m.saveCatalogLocked(); err != nil {
		for k, st := range prevStatuses {
			if f := m.fw[k]; f != nil {
				f.Status = st
			}
		}
		return nil, err
	}
	cp := *entry
	return &cp, nil
}

// DeleteFirmware removes a firmware release. Rejects active or targeted releases unless force=true.
func (m *Manager) DeleteFirmware(id string, force bool) error {
	id = strings.TrimSpace(id)
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.fw[id]
	if !ok || entry == nil {
		return ErrNotFound
	}
	if !force {
		if entry.Status == "active" {
			return fmt.Errorf("%w: cannot delete active firmware release (use ?force=1)", ErrConflict)
		}
		for _, t := range m.targets {
			if t != nil && t.FirmwareID == id {
				return fmt.Errorf("%w: firmware is assigned to one or more devices (use ?force=1)", ErrConflict)
			}
		}
	}
	removedTargets := map[string]*DeviceTarget{}
	delete(m.fw, id)
	for dev, t := range m.targets {
		if t != nil && t.FirmwareID == id {
			removedTargets[dev] = t
			delete(m.targets, dev)
		}
	}
	if err := m.saveCatalogLocked(); err != nil {
		m.fw[id] = entry
		for dev, t := range removedTargets {
			m.targets[dev] = t
		}
		return err
	}
	_ = os.Remove(filepath.Join(m.firmwareDir(), id+".bin"))
	return nil
}

// SetDeviceTarget assigns or clears a per-device firmware override.
// Re-assigning always resets OfferedAt to 0 so a new force:1 offer is delivered.
func (m *Manager) SetDeviceTarget(deviceID, firmwareID string, force, clear bool) (*DeviceTarget, error) {
	norm := normDev(deviceID)
	if norm == "" {
		return nil, ErrBadRequest
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if clear {
		prev, had := m.targets[norm]
		delete(m.targets, norm)
		if err := m.saveCatalogLocked(); err != nil {
			if had {
				m.targets[norm] = prev
			}
			return nil, err
		}
		return nil, nil
	}
	fw, ok := m.fw[strings.TrimSpace(firmwareID)]
	if !ok || fw == nil {
		return nil, fmt.Errorf("%w: firmware not found", ErrNotFound)
	}
	prev, had := m.targets[norm]
	t := &DeviceTarget{
		FirmwareID: fw.ID,
		Version:    fw.Version,
		ELFSHA256:  fw.ELFSHA256,
		Force:      force,
		OfferedAt:  0,
		UpdatedAt:  m.now().UnixMilli(),
	}
	m.targets[norm] = t
	if err := m.saveCatalogLocked(); err != nil {
		if had {
			m.targets[norm] = prev
		} else {
			delete(m.targets, norm)
		}
		return nil, err
	}
	cp := *t
	return &cp, nil
}

// SelectFirmware chooses an update according to priority:
//  1. Per-device target (with OfferedAt one-shot force:1 state machine).
//  2. Active release matching (board_model, optional chip_model).
//
// Returns (nil, nil) when no update applies.
// buildURL is invoked with the firmware ID to verify len(url) <= MaxURLLength before setting OfferedAt.
func (m *Manager) SelectFirmware(deviceID, boardModel, chipModel, currentVersion, currentELFSHA256 string, otaPartitionSize uint64, buildURL func(id string) string) (*FirmwareSelection, error) {
	norm := normDev(deviceID)
	curELF := strings.ToLower(strings.TrimSpace(currentELFSHA256))

	m.mu.Lock()
	defer m.mu.Unlock()

	fitsAndValidURL := func(entry *FirmwareEntry) (string, bool) {
		if entry == nil {
			return "", false
		}
		if otaPartitionSize > 0 && uint64(entry.Size) > otaPartitionSize {
			return "", false
		}
		u := ""
		if buildURL != nil {
			u = buildURL(entry.ID)
		}
		if u == "" || len(u) > MaxURLLength {
			return "", false
		}
		return u, true
	}

	if target, ok := m.targets[norm]; ok && target != nil {
		fw, exists := m.fw[target.FirmwareID]
		if !exists || fw == nil {
			delete(m.targets, norm)
			if err := m.saveCatalogLocked(); err != nil {
				m.targets[norm] = target
				return nil, err
			}
			return nil, nil
		}

		matchesTarget := (target.Version != "" && target.Version == strings.TrimSpace(currentVersion)) ||
			(target.ELFSHA256 != "" && curELF != "" && strings.EqualFold(target.ELFSHA256, curELF))

		if target.Force {
			if target.OfferedAt == 0 {
				u, ok := fitsAndValidURL(fw)
				if !ok {
					// Do NOT set OfferedAt when rejected by size or URL length.
					return nil, nil
				}
				target.OfferedAt = m.now().UnixMilli()
				if err := m.saveCatalogLocked(); err != nil {
					target.OfferedAt = 0
					return nil, err
				}
				cp := *fw
				return &FirmwareSelection{Entry: &cp, Force: true, URL: u}, nil
			}
			// Already offered once: clear on match, otherwise do NOT repeat force:1.
			if matchesTarget {
				delete(m.targets, norm)
				if err := m.saveCatalogLocked(); err != nil {
					m.targets[norm] = target
					return nil, err
				}
			}
			return nil, nil
		}

		// Non-forced per-device target.
		if matchesTarget {
			delete(m.targets, norm)
			if err := m.saveCatalogLocked(); err != nil {
				m.targets[norm] = target
				return nil, err
			}
			return nil, nil
		}
		cmp, err := CompareDotVersion(fw.Version, currentVersion)
		if err != nil || cmp <= 0 {
			return nil, nil
		}
		u, ok := fitsAndValidURL(fw)
		if !ok {
			return nil, nil
		}
		cp := *fw
		return &FirmwareSelection{Entry: &cp, Force: false, URL: u}, nil
	}

	// Active release matching (board_model, optional chip_model).
	bm := strings.TrimSpace(boardModel)
	cm := strings.TrimSpace(chipModel)
	if bm == "" {
		return nil, nil
	}
	var best *FirmwareEntry
	for _, fw := range m.fw {
		if fw == nil || fw.Status != "active" {
			continue
		}
		if !strings.EqualFold(fw.BoardModel, bm) {
			continue
		}
		if fw.ChipModel != "" && cm != "" && !strings.EqualFold(fw.ChipModel, cm) {
			continue
		}
		if fw.ChipModel != "" && cm == "" {
			continue
		}
		// Prefer exact chip_model match over generic board release.
		if best == nil || (best.ChipModel == "" && fw.ChipModel != "") {
			best = fw
		}
	}
	if best == nil {
		return nil, nil
	}
	cmp, err := CompareDotVersion(best.Version, currentVersion)
	if err != nil || cmp <= 0 {
		return nil, nil
	}
	u, ok := fitsAndValidURL(best)
	if !ok {
		return nil, nil
	}
	cp := *best
	return &FirmwareSelection{Entry: &cp, Force: false, URL: u}, nil
}

// OpenFirmwareFile opens a firmware binary safely via os.OpenRoot.
func (m *Manager) OpenFirmwareFile(filename string) (*os.File, os.FileInfo, error) {
	if !isValidBinFilename(filename) {
		return nil, nil, ErrNotFound
	}
	id := strings.TrimSuffix(filename, ".bin")
	m.mu.Lock()
	_, exists := m.fw[id]
	m.mu.Unlock()
	if !exists {
		return nil, nil, ErrNotFound
	}
	root, err := os.OpenRoot(m.firmwareDir())
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filename)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

// UploadAsset streams a multipart assets bundle upload to disk and inspects its format.
func (m *Manager) UploadAsset(contentType string, body io.Reader) (*AssetEntry, error) {
	boundary, err := multipartBoundary(contentType)
	if err != nil {
		return nil, err
	}
	maxBytes := m.cfg().MaxAssetBytes
	if maxBytes <= 0 {
		maxBytes = 8 * 1024 * 1024
	}
	mr := multipart.NewReader(body, boundary)

	var (
		assetName  string
		boardModel string
		notes      string
		tmpPath    string
		size       int64
		shaHex     string
		hasFile    bool
	)
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if isMaxBytesErr(err) {
				return nil, fmt.Errorf("%w: upload exceeds limit", ErrTooLarge)
			}
			return nil, fmt.Errorf("%w: invalid multipart upload: %v", ErrBadRequest, err)
		}
		switch part.FormName() {
		case "file":
			if hasFile {
				_ = part.Close()
				return nil, fmt.Errorf("%w: duplicate file field", ErrBadRequest)
			}
			tmpPath, size, shaHex, err = streamPartToTemp(m.assetsDir(), part, maxBytes)
			_ = part.Close()
			if err != nil {
				return nil, err
			}
			hasFile = true
		case "name":
			assetName, err = readSmallFormValue(part, 128)
			_ = part.Close()
			if err != nil {
				return nil, err
			}
		case "board_model":
			boardModel, err = readSmallFormValue(part, 128)
			_ = part.Close()
			if err != nil {
				return nil, err
			}
		case "notes":
			notes, err = readSmallFormValue(part, 512)
			_ = part.Close()
			if err != nil {
				return nil, err
			}
		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 64*1024))
			_ = part.Close()
		}
	}

	if !hasFile {
		return nil, fmt.Errorf("%w: missing file field", ErrBadRequest)
	}
	if assetName == "" {
		assetName = "assets.bin"
	}

	meta, err := InspectAssetFile(tmpPath, size)
	if err != nil {
		return nil, err
	}

	id, err := randomHex16()
	if err != nil {
		return nil, err
	}
	destPath := filepath.Join(m.assetsDir(), id+".bin")

	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkStorageQuotaLocked(size); err != nil {
		return nil, err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return nil, err
	}
	tmpPath = ""

	entry := &AssetEntry{
		ID:         id,
		Name:       assetName,
		BoardModel: boardModel,
		Format:     meta.Format,
		Size:       size,
		SHA256:     shaHex,
		ChecksumOK: meta.ChecksumOK,
		Warning:    meta.Warning,
		Notes:      notes,
		CreatedAt:  m.now().UnixMilli(),
	}
	m.assets[id] = entry
	if err := m.saveCatalogLocked(); err != nil {
		delete(m.assets, id)
		_ = os.Remove(destPath)
		return nil, err
	}
	cp := *entry
	return &cp, nil
}

// ListAssets returns uploaded asset entries sorted newest first.
func (m *Manager) ListAssets() []AssetEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]AssetEntry, 0, len(m.assets))
	for _, a := range m.assets {
		if a != nil {
			out = append(out, *a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

// GetAsset returns a copy of an asset entry by ID.
func (m *Manager) GetAsset(id string) (*AssetEntry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.assets[strings.TrimSpace(id)]
	if !ok || a == nil {
		return nil, false
	}
	cp := *a
	return &cp, true
}

// DeleteAsset removes an asset entry and its file on disk.
func (m *Manager) DeleteAsset(id string) error {
	id = strings.TrimSpace(id)
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, ok := m.assets[id]
	if !ok {
		return ErrNotFound
	}
	delete(m.assets, id)
	if err := m.saveCatalogLocked(); err != nil {
		m.assets[id] = prev
		return err
	}
	_ = os.Remove(filepath.Join(m.assetsDir(), id+".bin"))
	return nil
}

// OpenAssetFile opens an asset binary safely via os.OpenRoot.
func (m *Manager) OpenAssetFile(filename string) (*os.File, os.FileInfo, error) {
	if !isValidBinFilename(filename) {
		return nil, nil, ErrNotFound
	}
	id := strings.TrimSuffix(filename, ".bin")
	m.mu.Lock()
	_, exists := m.assets[id]
	m.mu.Unlock()
	if !exists {
		return nil, nil, ErrNotFound
	}
	root, err := os.OpenRoot(m.assetsDir())
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filename)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}
