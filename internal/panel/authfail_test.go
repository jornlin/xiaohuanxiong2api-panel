package panel

import (
	"net/http"
	"testing"
	"time"
)

// 批量刷新积分遇到 401 凭证失效 / 403 platform account unavailable 时，
// 必须自动禁用对应账号（用户可见的「刷新全部积分」入口）。
func TestBalanceBatchDisablesOnAuthFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		reason string
	}{
		{"401 凭证失效", http.StatusUnauthorized, `{"code":"AUTH_ACCESS_TOKEN_INVALID","message":"access token invalid"}`, "session dead"},
		{"403 平台禁用", http.StatusForbidden, `{"message":"platform account unavailable"}`, "platform account unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pn, _, _ := balTestPanel(t, 2, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/balance" || r.URL.Path == "/api/web/office/v3/setting_info" {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
					return true
				}
				return false
			})
			pn.BalanceStart()
			j := waitJob(t, pn, 20*time.Second)
			if j.Failed != 2 {
				t.Fatalf("刷新结果 = %+v，期望 2 个失败", j)
			}
			for _, uid := range []string{"u-0", "u-1"} {
				st, ok := pn.cfg.Pool.Status(uid)
				if !ok {
					t.Fatalf("账号 %s 不存在", uid)
				}
				if !st.Disabled {
					t.Errorf("账号 %s 遇到 %s 后未自动禁用", uid, tc.name)
				}
				if st.Reason != tc.reason {
					t.Errorf("账号 %s 禁用原因 = %q，期望 %q", uid, st.Reason, tc.reason)
				}
			}
		})
	}
}
