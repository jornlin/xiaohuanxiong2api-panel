package panel

import (
	"net/http"
	"testing"
)

// 面板「优先消耗」端点：prefer/unprefer 写池、overview 回显 preferred、preferred 列表一致。
func TestPreferredEndpoints(t *testing.T) {
	pn, _, p := newTestPanel(t)

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/prefer", "{}")
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("prefer: %d %v", code, body)
	}
	acc, _ := body["account"].(map[string]any)
	if acc == nil || acc["preferred"] != true {
		t.Fatalf("prefer 返回缺 preferred: %v", body)
	}
	st, _ := p.Status("u-1")
	if !st.Preferred {
		t.Error("池里 preferred 没置位")
	}

	_, ov := call(t, pn, http.MethodGet, "/panel/api/overview", "")
	row := ov["accounts"].([]any)[0].(map[string]any)
	if row["preferred"] != true {
		t.Errorf("overview 没回显 preferred: %v", row["preferred"])
	}

	_, pl := call(t, pn, http.MethodGet, "/panel/api/preferred", "")
	uids, _ := pl["uids"].([]any)
	if len(uids) != 1 || uids[0] != "u-1" {
		t.Errorf("preferred 列表 = %v", pl["uids"])
	}

	code, _ = call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/unprefer", "{}")
	if code != http.StatusOK {
		t.Fatalf("unprefer: %d", code)
	}
	if st, _ := p.Status("u-1"); st.Preferred {
		t.Error("unprefer 后池里仍 preferred")
	}
	if code, _ = call(t, pn, http.MethodPost, "/panel/api/accounts/nope/prefer", "{}"); code != http.StatusNotFound {
		t.Errorf("未知账号 prefer status = %d, want 404", code)
	}
}
