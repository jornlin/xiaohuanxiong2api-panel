package upstream

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// balancePayload 是 2026-11-19 线上抓到的余额响应样例（uid 已脱敏为模拟值 1000001）。
const balancePayload = `{"code":0,"message":"success","data":{
	"available_points":47524,
	"daily_points":0,
	"monthly_points":0,
	"reward_points":47524,
	"topup_points":0,
	"enterprise_topup_points":0,
	"total_chargeable_points":47524,
	"enterprise_reserved":false,
	"topup_frozen":false,
	"owner_type":"users",
	"owner_id":1000001}}`

func newBalanceServer(t *testing.T, payload string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/balance" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(srv.Close)
	up := New()
	up.SetAPIHosts(srv.URL, srv.URL)
	return up
}

// TestBalanceParsesChargeableAndOwner 新口径字段必须真的被解析出来：
// total_chargeable_points / frozen / owner 归属都是面板与选号要用的。
func TestBalanceParsesChargeableAndOwner(t *testing.T) {
	up := newBalanceServer(t, balancePayload)
	got, err := up.UserEntUsageDetail(&auth.Auth{Data: auth.Data{UID: "1000001"}})
	if err != nil {
		t.Fatalf("UserEntUsageDetail: %v", err)
	}
	if got.Remain != 47524 || got.Reward != 47524 || got.Daily != 0 {
		t.Errorf("余额桶 = %+v", got)
	}
	if !got.ChargeableKnown || got.Chargeable != 47524 {
		t.Errorf("可扣费积分 = %d known=%v，期望 47524/true", got.Chargeable, got.ChargeableKnown)
	}
	if !got.BucketsExact {
		t.Error("四桶齐全时应标记为权威拆分")
	}
	if got.Total != 0 {
		t.Errorf("国内积分没有总额，Total 应为 0（假分母修复），得到 %d", got.Total)
	}
	if got.TopupFrozen || got.EnterpriseReserved {
		t.Error("frozen/reserved 应为 false")
	}
	if got.OwnerID != "1000001" || got.OwnerMismatch {
		t.Errorf("归属 = %q mismatch=%v", got.OwnerID, got.OwnerMismatch)
	}
}

// TestBalanceOwnerMismatch 余额归属与本地 uid 不同 = 凭证串号，必须显式标记。
func TestBalanceOwnerMismatch(t *testing.T) {
	up := newBalanceServer(t, balancePayload)
	got, err := up.UserEntUsageDetail(&auth.Auth{Data: auth.Data{UID: "1111111"}})
	if err != nil {
		t.Fatalf("UserEntUsageDetail: %v", err)
	}
	if !got.OwnerMismatch {
		t.Fatal("owner_id=1000001、本地 uid=1111111，应判定为串号")
	}
}

// TestBalanceMissingBucketsAreZero 上游省略字段时必须按 0 处理：
// mustInt 的 -1 一旦写进池子，汇总会变负、构成条百分比算出负宽度。
func TestBalanceMissingBucketsAreZero(t *testing.T) {
	up := newBalanceServer(t, `{"code":0,"data":{"available_points":900}}`)
	got, err := up.UserEntUsageDetail(&auth.Auth{Data: auth.Data{UID: "u-1"}})
	if err != nil {
		t.Fatalf("UserEntUsageDetail: %v", err)
	}
	if got.Daily != 0 || got.Monthly != 0 || got.Reward != 0 || got.Topup != 0 {
		t.Errorf("缺失桶应钳成 0，得到 %+v", got)
	}
	if got.BucketsExact {
		t.Error("字段缺失时不是权威拆分")
	}
	if got.ChargeableKnown || got.Chargeable != 900 {
		t.Errorf("无 total_chargeable_points 时应回落到 available（known=false），得到 %d/%v",
			got.Chargeable, got.ChargeableKnown)
	}
}

