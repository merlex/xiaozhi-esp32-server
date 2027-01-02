package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/devmedia"
	"github.com/merlex/xiaozhi-esp32-server/internal/mcp"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
)

const (
	mcpRiskSafe     = "safe"
	mcpRiskConfirm  = "confirm"
	mcpRiskFirmware = "firmware"

	deviceMCPDefaultQuality = 80
	deviceMCPMediaTimeout   = 20 * time.Second
)

func mcpToolRisk(ti mcp.ToolInfo) string {
	switch ti.Name {
	case "self.get_system_info", "self.screen.get_info", "self.screen.snapshot", "self.screen.preview_image":
		return mcpRiskSafe
	case "self.upgrade_firmware", "self.assets.set_download_url":
		return mcpRiskFirmware
	case "self.reboot":
		return mcpRiskConfirm
	}
	if ti.IsUserOnly() {
		return mcpRiskConfirm
	}
	return mcpRiskSafe
}

func (a *App) mcpClientForDevice(deviceID string) (*mcp.DeviceClient, string) {
	if deps := a.prov.Get(); deps == nil || deps.Cfg == nil || !deps.Cfg.MCP.Device.Enabled {
		return nil, ""
	}
	if a.mqttSvc != nil {
		if dc := a.mqttSvc.MCPClient(deviceID); dc != nil {
			return dc, "mqtt"
		}
	}
	if a.sessions != nil {
		if dc := a.sessions.MCPClientForDevice(deviceID); dc != nil {
			return dc, "websocket"
		}
	}
	return nil, ""
}

func (a *App) mediaBaseURL(deps *xruntime.Deps, dc *mcp.DeviceClient, transport, reqHost string) string {
	if deps == nil || deps.Vision == nil {
		return ""
	}
	rh := dc.RequestHost()
	if rh == "" {
		rh = reqHost
	}
	return deps.Vision.BaseURL(rh, transport)
}

func mcpErrClass(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	var re *mcp.RPCError
	if errors.As(err, &re) {
		return "rpc_" + itoaSafe(re.Code)
	}
	return "transport"
}

func itoaSafe(v int) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func mcpErrorStatus(err error) int {
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusGatewayTimeout
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

func validateDeviceURL(raw string) error {
	return config.ValidateStrictHTTPURL(strings.TrimSpace(raw))
}

// DeviceMCPTools lists all device MCP tools (including user-only) with policy risk badges.
func (a *App) DeviceMCPTools(ctx context.Context, deviceID string) (any, int) {
	deps, release := a.prov.Acquire()
	if deps == nil {
		return map[string]any{"ok": false, "error": "runtime unavailable"}, http.StatusServiceUnavailable
	}
	defer release()
	dc, transport := a.mcpClientForDevice(deviceID)
	if dc == nil {
		a.obs.RecordDeviceCommand(deviceID, "mcp:tools", "", "error", "offline")
		return map[string]any{"ok": false, "error": "device is offline or MCP is unavailable"}, http.StatusNotFound
	}
	list, err := dc.ListAllTools(ctx)
	if err != nil {
		a.obs.RecordDeviceCommand(deviceID, "mcp:tools", transport, "error", mcpErrClass(err))
		return map[string]any{"ok": false, "error": "failed to list device tools"}, http.StatusBadGateway
	}
	version, visionCapable := dc.ProtocolInfo()
	items := make([]map[string]any, 0, len(list))
	for _, ti := range list {
		risk := mcpToolRisk(ti)
		enabled := true
		if risk == mcpRiskFirmware && !deps.Cfg.MCP.Device.AllowFirmwareTools {
			enabled = false
		}
		items = append(items, map[string]any{
			"name":         ti.Name,
			"description":  ti.Description,
			"input_schema": ti.InputSchema,
			"user_only":    ti.IsUserOnly(),
			"risk":         risk,
			"enabled":      enabled,
		})
	}
	return map[string]any{
		"ok":                   true,
		"transport":            transport,
		"protocol_version":     version,
		"vision_capable":       visionCapable,
		"allow_firmware_tools": deps.Cfg.MCP.Device.AllowFirmwareTools,
		"tools":                items,
	}, http.StatusOK
}

type deviceMCPCallReq struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Confirm   bool            `json:"confirm"`
}

