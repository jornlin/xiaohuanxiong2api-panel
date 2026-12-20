package panel

import (
	"net/http"
	"testing"
)

// TestPasswordMismatchRecordedAndShown 密码登录返回了不同账号：旧凭证不覆盖，但要在
// 账号快照里留下标记（面板密码列红标 + 可筛选），重新填写密码成功后清掉。
func TestPasswordMismatchRecordedAndShown(t *testing.T) {
	iam := &fakeIAM{uid: "u-mm", phone: "13800000011", password: "enc-pw", loginUID: "u-other"}
	pn, p, _ := newAutoPasswordPanel(t, iam, "u-mm", "13800000011", "saved-pw")

	// 1) 单号密码续期：上游返回 u-other → 报错，旧凭证保留，快照带 password_mismatch。
	code, _ := call(t, pn, http.MethodPost, "/panel/api/accounts/u-mm/renew-password", "{}")
	if code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", code)
	}
	if got := p.AuthByUID("u-mm").JWT(); got != "old-token" {
		t.Errorf("旧凭证被覆盖：%q", got)
	}
	_, ov := call(t, pn, http.MethodGet, "/panel/api/overview", "")
	row := ov["accounts"].([]any)[0].(map[string]any)
	if row["password_mismatch"] == nil || row["password_mismatch"] == "" {
		t.Fatalf("overview 没带 password_mismatch: %v", row)
	}
	if row["password_mismatch_at"] == nil {
		t.Errorf("overview 缺 password_mismatch_at: %v", row)
	}

	// 2) 全池密码续期：返回不同账号也算「需人工」（带原因），并且仍保留标记。
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/renew-all", "{}")
	if code != http.StatusOK || body["job"] == nil {
		t.Fatalf("renew-all: %d %v", code, body)
	}
	res := waitBatchIdle(t, pn, batchKindRenew)
	if len(res.Manual) != 1 || res.Manual[0] != "u-mm" {
		t.Errorf("manual = %v, want [u-mm]", res.Manual)
	}
	if res.ManualDetails["u-mm"] == "" {
		t.Errorf("manual_details 缺原因: %v", res.ManualDetails)
	}

	// 3) 重新填写正确密码（上游返回本地 uid）→ 续期成功并清空异常标记。
	iam.mu.Lock()
	iam.loginUID = ""
	iam.mu.Unlock()
	code, body = call(t, pn, http.MethodPost, "/panel/api/accounts/u-mm/password", `{"password":"new-pw"}`)
	if code != http.StatusOK || body["action"] != "password_verified" {
		t.Fatalf("password verify: %d %v", code, body)
	}
	a := p.AuthByUID("u-mm")
	if msg, _ := a.PasswordMismatchInfo(); msg != "" {
		t.Errorf("成功后未清空 mismatch: %q", msg)
	}
	_, ov = call(t, pn, http.MethodGet, "/panel/api/overview", "")
	row = ov["accounts"].([]any)[0].(map[string]any)
	if _, ok := row["password_mismatch"]; ok {
		t.Errorf("成功后 overview 仍有 password_mismatch: %v", row["password_mismatch"])
	}
}