// TestBills403QuietWindow v1 /bills 403 后应静默 30 分钟，不再逐号重打。
func TestBills403QuietWindow(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"code":403,"message":"forbidden"}`)
	}))
	defer srv.Close()
	up := New()
	up.SetAPIHosts(srv.URL, srv.URL)
	a := &auth.Auth{Data: auth.Data{UID: "u-1"}}

	if exp, pts := up.earliestBatchExpiry(a); exp != 0 || pts != 0 {
		t.Fatalf("403 时不应有到期信息：%d/%d", exp, pts)
	}
	up.earliestBatchExpiry(a) // 第二次：静默窗口内不应再发请求
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("静默窗口内仍在重打 v1 bills：命中 %d 次，期望 1 次", n)
	}
}

// 每日 300 分要靠 web 会话 setting_info 触发：桌面票 403 → web 续期 → 重试成功。
func TestEnsureWebSessionRefreshesToWeb(t *testing.T) {
	var gotRefreshPlatform string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/web/office/v3/setting_info":
			if r.Header.Get("x-client-platform") != "web" || r.Header.Get("Authorization") != "Bearer web-token" {
				w.Header().Set("X-TT-System-Error", "3")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"available_points":1234,`+
				`"point_grant_popups":[{"source":"daily","points":300}]}}`)
		case "/refresh":
			gotRefreshPlatform = r.Header.Get("x-client-platform")
			_, _ = io.WriteString(w, `{"code":0,"data":{"access_token":"web-token",`+
				`"refresh_token":"r2","user_id":"u-1"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	up := New()
	up.SetAgentHosts(srv.URL, srv.URL)
	up.SetAPIHosts(srv.URL, srv.URL)
	a := &auth.Auth{Data: auth.Data{AccessToken: "desktop-token", RefreshToken: "r1", UID: "u-1"}}

	refreshed, points, err := up.EnsureWebSession(a)
	if err != nil {
		t.Fatalf("EnsureWebSession: %v", err)
	}
	if !refreshed || points != 300 {
		t.Fatalf("refreshed=%v points=%d，期望 true/300", refreshed, points)
	}
	if gotRefreshPlatform != "web" {
		t.Errorf("续期必须带 web 平台头，实际 %q", gotRefreshPlatform)
	}
	if a.JWT() != "web-token" || a.RefreshTokenValue() != "r2" {
		t.Errorf("新票未写回账号：access=%q refresh=%q", a.JWT(), a.RefreshTokenValue())
	}
}

// TestBalanceExportArchiveOwnerSameAccount 导出 JSON 导入的账号：本地 uid 是平台 id
// （pu-…），owner_id 是数字 office uid；导出档案里记着这个 owner_id 时不算串号。
func TestBalanceExportArchiveOwnerSameAccount(t *testing.T) {
	up := newBalanceServer(t, balancePayload)
	a := &auth.Auth{Data: auth.Data{UID: "pu-00000000-0000-0000-0000-000000000001", OwnerID: "1000001"}}
	got, err := up.UserEntUsageDetail(a)
	if err != nil {
		t.Fatalf("UserEntUsageDetail: %v", err)
	}
	if got.OwnerMismatch {
		t.Fatal("导出档案记录的 owner_id 与余额一致，不应判串号")
	}
	// 档案 owner_id 对不上（真的串号）仍要报。
	b := &auth.Auth{Data: auth.Data{UID: "pu-x", OwnerID: "999"}}
	got2, _ := up.UserEntUsageDetail(b)
	if !got2.OwnerMismatch {
		t.Fatal("owner_id 与档案不一致仍应判串号")
	}
}

// TestBalanceAuthErrorPropagates：余额接口返回 401（凭证失效）或 403 账号被上游禁用时，
// UserEntUsageDetail 不能吞掉去回落 setting_info、最后伪装成「余额接口受限 403」——
// 否则批量刷新积分等调用方拿不到鉴权错误，账号永远不会被自动禁用。
func TestBalanceAuthErrorPropagates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   ErrKind
	}{
		{"401 凭证失效", 401, `{"code":"AUTH_ACCESS_TOKEN_INVALID","message":"access token invalid"}`, ErrSessionDead},
		{"403 平台禁用", 403, `{"message":"platform account unavailable"}`, ErrAccountDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			up := New()
			up.SetAPIHosts(srv.URL, srv.URL)
			_, err := up.UserEntUsageDetail(&auth.Auth{Data: auth.Data{UID: "u-1", AccessToken: "t"}})
			if err == nil {
				t.Fatal("期望返回鉴权错误，得到 nil")
			}
			var ue *Error
			if !errors.As(err, &ue) || ue.Kind != tc.want {
				t.Fatalf("错误 = %#v，期望 Kind=%v", err, tc.want)
			}
		})
	}
}