// CallDeviceMCPTool invokes an arbitrary device MCP tool from the admin contour.
func (a *App) CallDeviceMCPTool(ctx context.Context, deviceID, _ string, body []byte) (any, int) {
	deps, release := a.prov.Acquire()
	if deps == nil {
		return map[string]any{"ok": false, "error": "runtime unavailable"}, http.StatusServiceUnavailable
	}
	defer release()

	var req deviceMCPCallReq
	if err := json.Unmarshal(body, &req); err != nil {
		return map[string]any{"ok": false, "error": "invalid json"}, http.StatusBadRequest
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return map[string]any{"ok": false, "error": "name is required"}, http.StatusBadRequest
	}
	args := req.Arguments
	if len(args) == 0 || strings.TrimSpace(string(args)) == "null" {
		args = json.RawMessage(`{}`)
	}
	var argObj map[string]json.RawMessage
	if err := json.Unmarshal(args, &argObj); err != nil || argObj == nil {
		return map[string]any{"ok": false, "error": "arguments must be a JSON object"}, http.StatusBadRequest
	}

	dc, transport := a.mcpClientForDevice(deviceID)
	if dc == nil {
		a.obs.RecordDeviceCommand(deviceID, "mcp:"+req.Name, "", "error", "offline")
		return map[string]any{"ok": false, "error": "device is offline or MCP is unavailable"}, http.StatusNotFound
	}

	list, err := dc.ListAllTools(ctx)
	if err != nil {
		a.obs.RecordDeviceCommand(deviceID, "mcp:"+req.Name, transport, "error", mcpErrClass(err))
		return map[string]any{"ok": false, "error": "failed to list device tools"}, http.StatusBadGateway
	}
	var found *mcp.ToolInfo
	for i := range list {
		if list[i].Name == req.Name {
			found = &list[i]
			break
		}
	}
	if found == nil {
		return map[string]any{"ok": false, "error": "unknown device tool"}, http.StatusBadRequest
	}
	risk := mcpToolRisk(*found)
	if risk == mcpRiskFirmware && !deps.Cfg.MCP.Device.AllowFirmwareTools {
		a.obs.RecordDeviceCommand(deviceID, "mcp:"+req.Name, transport, "error", "firmware_disabled")
		return map[string]any{"ok": false, "error": "firmware tools are disabled (mcp.device.allow_firmware_tools)"}, http.StatusForbidden
	}
	if risk != mcpRiskSafe && !req.Confirm {
		a.obs.RecordDeviceCommand(deviceID, "mcp:"+req.Name, transport, "error", "confirm_required")
		return map[string]any{"ok": false, "error": "confirmation required; pass confirm: true"}, http.StatusConflict
	}
	switch req.Name {
	case "self.upgrade_firmware", "self.assets.set_download_url", "self.screen.snapshot", "self.screen.preview_image":
		var u struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(args, &u); err != nil || strings.TrimSpace(u.URL) == "" {
			return map[string]any{"ok": false, "error": "url argument is required"}, http.StatusBadRequest
		}
		if err := validateDeviceURL(u.URL); err != nil {
			return map[string]any{"ok": false, "error": "invalid url"}, http.StatusBadRequest
		}
	}

	var timeout time.Duration
	if req.Name == "self.camera.take_photo" {
		timeout = deps.Cfg.MCP.ToolTimeout.D()
		if v := deps.Cfg.MCP.Device.Timeout.D(); v > timeout {
			timeout = v
		}
		if v := deps.Cfg.Vision.Timeout.D() + 10*time.Second; v > timeout {
			timeout = v
		}
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
	}
	res, err := dc.CallAdminTool(ctx, req.Name, args, timeout)
	if err != nil {
		code := mcpErrClass(err)
		a.obs.RecordDeviceCommand(deviceID, "mcp:"+req.Name, transport, "error", code)
		status := mcpErrorStatus(err)
		msg := "device tool call failed"
		if status == http.StatusGatewayTimeout {
			msg = "device tool call timed out"
		}
		return map[string]any{"ok": false, "error": msg}, status
	}
	isErr := res.IsError
	outcome := "ok"
	if isErr {
		outcome = "error"
	}
	errCode := ""
	if isErr {
		errCode = "tool_error"
	}
	a.obs.RecordDeviceCommand(deviceID, "mcp:"+req.Name, transport, outcome, errCode)
	return map[string]any{
		"ok":        !isErr,
		"transport": transport,
		"content":   res.FormatText(),
		"is_error":  isErr,
	}, http.StatusOK
}

