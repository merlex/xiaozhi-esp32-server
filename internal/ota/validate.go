package ota

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	espImageMagic              = 0xE9
	espAppDescMagicWord uint32 = 0xABCD5432
	espMinHeaderBytes          = 24 + 8 + 256 // esp_image_header_t + esp_image_segment_header_t + esp_app_desc_t
	bundleFSMagic              = "MPBUNDLE"
)

// FirmwareMeta holds authoritative fields parsed from esp_app_desc_t.
type FirmwareMeta struct {
	Version     string
	ProjectName string
	IDFVersion  string
	ELFSHA256   string
}

// AssetMeta holds format inspection results for an uploaded assets bundle.
type AssetMeta struct {
	Format     string // lvgl | bundlefs | raw
	ChecksumOK bool
	Warning    string
}

func cString(b []byte) string {
	if idx := bytes.IndexByte(b, 0); idx >= 0 {
		b = b[:idx]
	}
	return strings.TrimSpace(string(b))
}

// InspectFirmwareFile validates an ESP-IDF app binary header and extracts esp_app_desc_t.
func InspectFirmwareFile(path string) (FirmwareMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return FirmwareMeta{}, err
	}
	defer f.Close()

	var hdr [espMinHeaderBytes]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return FirmwareMeta{}, fmt.Errorf("%w: firmware image too small for ESP-IDF header", ErrBadRequest)
	}
	if hdr[0] != espImageMagic {
		return FirmwareMeta{}, fmt.Errorf("%w: invalid ESP-IDF image magic 0x%02x (expected 0x%02x)", ErrBadRequest, hdr[0], espImageMagic)
	}
	magic := binary.LittleEndian.Uint32(hdr[32:36])
	if magic != espAppDescMagicWord {
		return FirmwareMeta{}, fmt.Errorf("%w: invalid esp_app_desc magic 0x%08x (expected 0x%08x)", ErrBadRequest, magic, espAppDescMagicWord)
	}

	meta := FirmwareMeta{
		Version:     cString(hdr[48:80]),
		ProjectName: cString(hdr[80:112]),
		IDFVersion:  cString(hdr[144:176]),
		ELFSHA256:   hex.EncodeToString(hdr[176:208]),
	}
	if _, err := ParseDotVersion(meta.Version); err != nil {
		return FirmwareMeta{}, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	return meta, nil
}

// InspectAssetFile inspects an uploaded asset binary (LVGL mmap pack, BundleFS, or raw).
func InspectAssetFile(path string, size int64) (AssetMeta, error) {
	if size < 12 {
		return AssetMeta{}, fmt.Errorf("%w: asset file must be at least 12 bytes", ErrBadRequest)
	}
	f, err := os.Open(path)
	if err != nil {
		return AssetMeta{}, err
	}
	defer f.Close()

	var hdr [12]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return AssetMeta{}, fmt.Errorf("%w: failed to read asset header", ErrBadRequest)
	}

	if string(hdr[0:8]) == bundleFSMagic {
		return AssetMeta{Format: "bundlefs", ChecksumOK: true}, nil
	}

	storedFiles := binary.LittleEndian.Uint32(hdr[0:4])
	storedChksum := binary.LittleEndian.Uint32(hdr[4:8])
	storedLen := binary.LittleEndian.Uint32(hdr[8:12])

	if storedFiles > 0 && storedLen > 0 && int64(12)+int64(storedLen) <= size && storedChksum <= 0xFFFF && storedFiles <= storedLen {
		var sumUnsigned uint32
		buf := make([]byte, 32*1024)
		remaining := int64(storedLen)
		for remaining > 0 {
			toRead := int64(len(buf))
			if remaining < toRead {
				toRead = remaining
			}
			n, err := f.Read(buf[:toRead])
			if n > 0 {
				for _, b := range buf[:n] {
					sumUnsigned += uint32(b)
				}
				remaining -= int64(n)
			}
			if err != nil {
				if err == io.EOF && remaining == 0 {
					break
				}
				return AssetMeta{}, fmt.Errorf("%w: truncated LVGL asset payload", ErrBadRequest)
			}
		}
		if (sumUnsigned & 0xFFFF) == storedChksum {
			return AssetMeta{Format: "lvgl", ChecksumOK: true}, nil
		}
		if int64(12)+int64(storedLen) == size {
			return AssetMeta{}, fmt.Errorf("%w: LVGL asset checksum mismatch", ErrBadRequest)
		}
		return AssetMeta{
			Format:     "raw",
			ChecksumOK: false,
			Warning:    "LVGL header detected but checksum did not match; stored as raw binary",
		}, nil
	}

	return AssetMeta{
		Format:     "raw",
		ChecksumOK: false,
		Warning:    "unrecognized asset format; stored as raw binary",
	}, nil
}
