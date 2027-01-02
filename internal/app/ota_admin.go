package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/merlex/xiaozhi-esp32-server/internal/ota"
)

func otaErrorStatus(err error) int {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return http.StatusRequestEntityTooLarge
	}
	switch {
	case errors.Is(err, ota.ErrBadRequest):
		return http.StatusBadRequest
	case errors.Is(err, ota.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ota.ErrConflict):
		return http.StatusConflict
	case errors.Is(err, ota.ErrUnauthorized):
		return http.StatusUnauthorized
	case errors.Is(err, ota.ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, ota.ErrTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, ota.ErrInsufficientDisk):
		return http.StatusInsufficientStorage
	case errors.Is(err, ota.ErrTooManyRequests):
		return http.StatusTooManyRequests
	default:
		return http.StatusInternalServerError
	}
}

func otaErrorCode(err error) string {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) || errors.Is(err, ota.ErrTooLarge) {
		return "too_large"
	}
	switch {
	case errors.Is(err, ota.ErrBadRequest):
		return "bad_request"
	case errors.Is(err, ota.ErrNotFound):
		return "not_found"
	case errors.Is(err, ota.ErrConflict):
		return "conflict"
	case errors.Is(err, ota.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, ota.ErrForbidden):
		return "forbidden"
	case errors.Is(err, ota.ErrInsufficientDisk):
		return "insufficient_storage"
	case errors.Is(err, ota.ErrTooManyRequests):
		return "rate_limited"
	default:
		return "storage_error"
	}
}

func otaClientError(err error) string {
	if otaErrorStatus(err) == http.StatusInternalServerError {
		return "internal storage error"
	}
	return err.Error()
}

func (a *App) OTAActivations() (any, int) {
	if a.otaMgr == nil {
		return map[string]any{"error": "ota unavailable"}, http.StatusServiceUnavailable
	}
	return a.otaMgr.ListActivations(), http.StatusOK
}

func (a *App) BindOTAActivation(body []byte) (any, int) {
	if a.otaMgr == nil {
		return map[string]any{"ok": false, "error": "ota unavailable"}, http.StatusServiceUnavailable
	}
	var req struct {
		Code     string `json:"code"`
		DeviceID string `json:"device_id"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return map[string]any{"ok": false, "error": "invalid json"}, http.StatusBadRequest
	}
	rec, err := a.otaMgr.Bind(req.Code, req.DeviceID)
	if err != nil {
		a.obs.RecordOTAAdmin("bind", req.DeviceID, "error", otaErrorCode(err))
		return map[string]any{"ok": false, "error": otaClientError(err)}, otaErrorStatus(err)
	}
	a.obs.RecordOTAAdmin("bind", rec.DeviceID, "ok", "")
	return map[string]any{
		"ok":          true,
		"device_id":   rec.DeviceID,
		"method":      rec.Method,
		"v2_verified": rec.V2Verified,
	}, http.StatusOK
}

func (a *App) RevokeOTAActivation(deviceID string, disconnect bool) (any, int) {
	if a.otaMgr == nil {
		return map[string]any{"ok": false, "error": "ota unavailable"}, http.StatusServiceUnavailable
	}
	if err := a.otaMgr.Revoke(deviceID); err != nil {
		a.obs.RecordOTAAdmin("revoke", deviceID, "error", otaErrorCode(err))
		return map[string]any{"ok": false, "error": otaClientError(err)}, otaErrorStatus(err)
	}
	if disconnect {
		if a.sessions != nil {
			for _, s := range a.sessions.ByDevice(deviceID) {
				a.sessions.Disconnect(s.SessionID)
			}
		}
		if a.mqttSvc != nil {
			a.mqttSvc.DisconnectDevice(deviceID)
		}
	}
	a.obs.RecordOTAAdmin("revoke", deviceID, "ok", "")
	return map[string]any{"ok": true}, http.StatusOK
}

func (a *App) OTAV2Keys() (any, int) {
	if a.otaMgr == nil {
		return []ota.V2KeyView{}, http.StatusOK
	}
	return a.otaMgr.ListV2Keys(), http.StatusOK
}

func (a *App) SetOTAV2Key(body []byte) (any, int) {
	if a.otaMgr == nil {
		return map[string]any{"ok": false, "error": "ota unavailable"}, http.StatusServiceUnavailable
	}
	var req struct {
		SerialNumber string `json:"serial_number"`
		KeyHex       string `json:"key_hex"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return map[string]any{"ok": false, "error": "invalid json"}, http.StatusBadRequest
	}
	if err := a.otaMgr.SetV2Key(req.SerialNumber, req.KeyHex); err != nil {
		a.obs.RecordOTAAdmin("v2_key_set", "", "error", otaErrorCode(err))
		return map[string]any{"ok": false, "error": otaClientError(err)}, otaErrorStatus(err)
	}
	a.obs.RecordOTAAdmin("v2_key_set", "", "ok", "")
	return map[string]any{"ok": true, "serial_number": strings.TrimSpace(req.SerialNumber)}, http.StatusOK
}

