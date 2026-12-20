package panel

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// pu- 账号与数字 uid 是同一个人的两套身份：
//   - 导出 JSON / IAM JWT 里是平台 UUID（pu-…，JWT 的 sub）；
//   - /user_info 返回的 data.id 是旧数字 uid（874xxxx），uuid 才是 pu-…。
//
// 密码登录后 LoginWithPassword 用 GetUserInfo 拿到的是数字 id，直接和本地 pu-… 比较
// 必然「不一致」，导入的账号就永远续期不了。这里模拟真实上游：账号同时持有两个 id。
type fakeDualIDIAM struct {
	password string
	numID    string // /user_info 的 id（数字 uid）
	puID     string // /user_info 的 uuid / JWT sub
	phone    string
}

func (f *fakeDualIDIAM) handler(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/iam/v1/auth/login/password/phone":
		// 新票是 IAM JWT：payload.sub = puID（与导出里的 IAM JWT 一致）。
		exp := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
		_, _ = w.Write([]byte(`{"code":0,"data":{"access_token":"` + jwtFor(f.puID) + `","expires_at":` + intToStr(exp) + `}}`))
	case r.URL.Path == "/user_info":
		// 真实上游：id 是数字 uid，uuid 是另一套 u-…（与 pu- 不同）。
		_, _ = w.Write([]byte(`{"code":0,"data":{"id":"` + f.numID + `","uuid":"u-other-uuid","name":"双身份号"}}`))
	default:
		http.NotFound(w, r)
	}
}

func newDualIDPanel(t *testing.T, iam *fakeDualIDIAM, uid, phone, pw string) (*Panel, *pool.Pool) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(iam.handler))
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	up.SetAPIHosts(srv.URL, srv.URL)
	p := pool.New("")
	dir := t.TempDir()
	a := &auth.Auth{Data: auth.Data{
		AccessToken: "old-token", RefreshToken: "old-token",
		ExpiresAt: time.Now().Add(48 * time.Hour).UnixMilli(),
		UID:       uid, Nickname: "双身份号", Phone: phone, NationCode: "86", Password: pw,
		DeviceID: "dev-1",
	}}
	a.FilePath = dir + "/" + auth.FileNameFor(uid)
	if err := a.SaveAtomic(); err != nil {
		t.Fatalf("save: %v", err)
	}
	p.Add(a)
	return New(Config{Pool: p, Upstream: up, AuthDir: dir, Version: "test"}), p
}

// TestRenewPasswordPuAccount 导入的 pu- 账号点「密码续期」不该因为 /user_info 的 id 是
// 数字 uid 而报「密码不一致」；应续期成功并保留 pu- 作为本地 uid。
func TestRenewPasswordPuAccount(t *testing.T) {
	iam := &fakeDualIDIAM{password: "Yy.123456", numID: "8741899", puID: "pu-01a28ffd-6aef-769e-99b8-b43bf2a14f31", phone: "18088459473"}
	pn, p := newDualIDPanel(t, iam, iam.puID, iam.phone, iam.password)

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/"+iam.puID+"/renew-password", "{}")
	if code != http.StatusOK || body["action"] != "renewed" {
		t.Fatalf("pu- 账号续期失败: status=%d body=%v", code, body)
	}
	a := p.AuthByUID(iam.puID)
	if a == nil {
		t.Fatal("续期后 pu- 账号丢了")
	}
	if got := a.JWT(); got != jwtFor(iam.puID) {
		t.Errorf("凭证没换成新票: %q", got)
	}
	if msg, _ := a.PasswordMismatchInfo(); msg != "" {
		t.Errorf("不应该有密码不一致标记: %q", msg)
	}
	// 数字 uid 不应被当成另一个账号顶进池里。
	if p.AuthByUID(iam.numID) != nil {
		t.Errorf("数字 uid %s 不应单独入池", iam.numID)
	}

	// 全池续期同样应成功，不再进 manual。
	code, body = call(t, pn, http.MethodPost, "/panel/api/accounts/renew-all", "{}")
	if code != http.StatusOK || body["job"] == nil {
		t.Fatalf("renew-all: %d %v", code, body)
	}
	res := waitBatchIdle(t, pn, batchKindRenew)
	if len(res.Manual) != 0 {
		t.Errorf("全池续期仍有 manual=%v details=%v", res.Manual, res.ManualDetails)
	}
}

