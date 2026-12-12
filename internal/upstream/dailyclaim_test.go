package upstream

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

func newClaimAuth() *auth.Auth { return &auth.Auth{Data: auth.Data{AccessToken: "claim-token-abc", UID: "u-1"}} }

// TestPrepareDailyClaim 校验 prepare 请求路径/方法/body，并解析 claim_token。
func TestPrepareDailyClaim(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/web/points/v2/daily-claim/prepare" {
			t.Errorf("prepare 请求错误: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer claim-token-abc" {
			t.Errorf("缺少 Bearer 授权: %q", r.Header.Get("Authorization"))
		}
		raw, _ := io.ReadAll(r.Body)
		if string(raw) != "{}" {
			t.Errorf("prepare body 应为空对象，实际 %q", raw)
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"claim_token":"tok-1","business_date":"2026-12-12","points":300}}`)
	}))
	defer srv.Close()

	up := New()
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	got, err := up.PrepareDailyClaim(newClaimAuth())
	if err != nil {
		t.Fatalf("prepare 失败: %v", err)
	}
	if got.ClaimToken != "tok-1" || got.Points != 300 || got.BusinessDate != "2026-12-12" {
		t.Fatalf("prepare 解析错误: %+v", got)
	}
}

// TestClaimDailyPointsSuccess 校验 claim 请求体含 claim_token + captcha_param，并解析结果。
func TestClaimDailyPointsSuccess(t *testing.T) {
	var seen map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/web/points/v2/daily-claim" {
			t.Errorf("claim 路径错误: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&seen)
		_, _ = io.WriteString(w, `{"code":0,"data":{"status":"claimed","granted_points":300,"available_points":5449,"expire_at":"2026-12-19 24:00"}}`)
	}))
	defer srv.Close()

	up := New()
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	got, err := up.ClaimDailyPoints(newClaimAuth(), "tok-1", "CaptchaVerifyParam-xyz")
	if err != nil {
		t.Fatalf("claim 失败: %v", err)
	}
	if seen["claim_token"] != "tok-1" || seen["captcha_param"] != "CaptchaVerifyParam-xyz" {
		t.Fatalf("claim 请求体错误: %v", seen)
	}
	if got.Status != "claimed" || got.GrantedPoints != 300 || got.AvailablePoints != 5449 {
		t.Fatalf("claim 解析错误: %+v", got)
	}
}

// TestClaimDailyPointsCaptchaInvalid 校验 1000201 被归一成 DailyClaimError（便于面板按码提示）。
func TestClaimDailyPointsCaptchaInvalid(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"code":1000201,"message":"captcha_invalid"}`)
	}))
	defer srv.Close()

	up := New()
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	_, err := up.ClaimDailyPoints(newClaimAuth(), "tok-1", "bad")
	var de *DailyClaimError
	if !errors.As(err, &de) || de.Code != CodeDailyCaptchaInvalid {
		t.Fatalf("期望 DailyClaimError(1000201)，实际 %v", err)
	}
	if IsAlreadyClaimed(err) {
		t.Fatalf("1000201 不应被判为已领取")
	}
}

// TestClaimDailyPointsAlreadyClaimed 校验 1000204 判定为「今日已领取」终态。
func TestClaimDailyPointsAlreadyClaimed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"code":1000204,"message":"already_claimed"}`)
	}))
	defer srv.Close()

	up := New()
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	_, err := up.ClaimDailyPoints(newClaimAuth(), "tok-1", "p")
	if !IsAlreadyClaimed(err) {
		t.Fatalf("期望 1000204 判为已领取，实际 %v", err)
	}
}

// TestClaimDailyPointsRequiresCaptcha 校验空 captcha_param 在本地就被拒（不发请求）。
func TestClaimDailyPointsRequiresCaptcha(t *testing.T) {
	up := New()
	_, err := up.ClaimDailyPoints(newClaimAuth(), "tok-1", "")
	var de *DailyClaimError
	if !errors.As(err, &de) || de.Code != 100000 {
		t.Fatalf("空 captcha_param 应在本地被拒，实际 %v", err)
	}
}

// TestDailyPointClaimOf 校验 setting_info.daily_point_claim 解析。
func TestDailyPointClaimOf(t *testing.T) {
	data := map[string]any{
		"daily_point_claim": map[string]any{
			"enabled": true, "status": "claimable", "points": float64(300),
			"business_date_timestamp": float64(1797004800000),
		},
	}
	got := DailyPointClaimOf(data)
	if !got.Claimable() || got.Points != 300 || got.BusinessDateTimestamp != 1797004800000 {
		t.Fatalf("解析错误: %+v", got)
	}
	if DailyPointClaimOf(map[string]any{}).Claimable() {
		t.Fatalf("缺字段不应判为可领")
	}
}

// TestClientClaimHeaders 锁住每日积分必须用桌面客户端身份（不能用 web）。
func TestClientClaimHeaders(t *testing.T) {
	up := New()
	h := up.clientClaimHeaders(&auth.Auth{Data: auth.Data{AccessToken: "t"}})
	for k, want := range map[string]string{
		"X-Client-Name":     "raccoon-work",
		"X-Client-Platform": "desktop-macos",
		"X-Client-Version":  "1.3.1",
		"X-Client-Page":     "local-agent",
		"Authorization":     "Bearer t",
	} {
		if got := h[k]; got != want {
			t.Errorf("%s = %q，期望 %q", k, got, want)
		}
	}
	for _, bad := range []string{"Origin", "Referer", "x-client-platform"} {
		if _, ok := h[bad]; ok {
			t.Errorf("每日积分请求不应带 %s", bad)
		}
	}
}