func (a *App) DeleteOTAV2Key(serial string) (any, int) {
	if a.otaMgr == nil {
		return map[string]any{"ok": false, "error": "ota unavailable"}, http.StatusServiceUnavailable
	}
	if err := a.otaMgr.DeleteV2Key(serial); err != nil {
		a.obs.RecordOTAAdmin("v2_key_delete", "", "error", otaErrorCode(err))
		return map[string]any{"ok": false, "error": otaClientError(err)}, otaErrorStatus(err)
	}
	a.obs.RecordOTAAdmin("v2_key_delete", "", "ok", "")
	return map[string]any{"ok": true}, http.StatusOK
}

func (a *App) OTAFirmwareList() (any, int) {
	if a.otaMgr == nil {
		return []ota.FirmwareEntry{}, http.StatusOK
	}
	return a.otaMgr.ListFirmware(), http.StatusOK
}

func (a *App) OTAUploadLimit(kind string) int64 {
	cfg := a.prov.Get().Cfg.OTA
	if kind == "asset" {
		return cfg.MaxAssetBytes
	}
	return cfg.MaxFirmwareBytes
}

func (a *App) UploadOTAFirmware(_ context.Context, contentType string, body io.Reader) (any, int) {
	if a.otaMgr == nil {
		return map[string]any{"ok": false, "error": "ota unavailable"}, http.StatusServiceUnavailable
	}
	entry, err := a.otaMgr.UploadFirmware(contentType, body)
	if err != nil {
		a.obs.RecordOTAAdmin("firmware_upload", "", "error", otaErrorCode(err))
		return map[string]any{"ok": false, "error": otaClientError(err)}, otaErrorStatus(err)
	}
	a.obs.RecordOTAAdmin("firmware_upload", entry.ID, "ok", "")
	return entry, http.StatusCreated
}

func (a *App) PatchOTAFirmware(id string, body []byte) (any, int) {
	if a.otaMgr == nil {
		return map[string]any{"ok": false, "error": "ota unavailable"}, http.StatusServiceUnavailable
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return map[string]any{"ok": false, "error": "invalid json"}, http.StatusBadRequest
	}
	entry, err := a.otaMgr.SetFirmwareStatus(id, req.Status)
	if err != nil {
		a.obs.RecordOTAAdmin("firmware_status", id, "error", otaErrorCode(err))
		return map[string]any{"ok": false, "error": otaClientError(err)}, otaErrorStatus(err)
	}
	a.obs.RecordOTAAdmin("firmware_status", entry.ID, "ok", "")
	return entry, http.StatusOK
}

func (a *App) DeleteOTAFirmware(id string, force bool) (any, int) {
	if a.otaMgr == nil {
		return map[string]any{"ok": false, "error": "ota unavailable"}, http.StatusServiceUnavailable
	}
	if err := a.otaMgr.DeleteFirmware(id, force); err != nil {
		a.obs.RecordOTAAdmin("firmware_delete", id, "error", otaErrorCode(err))
		return map[string]any{"ok": false, "error": otaClientError(err)}, otaErrorStatus(err)
	}
	a.obs.RecordOTAAdmin("firmware_delete", id, "ok", "")
	return map[string]any{"ok": true}, http.StatusOK
}

func (a *App) OTAAssetsList() (any, int) {
	if a.otaMgr == nil {
		return []ota.AssetEntry{}, http.StatusOK
	}
	return a.otaMgr.ListAssets(), http.StatusOK
}

func (a *App) UploadOTAAsset(_ context.Context, contentType string, body io.Reader) (any, int) {
	if a.otaMgr == nil {
		return map[string]any{"ok": false, "error": "ota unavailable"}, http.StatusServiceUnavailable
	}
	entry, err := a.otaMgr.UploadAsset(contentType, body)
	if err != nil {
		a.obs.RecordOTAAdmin("asset_upload", "", "error", otaErrorCode(err))
		return map[string]any{"ok": false, "error": otaClientError(err)}, otaErrorStatus(err)
	}
	a.obs.RecordOTAAdmin("asset_upload", entry.ID, "ok", "")
	return entry, http.StatusCreated
}

func (a *App) DeleteOTAAsset(id string) (any, int) {
	if a.otaMgr == nil {
		return map[string]any{"ok": false, "error": "ota unavailable"}, http.StatusServiceUnavailable
	}
	if err := a.otaMgr.DeleteAsset(id); err != nil {
		a.obs.RecordOTAAdmin("asset_delete", id, "error", otaErrorCode(err))
		return map[string]any{"ok": false, "error": otaClientError(err)}, otaErrorStatus(err)
	}
	a.obs.RecordOTAAdmin("asset_delete", id, "ok", "")
	return map[string]any{"ok": true}, http.StatusOK
}