// DeviceMCPSnapshot takes a device screen snapshot via devmedia upload and returns JPEG base64.
func (a *App) DeviceMCPSnapshot(ctx context.Context, deviceID, reqHost string, body []byte) (any, int) {
	deps, release := a.prov.Acquire()
	if deps == nil {
		return map[string]any{"ok": false, "error": "runtime unavailable"}, http.StatusServiceUnavailable
	}
	defer release()
	if a.devmediaStore == nil {
		return map[string]any{"ok": false, "error": "device media store unavailable"}, http.StatusServiceUnavailable
	}
	quality := deviceMCPDefaultQuality
	if len(bytes.TrimSpace(body)) > 0 {
		var req struct {
			Quality *int `json:"quality"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return map[string]any{"ok": false, "error": "invalid json"}, http.StatusBadRequest
		}
		if req.Quality != nil {
			quality = *req.Quality
		}
	}
	if quality < 1 || quality > 100 {
		return map[string]any{"ok": false, "error": "quality must be 1..100"}, http.StatusBadRequest
	}
	dc, transport := a.mcpClientForDevice(deviceID)
	if dc == nil {
		a.obs.RecordDeviceCommand(deviceID, "mcp:self.screen.snapshot", "", "error", "offline")
		return map[string]any{"ok": false, "error": "device is offline or MCP is unavailable"}, http.StatusNotFound
	}
	base := a.mediaBaseURL(deps, dc, transport, reqHost)
	if base == "" {
		return map[string]any{"ok": false, "error": "cannot determine public HTTP URL for device"}, http.StatusBadRequest
	}
	token, _, err := a.devmediaStore.CreateUploadSlot()
	if err != nil {
		return map[string]any{"ok": false, "error": "failed to allocate media slot"}, http.StatusServiceUnavailable
	}
	url := base + "/xiaozhi/device-media/upload/" + token + ".jpg"
	args, _ := json.Marshal(map[string]any{"url": url, "quality": quality})

	cctx, cancel := context.WithTimeout(ctx, deviceMCPMediaTimeout)
	defer cancel()
	res, callErr := dc.CallAdminTool(cctx, "self.screen.snapshot", args, deviceMCPMediaTimeout)
	data, ok := a.devmediaStore.TakeUpload(token)
	if callErr != nil {
		a.obs.RecordDeviceCommand(deviceID, "mcp:self.screen.snapshot", transport, "error", mcpErrClass(callErr))
		status := mcpErrorStatus(callErr)
		msg := "device snapshot failed"
		if status == http.StatusGatewayTimeout {
			msg = "device snapshot timed out"
		}
		return map[string]any{"ok": false, "error": msg}, status
	}
	if res.IsError {
		a.obs.RecordDeviceCommand(deviceID, "mcp:self.screen.snapshot", transport, "error", "tool_error")
		return map[string]any{"ok": false, "error": "device snapshot failed"}, http.StatusBadGateway
	}
	if !ok || len(data) == 0 {
		a.obs.RecordDeviceCommand(deviceID, "mcp:self.screen.snapshot", transport, "error", "no_upload")
		return map[string]any{"ok": false, "error": "screen snapshot was not uploaded"}, http.StatusBadGateway
	}
	a.obs.RecordDeviceCommand(deviceID, "mcp:self.screen.snapshot", transport, "ok", "")
	return map[string]any{
		"ok":           true,
		"transport":    transport,
		"content_type": "image/jpeg",
		"bytes":        len(data),
		"data_base64":  base64.StdEncoding.EncodeToString(data),
	}, http.StatusOK
}

// DeviceMCPPreview sends an image (multipart file or external URL) to the device screen.
func (a *App) DeviceMCPPreview(ctx context.Context, deviceID, reqHost, contentType string, body []byte) (any, int) {
	deps, release := a.prov.Acquire()
	if deps == nil {
		return map[string]any{"ok": false, "error": "runtime unavailable"}, http.StatusServiceUnavailable
	}
	defer release()
	if a.devmediaStore == nil {
		return map[string]any{"ok": false, "error": "device media store unavailable"}, http.StatusServiceUnavailable
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = ""
	}
	var urlStr string
	var previewToken string
	var previewBytes int
	if mediaType == "multipart/form-data" {
		boundary := params["boundary"]
		if boundary == "" {
			return map[string]any{"ok": false, "error": "invalid multipart boundary"}, http.StatusBadRequest
		}
		mr := multipart.NewReader(bytes.NewReader(body), boundary)
		lim := a.devmediaStore.Limits()
		var data []byte
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return map[string]any{"ok": false, "error": "invalid multipart form"}, http.StatusBadRequest
			}
			if part.FormName() == "file" {
				data, err = io.ReadAll(io.LimitReader(part, lim.MaxPreviewBytes+1))
				_ = part.Close()
				if err != nil {
					return map[string]any{"ok": false, "error": "invalid multipart form"}, http.StatusBadRequest
				}
				break
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 4096))
			_ = part.Close()
		}
		if len(data) == 0 {
			return map[string]any{"ok": false, "error": "file field is required"}, http.StatusBadRequest
		}
		if int64(len(data)) > lim.MaxPreviewBytes {
			return map[string]any{"ok": false, "error": "image too large"}, http.StatusRequestEntityTooLarge
		}
		if _, _, ok := devmedia.DetectImage(data); !ok {
			return map[string]any{"ok": false, "error": "unsupported image format"}, http.StatusBadRequest
		}
		dc, transport := a.mcpClientForDevice(deviceID)
		if dc == nil {
			a.obs.RecordDeviceCommand(deviceID, "mcp:self.screen.preview_image", "", "error", "offline")
			return map[string]any{"ok": false, "error": "device is offline or MCP is unavailable"}, http.StatusNotFound
		}
		base := a.mediaBaseURL(deps, dc, transport, reqHost)
		if base == "" {
			return map[string]any{"ok": false, "error": "cannot determine public HTTP URL for device"}, http.StatusBadRequest
		}
		token, _, ext, _, err := a.devmediaStore.PutPreview(data)
		if err != nil {
			return map[string]any{"ok": false, "error": "failed to store preview image"}, http.StatusBadRequest
		}
		previewToken = token
		previewBytes = len(data)
		urlStr = base + "/xiaozhi/device-media/preview/" + token + "." + ext
	} else {
		if len(body) > 4096 {
			return map[string]any{"ok": false, "error": "request body too large"}, http.StatusRequestEntityTooLarge
		}
		var req struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return map[string]any{"ok": false, "error": "invalid json"}, http.StatusBadRequest
		}
		urlStr = strings.TrimSpace(req.URL)
		if urlStr == "" {
			return map[string]any{"ok": false, "error": "url is required"}, http.StatusBadRequest
		}
		if err := validateDeviceURL(urlStr); err != nil {
			return map[string]any{"ok": false, "error": "invalid url"}, http.StatusBadRequest
		}
	}

	dc, transport := a.mcpClientForDevice(deviceID)
	if dc == nil {
		if previewToken != "" {
			a.devmediaStore.DeletePreview(previewToken)
		}
		a.obs.RecordDeviceCommand(deviceID, "mcp:self.screen.preview_image", "", "error", "offline")
		return map[string]any{"ok": false, "error": "device is offline or MCP is unavailable"}, http.StatusNotFound
	}
	args, _ := json.Marshal(map[string]any{"url": urlStr})
	cctx, cancel := context.WithTimeout(ctx, deviceMCPMediaTimeout)
	defer cancel()
	res, callErr := dc.CallAdminTool(cctx, "self.screen.preview_image", args, deviceMCPMediaTimeout)
	if callErr != nil || res.IsError {
		if previewToken != "" {
			a.devmediaStore.DeletePreview(previewToken)
		}
		if callErr != nil {
			a.obs.RecordDeviceCommand(deviceID, "mcp:self.screen.preview_image", transport, "error", mcpErrClass(callErr))
			status := mcpErrorStatus(callErr)
			msg := "device preview failed"
			if status == http.StatusGatewayTimeout {
				msg = "device preview timed out"
			}
			return map[string]any{"ok": false, "error": msg}, status
		}
		a.obs.RecordDeviceCommand(deviceID, "mcp:self.screen.preview_image", transport, "error", "tool_error")
		return map[string]any{"ok": false, "error": "device preview failed"}, http.StatusBadGateway
	}
	a.obs.RecordDeviceCommand(deviceID, "mcp:self.screen.preview_image", transport, "ok", "")
	return map[string]any{
		"ok":        true,
		"transport": transport,
		"bytes":     previewBytes,
	}, http.StatusOK
}
