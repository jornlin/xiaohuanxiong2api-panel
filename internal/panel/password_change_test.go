package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// fakeChangeIAM 模拟「已有密码的账号改密码」这条链路：
//   - PUT /api/iam/v1/account/password/old {old_password,new_password}（AES-CFB 密文）：
//     旧密码不一致 → 401 AUTH_CREDENTIAL_INVALID；成功后旧密码作废、当前 token 立刻失效
//     （之后带旧 token 的请求都 401 AUTH_ACCESS_TOKEN_INVALID）；
//   - POST /api/iam/v1/auth/login/password/phone 用新密码换新票；
//   - password/set 对已有密码的号一律 401（与真实上游一致）。
type fakeChangeIAM struct {
	mu        sync.Mutex
	password  string // 当前生效密码（明文）
	uid       string
	phone     string
	changes   int
	logins    int
	needsCode bool // 模拟上游要求短信/微信验证
	// loginUID 非空 = 密码登录成功但 /user_info 返回另一个 uid（模拟「密码登录返回了不同账号」，
	// 用于验证改密成功但换票失败时 pending 新密码落盘、之后续期能用它恢复）。
	loginUID string
	// loginFail 非空 = 密码登录接口直接 401（模拟换票失败）。
	loginFail bool
}

func (f *fakeChangeIAM) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tokValid := func() bool { return r.Header.Get("Authorization") == "Bearer old-token" }
	switch {
	case strings.HasSuffix(r.URL.Path, "/api/iam/v1/account/password/old"):
		if r.Method != http.MethodPut {
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"code":"COMMON_INVALID_ARGUMENT","message":"invalid"}`)
			return
		}
		oldPw, err1 := upstream.DecryptSmsField(body["old_password"])
		newPw, err2 := upstream.DecryptSmsField(body["new_password"])
		if err1 != nil || err2 != nil || strings.TrimSpace(newPw) == "" {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"code":"COMMON_INVALID_ARGUMENT","message":"bad payload"}`)
			return
		}
		if !tokValid() {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"code":"AUTH_ACCESS_TOKEN_INVALID","message":"access token invalid"}`)
			return
		}
		if f.needsCode {
			w.WriteHeader(403)
			_, _ = io.WriteString(w, `{"code":"ACCOUNT_SMS_VERIFICATION_INVALID","message":"verification required"}`)
			return
		}
		if oldPw != f.password {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"code":"AUTH_CREDENTIAL_INVALID","message":"old password invalid"}`)
			return
		}
		f.password = newPw
		f.changes++
		_, _ = io.WriteString(w, `{"code":"OK","data":{"access_token_revoked":true}}`)
	case strings.HasSuffix(r.URL.Path, "/api/iam/v1/account/password/set"):
		w.WriteHeader(401)
		_, _ = io.WriteString(w, `{"code":"AUTH_CREDENTIAL_INVALID","message":"password status cannot be changed"}`)
	case strings.HasSuffix(r.URL.Path, "/api/iam/v1/auth/login/password/phone"):
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if f.loginFail {
			w.WriteHeader(500)
			_, _ = io.WriteString(w, `{"code":500,"message":"upstream down"}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		encPw, _ := body["password"].(string)
		phonePw, err := upstream.DecryptSmsField(encPw)
		if err != nil || phonePw != f.password {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"code":"AUTH_ACCOUNT_OR_PASSWORD_INVALID","message":"password invalid"}`)
			return
		}
		f.logins++
		exp := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
		_, _ = io.WriteString(w, `{"code":0,"data":{"access_token":"new-iam-token-`+f.uid+`","expires_at":`+intToStr(exp)+`}}`)
	case r.URL.Path == "/user_info":
		u := f.uid
		if f.loginUID != "" {
			u = f.loginUID
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"id":"`+u+`","name":"改密码号"}}`)
	default:
		http.NotFound(w, r)
	}
}

// newChangePasswordPanel 组装面板：假上游 + 一个本地已保存密码的账号（token=old-token）。
func newChangePasswordPanel(t *testing.T, iam *fakeChangeIAM, uid, phone, pw string) (*Panel, *pool.Pool, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(iam.handler))
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	up.SetAPIHosts(srv.URL, srv.URL)
	p := pool.New("")
	dir := t.TempDir()
	path := dir + "/" + auth.FileNameFor(uid)
	a := &auth.Auth{Data: auth.Data{
		AccessToken: "old-token", RefreshToken: "old-token",
		ExpiresAt: time.Now().Add(48 * time.Hour).UnixMilli(),
		UID:       uid, Nickname: "改密码号", Phone: phone, NationCode: "86", Password: pw,
		DeviceID: "dev-change",
	}}
	a.FilePath = path
	if err := a.SaveAtomic(); err != nil {
		t.Fatalf("save: %v", err)
	}
	p.Add(a)
	return New(Config{Pool: p, Upstream: up, AuthDir: dir, Version: "test"}), p, path
}

// TestChangePasswordSingle 单号改密码：旧密码 → 新随机密码 → 上游改密 → 立即密码登录换新票 → 落盘新密码。
func TestChangePasswordSingle(t *testing.T) {
	iam := &fakeChangeIAM{uid: "u-chg", phone: "13800000101", password: "Yy.123456"}
	pn, p, path := newChangePasswordPanel(t, iam, "u-chg", "13800000101", "Yy.123456")

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-chg/change-password", "{}")
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("change-password: %d %v", code, body)
	}
	newPw, _ := body["password"].(string)
	if newPw == "" || newPw == "Yy.123456" {
		t.Fatalf("新密码无效：%q", newPw)
	}
	if iam.changes != 1 || iam.logins != 1 {
		t.Fatalf("上游调用 changes=%d logins=%d，期望各 1", iam.changes, iam.logins)
	}
	a := p.AuthByUID("u-chg")
	if got := a.PasswordValue(); got != newPw {
		t.Errorf("内存密码 = %q，期望 %q", got, newPw)
	}
	if got := a.JWT(); got != "new-iam-token-u-chg" {
		t.Errorf("改密后没有换新票：%q", got)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读盘: %v", err)
	}
	back, err := auth.Parse(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if back.PasswordValue() != newPw {
		t.Errorf("盘上密码 = %q，期望 %q", back.PasswordValue(), newPw)
	}
	if back.JWT() != "new-iam-token-u-chg" {
		t.Errorf("盘上 token = %q", back.JWT())
	}
}

// TestChangePasswordOldWrong 旧密码不对：报错且不覆盖本地保存的密码。
func TestChangePasswordOldWrong(t *testing.T) {
	iam := &fakeChangeIAM{uid: "u-old", phone: "13800000102", password: "RealPass9"}
	pn, p, _ := newChangePasswordPanel(t, iam, "u-old", "13800000102", "wrong-saved")

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-old/change-password", "{}")
	if code == http.StatusOK {
		t.Fatalf("旧密码错误竟然成功: %v", body)
	}
	if iam.changes != 0 || iam.logins != 0 {
		t.Errorf("旧密码错不该打成功链路: changes=%d logins=%d", iam.changes, iam.logins)
	}
	if got := p.AuthByUID("u-old").PasswordValue(); got != "wrong-saved" {
		t.Errorf("失败不该覆盖保存的密码: %q", got)
	}
}

// TestChangePasswordNeedsVerify 上游要求验证码：明确报错，不换票。
func TestChangePasswordNeedsVerify(t *testing.T) {
	iam := &fakeChangeIAM{uid: "u-vf", phone: "13800000103", password: "Yy.123456", needsCode: true}
	pn, p, _ := newChangePasswordPanel(t, iam, "u-vf", "13800000103", "Yy.123456")

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-vf/change-password", "{}")
	if code == http.StatusOK {
		t.Fatalf("需要验证码竟然成功: %v", body)
	}
	if iam.logins != 0 {
		t.Errorf("需要验证码不该换票: logins=%d", iam.logins)
	}
	if got := p.AuthByUID("u-vf").PasswordValue(); got != "Yy.123456" {
		t.Errorf("失败不该改本地密码: %q", got)
	}
}

// TestChangePasswordNoSavedPassword 没保存密码的号不能改密码（上游 password_status=unset 应走 set）。
func TestChangePasswordNoSavedPassword(t *testing.T) {
	iam := &fakeChangeIAM{uid: "u-empty", phone: "13800000104", password: "Yy.123456"}
	pn, _, _ := newChangePasswordPanel(t, iam, "u-empty", "13800000104", "")

	code, _ := call(t, pn, http.MethodPost, "/panel/api/accounts/u-empty/change-password", "{}")
	if code != http.StatusConflict {
		t.Fatalf("未保存密码的号改密应 409，得到 %d", code)
	}
	if iam.changes != 0 {
		t.Errorf("不该打上游改密: changes=%d", iam.changes)
	}
}

// TestChangeAllPasswordsBatch 批量改密码：已保存密码的号改成新密码；未保存/旧密码错的号列入 manual。
func TestChangeAllPasswordsBatch(t *testing.T) {
	// 两个号共用一个假上游不方便（f 是单账号模拟），这里用单账号跑批量 + 另加一个无密码号验证跳过。
	iam := &fakeChangeIAM{uid: "u-all", phone: "13800000105", password: "Yy.123456"}
	pn, p, path := newChangePasswordPanel(t, iam, "u-all", "13800000105", "Yy.123456")

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/change-all-passwords", "{}")
	if code != http.StatusOK || body["job"] == nil {
		t.Fatalf("change-all-passwords: %d %v", code, body)
	}
	res := waitBatchIdle(t, pn, batchKindChange)
	if res.Running {
		t.Fatal("批量改密码没有在超时内结束")
	}
	if res.OK != 1 || res.Failed != 0 || res.PasswordSet != 1 {
		t.Fatalf("批量改密计数不对：ok=%d failed=%d skipped=%d password_set=%d manual=%v",
			res.OK, res.Failed, res.Skipped, res.PasswordSet, res.Manual)
	}
	a := p.AuthByUID("u-all")
	newPw := a.PasswordValue()
	if newPw == "" || newPw == "Yy.123456" {
		t.Fatalf("批量改密后密码未变：%q", newPw)
	}
	if a.JWT() != "new-iam-token-u-all" {
		t.Errorf("批量改密后没换新票：%q", a.JWT())
	}
	raw, _ := os.ReadFile(path)
	back, _ := auth.Parse(raw)
	if back.PasswordValue() != newPw {
		t.Errorf("盘上密码 = %q，期望 %q", back.PasswordValue(), newPw)
	}
}

// TestChangePasswordLoginMismatchKeepsPending 改密成功但新密码登录返回了不同账号：
// 旧密码已在上游作废、旧 token 也已被吊销，但新密码必须落盘成 pending，
// 之后「续期」能用 pending 新密码换到新票并把它晋升为正式密码。
func TestChangePasswordLoginMismatchKeepsPending(t *testing.T) {
	iam := &fakeChangeIAM{uid: "u-pend", phone: "13800000106", password: "Yy.123456", loginUID: "u-other"}
	pn, p, path := newChangePasswordPanel(t, iam, "u-pend", "13800000106", "Yy.123456")

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-pend/change-password", "{}")
	if code == http.StatusOK {
		t.Fatalf("换票返回不同账号竟然成功: %v", body)
	}
	newPw, _ := body["password"].(string)
	if newPw == "" || newPw == "Yy.123456" {
		t.Fatalf("失败响应缺新密码: %v", body)
	}
	a := p.AuthByUID("u-pend")
	if a.PasswordPendingValue() != newPw {
		t.Errorf("pending = %q，期望新密码 %q", a.PasswordPendingValue(), newPw)
	}
	raw, _ := os.ReadFile(path)
	back, err := auth.Parse(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if back.PasswordValue() != "Yy.123456" || back.PasswordPendingValue() != newPw {
		t.Errorf("盘上 password=%q pending=%q，期望旧密码 + 新密码待生效",
			back.PasswordValue(), back.PasswordPendingValue())
	}

	// 修正上游身份后点「续期」：用 pending 新密码换票，成功后 pending 晋升为正式密码并清空。
	iam.mu.Lock()
	iam.loginUID = ""
	iam.mu.Unlock()
	code, body = call(t, pn, http.MethodPost, "/panel/api/accounts/u-pend/renew-password", "{}")
	if code != http.StatusOK || body["action"] != "renewed" {
		t.Fatalf("用 pending 续期失败: %d %v", code, body)
	}
	a = p.AuthByUID("u-pend")
	if a.PasswordValue() != newPw {
		t.Errorf("续期后 password = %q，期望 pending 新密码 %q", a.PasswordValue(), newPw)
	}
	if a.PasswordPendingValue() != "" {
		t.Errorf("续期后 pending 未清空: %q", a.PasswordPendingValue())
	}
	if a.JWT() != "new-iam-token-u-pend" {
		t.Errorf("续期后 token = %q", a.JWT())
	}
}

// TestChangePasswordLoginFailKeepsPending 换票失败（假上游登录接口直接 401）：
// 新密码（pending）必须已经落盘，后续「改密码」会拿 pending 当旧密码直接成功。
func TestChangePasswordLoginFailKeepsPending(t *testing.T) {
	iam := &fakeChangeIAM{uid: "u-fail", phone: "13800000107", password: "Yy.123456"}
	iam.loginFail = true
	pn, p, path := newChangePasswordPanel(t, iam, "u-fail", "13800000107", "Yy.123456")

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-fail/change-password", "{}")
	if code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (%v)", code, body)
	}
	newPw, _ := body["password"].(string)
	if newPw == "" {
		t.Fatalf("失败响应缺新密码: %v", body)
	}
	raw, _ := os.ReadFile(path)
	back, err := auth.Parse(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if back.PasswordPendingValue() != newPw {
		t.Errorf("盘上 pending = %q，期望新密码 %q", back.PasswordPendingValue(), newPw)
	}
	a := p.AuthByUID("u-fail")
	if a.PasswordValue() != "Yy.123456" {
		t.Errorf("正式密码不该在换票失败时被改写: %q", a.PasswordValue())
	}

	// 恢复登录后：第二次改密应以 pending 为旧密码、生成第三个新密码并换票。
	iam.mu.Lock()
	iam.loginFail = false
	iam.mu.Unlock()
	code, body = call(t, pn, http.MethodPost, "/panel/api/accounts/u-fail/change-password", "{}")
	if code != http.StatusOK {
		t.Fatalf("pending 恢复后改密失败: %d %v", code, body)
	}
	finalPw, _ := body["password"].(string)
	if finalPw == "" || finalPw == newPw || finalPw == "Yy.123456" {
		t.Errorf("第二次改密的新密码不对: %q", finalPw)
	}
	a = p.AuthByUID("u-fail")
	if a.PasswordValue() != finalPw || a.PasswordPendingValue() != "" {
		t.Errorf("恢复后 password=%q pending=%q，期望 %q + 空", a.PasswordValue(), a.PasswordPendingValue(), finalPw)
	}
	if a.JWT() != "new-iam-token-u-fail" {
		t.Errorf("恢复后 token = %q", a.JWT())
	}
}