func (a *App) SetDeviceOTATarget(deviceID string, body []byte) (any, int) {
	if a.otaMgr == nil {
		return map[string]any{"ok": false, "error": "ota unavailable"}, http.StatusServiceUnavailable
	}
	var req struct {
		FirmwareID string `json:"firmware_id"`
		Force      bool   `json:"force"`
		Clear      bool   `json:"clear"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return map[string]any{"ok": false, "error": "invalid json"}, http.StatusBadRequest
	}
	tgt, err := a.otaMgr.SetDeviceTarget(deviceID, req.FirmwareID, req.Force, req.Clear)
	if err != nil {
		a.obs.RecordOTAAdmin("set_target", deviceID, "error", otaErrorCode(err))
		return map[string]any{"ok": false, "error": otaClientError(err)}, otaErrorStatus(err)
	}
	a.obs.RecordOTAAdmin("set_target", deviceID, "ok", "")
	return map[string]any{"ok": true, "target": tgt}, http.StatusOK
}

func (a *App) PushDeviceOTAAsset(ctx context.Context, deviceID, reqHost string, body []byte) (any, int) {
	deps, release := a.prov.Acquire()
	if deps == nil {
		return map[string]any{"ok": false, "error": "runtime unavailable"}, http.StatusServiceUnavailable
	}
	defer release()
	if a.otaMgr == nil {
		return map[string]any{"ok": false, "error": "ota unavailable"}, http.StatusServiceUnavailable
	}
	if !deps.Cfg.MCP.Device.AllowFirmwareTools {
		a.obs.RecordOTAAdmin("push_asset", deviceID, "error", "firmware_disabled")
		return map[string]any{"ok": false, "error": "firmware tools are disabled (mcp.device.allow_firmware_tools)"}, http.StatusForbidden
	}
	var req struct {
		AssetID string `json:"asset_id"`
		Confirm bool   `json:"confirm"`
		Reboot  bool   `json:"reboot"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return map[string]any{"ok": false, "error": "invalid json"}, http.StatusBadRequest
	}
	if !req.Confirm {
		a.obs.RecordOTAAdmin("push_asset", deviceID, "error", "confirm_required")
		return map[string]any{"ok": false, "error": "confirmation required; pass confirm: true"}, http.StatusConflict
	}
	asset, ok := a.otaMgr.GetAsset(req.AssetID)
	if !ok {
		return map[string]any{"ok": false, "error": "asset not found"}, http.StatusNotFound
	}
	warning := ""
	if info, ok := a.devices.Get(deviceID); ok && info.AssetsPartitionSize > 0 {
		if uint64(asset.Size) > info.AssetsPartitionSize {
			a.obs.RecordOTAAdmin("push_asset", deviceID, "error", "partition_too_small")
			return map[string]any{"ok": false, "error": "asset exceeds device assets partition size"}, http.StatusBadRequest
		}
	} else {
		warning = "device assets partition size is unknown"
	}

	base := strings.TrimRight(strings.TrimSpace(deps.Cfg.Server.PublicHTTPURL), "/")
	if base == "" {
		if host, ok := validateReqHost(reqHost); ok {
			base = "http://" + host
		}
	}
	if base == "" {
		return map[string]any{"ok": false, "error": "cannot determine download URL host; set server.public_http_url"}, http.StatusBadRequest
	}
	dlURL := base + "/xiaozhi/ota/assets/" + asset.ID + ".bin"
	if len(dlURL) > ota.MaxURLLength {
		return map[string]any{"ok": false, "error": "download URL exceeds 255 bytes"}, http.StatusBadRequest
	}

	dc, transport := a.mcpClientForDevice(deviceID)
	if dc == nil {
		a.obs.RecordOTAAdmin("push_asset", deviceID, "error", "offline")
		return map[string]any{"ok": false, "error": "device is offline or MCP is unavailable"}, http.StatusNotFound
	}
	args, _ := json.Marshal(map[string]string{"url": dlURL})
	res, err := dc.CallAdminTool(ctx, "self.assets.set_download_url", args, deps.Cfg.MCP.Device.Timeout.D())
	if err != nil {
		a.obs.RecordOTAAdmin("push_asset", deviceID, "error", mcpErrClass(err))
		return map[string]any{"ok": false, "error": "failed to set assets download url"}, mcpErrorStatus(err)
	}
	if res.IsError {
		a.obs.RecordOTAAdmin("push_asset", deviceID, "error", "device_error")
		return map[string]any{"ok": false, "error": "device rejected assets download url"}, http.StatusBadGateway
	}
	rebooted := false
	if req.Reboot {
		rres, err := dc.CallAdminTool(ctx, "self.reboot", json.RawMessage(`{}`), deps.Cfg.MCP.Device.Timeout.D())
		if err == nil && !rres.IsError {
			rebooted = true
		} else {
			warning = "download url set, but reboot failed"
		}
	}
	a.obs.RecordOTAAdmin("push_asset", deviceID, "ok", "")
	resp := map[string]any{
		"ok":        true,
		"transport": transport,
		"url":       dlURL,
		"rebooted":  rebooted,
	}
	if warning != "" {
		resp["warning"] = warning
	}
	return resp, http.StatusOK
}