// TestRenewPasswordNumericAccountUsesUUID /user_info 的 uuid 与本地数字 uid 不同（大号 UUID，
// 本地存的是数字 uid）时，也认作同一账号；本地数字 uid 保持不变（不悄悄改成 UUID）。
func TestRenewPasswordNumericAccountUsesUUID(t *testing.T) {
	iam := &fakeDualIDIAM{password: "pw-1", numID: "8741899", puID: "pu-01a28ffd-6aef-769e-99b8-b43bf2a14f31", phone: "18088459473"}
	pn, p := newDualIDPanel(t, iam, iam.numID, iam.phone, iam.password)

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/"+iam.numID+"/renew-password", "{}")
	if code != http.StatusOK || body["action"] != "renewed" {
		t.Fatalf("数字 uid 账号续期失败: status=%d body=%v", code, body)
	}
	if a := p.AuthByUID(iam.numID); a == nil || a.JWT() != jwtFor(iam.puID) {
		t.Errorf("数字 uid 账号新票没写回: %v", a)
	}
}

// TestRenewPasswordDifferentPersonStillMismatch 真·串号（两个 id 都对不上）仍要报不一致。
func TestRenewPasswordDifferentPersonStillMismatch(t *testing.T) {
	iam := &fakeDualIDIAM{password: "pw-1", numID: "9999999", puID: "pu-other-person", phone: "13800000099"}
	pn, p := newDualIDPanel(t, iam, "pu-local-person", iam.phone, iam.password)

	code, _ := call(t, pn, http.MethodPost, "/panel/api/accounts/pu-local-person/renew-password", "{}")
	if code != http.StatusBadGateway {
		t.Fatalf("真串号应报 502，得到 %d", code)
	}
	a := p.AuthByUID("pu-local-person")
	if a.JWT() != "old-token" {
		t.Errorf("真串号时旧凭证被覆盖: %q", a.JWT())
	}
	if msg, _ := a.PasswordMismatchInfo(); msg == "" {
		t.Error("真串号应留下 password_mismatch 标记")
	}
}

// TestLoginWithPasswordReturnsBothIDs LoginWithPassword 的 Auth 上应保留 /user_info 的两个 id。
func TestLoginWithPasswordReturnsBothIDs(t *testing.T) {
	iam := &fakeDualIDIAM{password: "pw-1", numID: "8741899", puID: "pu-01a28ffd-6aef-769e-99b8-b43bf2a14f31", phone: "18088459473"}
	srv := httptest.NewServer(http.HandlerFunc(iam.handler))
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	up.SetAPIHosts(srv.URL, srv.URL)
	fresh, err := up.LoginWithPassword("86", iam.phone, iam.password)
	if err != nil {
		t.Fatalf("LoginWithPassword: %v", err)
	}
	if fresh.UID != iam.numID {
		t.Errorf("fresh.UID 应为 /user_info 的 id：%q", fresh.UID)
	}
	if fresh.PlatformUserID != iam.puID {
		t.Errorf("fresh.PlatformUserID 应为 /user_info 的 uuid：%q", fresh.PlatformUserID)
	}
}

// jwtFor 造一个三段式 JWT，payload.sub=sub（LoginWithPassword 从 sub 取平台 UUID）。
func jwtFor(sub string) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	p := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + sub + `","iss":"xiaohuanxiong.com/iam"}`))
	return h + "." + p + ".sig"
}
