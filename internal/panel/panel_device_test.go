package panel

import (
	"net/http"
	"testing"
)

func TestAccountDeviceRotate(t *testing.T) {
	pn, _, p := newTestPanel(t)
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/device/rotate", "{}")
	if code != http.StatusOK {
		t.Fatalf("status = %d, body = %v", code, body)
	}
	if body["old_device_id"] != "m-1" {
		t.Errorf("old_device_id = %v", body["old_device_id"])
	}
	id, _ := body["device_id"].(string)
	if !isUUID(id) {
		t.Fatalf("device_id 不是 UUID: %q", id)
	}
	if id == "m-1" {
		t.Errorf("device_id 没变")
	}
	if got := p.AuthByUID("u-1").DeviceIDValue(); got != id {
		t.Errorf("落盘值 = %q, want %q", got, id)
	}

	// 第二次更换应生成另一个新 UUID。
	code, body = call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/device/rotate", "{}")
	if code != http.StatusOK {
		t.Fatalf("second status = %d, body = %v", code, body)
	}
	id2, _ := body["device_id"].(string)
	if id2 == id || !isUUID(id2) {
		t.Errorf("第二次 device_id = %q（首个 %q）", id2, id)
	}
	if body["old_device_id"] != id {
		t.Errorf("old_device_id = %v, want %q", body["old_device_id"], id)
	}

	code, _ = call(t, pn, http.MethodPost, "/panel/api/accounts/nope/device/rotate", "{}")
	if code != http.StatusNotFound {
		t.Errorf("未知账号 status = %d, want 404", code)
	}
}
