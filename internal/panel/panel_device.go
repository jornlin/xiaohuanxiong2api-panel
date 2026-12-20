package panel

import (
	"encoding/json"
	"log"
	"net/http"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// 账号专属设备标识（clientDeviceId）的读取与回写。
//
// 背景（2026-12-13 实测）：小浣熊上游按「设备」绑定活跃会话——同一设备 ID
// 同时只能有一个账号在线，用同一设备切号会把前一个账号顶下线（session dead）。
// 所以每个账号必须独占一个 UUID，生成后永久固定、绝不复用。
//
// 外部工具（本地客户端领取脚本）加载账号前先 GET 这里拿 device_id，
// 写进客户端的 desktop-device-identity.json；领取成功后用 POST 回写（幂等）。

// accountDevice 返回该账号的设备标识；没有就生成并落盘。
//
// GET /panel/api/accounts/{uid}/device
func (p *Panel) accountDevice(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	id, changed, err := a.EnsureDeviceID()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "生成设备标识失败: "+err.Error())
		return
	}
	if changed {
		if err := a.SaveAtomic(); err != nil {
			writeErr(w, http.StatusInternalServerError, "设备标识落盘失败: "+err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"uid":       uid,
		"device_id": id,
		"created":   changed, // true = 本次新分配
	})
}

// accountDeviceSet 回写设备标识（幂等：已存在且相同直接成功；不同则拒绝，
// 因为换设备 ID 会让该账号在上游看来是新设备，可能触发风控）。
//
// POST /panel/api/accounts/{uid}/device  body {"device_id":"<uuid>"}
func (p *Panel) accountDeviceSet(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	var req struct {
		DeviceID string `json:"device_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil || req.DeviceID == "" {
		writeErr(w, http.StatusBadRequest, "device_id 必填")
		return
	}
	if !isUUID(req.DeviceID) {
		writeErr(w, http.StatusBadRequest, "device_id 必须是 UUID")
		return
	}
	cur := a.DeviceIDValue()
	if cur != "" && cur != req.DeviceID {
		// 已绑定过不同设备：拒绝覆盖，避免把账号推到"新设备"状态。
		writeErr(w, http.StatusConflict, "该账号已绑定其他设备标识（"+cur+"），不允许更换")
		return
	}
	if cur == req.DeviceID {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "device_id": cur, "unchanged": true})
		return
	}
	if err := a.SetDeviceIDAndSave(req.DeviceID); err != nil {
		writeErr(w, http.StatusInternalServerError, "回写失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "device_id": req.DeviceID, "unchanged": false})
}

// accountDeviceRotate 生成一个新的设备标识并立即落盘（面板「换设备ID」按钮）。
//
// 与 accountDeviceSet 不同：这里明确允许更换现有设备标识，生成的是全新的 UUID4，
// 不会与其他账号复用。调用方需确认该账号当前没有依赖旧设备身份的在线会话。
//
// POST /panel/api/accounts/{uid}/device/rotate
func (p *Panel) accountDeviceRotate(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	id := newDeviceID()
	if id == "" {
		writeErr(w, http.StatusInternalServerError, "生成设备标识失败")
		return
	}
	old := a.DeviceIDValue()
	if err := a.SetDeviceIDAndSave(id); err != nil {
		writeErr(w, http.StatusInternalServerError, "设备标识落盘失败: "+err.Error())
		return
	}
	log.Printf("panel: rotate device uid=%s %s -> %s", uid, old, id)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"uid":           uid,
		"old_device_id": old,
		"device_id":     id,
	})
}

// isUUID 粗校验 8-4-4-4-12 十六进制。
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

// newDeviceID 生成一个 UUID4 设备标识（与官方客户端 clientDeviceId 同形）。
func newDeviceID() string {
	id, err := auth.NewDeviceID()
	if err != nil {
		return ""
	}
	return id
}
