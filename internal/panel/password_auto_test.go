package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// 假 IAM 域：PUT /api/iam/v1/account/password/set + POST /api/iam/v1/auth/login/password/phone。
// 行为复刻真实上游：
//   - set 成功返回 200，之后旧 token 立刻 401；
//   - 已设过密码再 set → 401 AUTH_CREDENTIAL_INVALID "password status cannot be changed"；
//   - 密码登录换新 token（30 天），不依赖旧 token。
type fakeIAM struct {
	mu       sync.Mutex
	password string // 已设密码（空 = 未设）
	uid      string
	phone    string
	sets     int
	logins   int
	// loginUID 非空 = 密码登录成功但返回的是这个账号（模拟「密码登录返回了不同账号」）。
	loginUID string
}

func (f *fakeIAM) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path
	if strings.HasSuffix(path, "/api/iam/v1/account/password/set") {
		if r.Method != http.MethodPut {
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["password"] == "" {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"code":"COMMON_INVALID_ARGUMENT","message":"password required"}`)
			return
		}
		f.sets++
		authz := r.Header.Get("Authorization")
		if !strings.HasPrefix(authz, "Bearer ") {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"code":"AUTH_CREDENTIAL_INVALID","message":"unauthorized"}`)
			return
		}
		if f.password != "" {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"code":"AUTH_CREDENTIAL_INVALID","message":"password status cannot be changed"}`)
			return
		}
		f.password = body["password"]
		_, _ = io.WriteString(w, `{"code":0,"data":{}}`)
		return
	}
	if strings.HasSuffix(path, "/api/iam/v1/auth/login/password/phone") {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if f.password == "" || body["password"] == nil || body["phone"] == nil {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"code":"AUTH_ACCOUNT_OR_PASSWORD_INVALID","message":"password invalid"}`)
			return
		}
		f.logins++
		exp := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
		loginUID := f.uid
		if f.loginUID != "" {
			loginUID = f.loginUID
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"access_token":"new-iam-token-`+loginUID+`","expires_at":`+intToStr(exp)+`}}`)
		return
	}
	if path == "/user_info" {
		uid := f.uid
		if f.loginUID != "" {
			uid = f.loginUID
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"id":"`+uid+`","name":"自动设密码号"}}`)
		return
	}
	http.NotFound(w, r)
}

func intToStr(v int64) string { return strconv.FormatInt(v, 10) }

func newAutoPasswordPanel(t *testing.T, iam *fakeIAM, uid, phone string, password string) (*Panel, *pool.Pool, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(iam.handler))
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	up.SetAPIHosts(srv.URL, srv.URL)
	p := pool.New("")
	dir := t.TempDir()
	path := filepath.Join(dir, auth.FileNameFor(uid))
	a := &auth.Auth{Data: auth.Data{
		AccessToken: "old-token", RefreshToken: "old-token",
		ExpiresAt: time.Now().Add(48 * time.Hour).UnixMilli(),
		UID:       uid, Nickname: "测试号", Phone: phone, NationCode: "86", Password: password,
		DeviceID: "m-1",
	}}
	a.FilePath = path
	if err := a.SaveAtomic(); err != nil {
		t.Fatalf("save: %v", err)
	}
	p.Add(a)
	pn := New(Config{Pool: p, Upstream: up, AuthDir: dir, Version: "test"})
	return pn, p, path
}

// TestAutoInitPasswordSavesAndRenews 入池后自动设密码：随机密码 → 设密码 → 立即密码登录 → 写盘。
func TestAutoInitPasswordSavesAndRenews(t *testing.T) {
	iam := &fakeIAM{uid: "u-auto", phone: "13800000000"}
	pn, p, path := newAutoPasswordPanel(t, iam, "u-auto", "13800000000", "")

	pw, err := pn.autoInitAccountPassword("u-auto")
	if err != nil {
		t.Fatalf("autoInitAccountPassword: %v", err)
	}
	if pw == "" || pw == "old-password" {
		t.Fatalf("密码没生成：%q", pw)
	}
	if iam.sets != 1 || iam.logins != 1 {
		t.Fatalf("上游调用 set=%d login=%d，期望各 1", iam.sets, iam.logins)
	}
	a := p.AuthByUID("u-auto")
	if got := a.PasswordValue(); got != pw {
		t.Errorf("内存密码 = %q，期望 %q", got, pw)
	}
	if got := a.JWT(); got != "new-iam-token-u-auto" {
		t.Errorf("设密码后没有换新票：%q", got)
	}
	// 落盘后重启能读回来（后续续期靠它）。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读盘: %v", err)
	}
	back, err := auth.Parse(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if back.PasswordValue() != pw {
		t.Errorf("盘上密码 = %q，期望 %q", back.PasswordValue(), pw)
	}
	if back.JWT() != "new-iam-token-u-auto" {
		t.Errorf("盘上 token = %q", back.JWT())
	}

	// 幂等：已有保存密码再调不会打上游、不会覆盖密码。
	pw2, err := pn.autoInitAccountPassword("u-auto")
	if err != nil || pw2 != pw {
		t.Fatalf("重复调用 = %q, %v；期望复用旧密码", pw2, err)
	}
	if iam.sets != 1 || iam.logins != 1 {
		t.Errorf("重复调用不该再打上游：set=%d login=%d", iam.sets, iam.logins)
	}
}

// TestAutoInitPasswordAlreadySet 上游已设过密码（本地没保存）→ 明确报 ErrPasswordAlreadySet，不换票。
func TestAutoInitPasswordAlreadySet(t *testing.T) {
	iam := &fakeIAM{uid: "u-set", phone: "13800000001", password: "enc-existing"}
	pn, p, _ := newAutoPasswordPanel(t, iam, "u-set", "13800000001", "")

	_, err := pn.autoInitAccountPassword("u-set")
	if err == nil || !strings.Contains(err.Error(), "已设置过密码") {
		t.Fatalf("期望 ErrPasswordAlreadySet，得到 %v", err)
	}
	a := p.AuthByUID("u-set")
	if a.PasswordValue() != "" {
		t.Errorf("失败不该写入密码：%q", a.PasswordValue())
	}
	if a.JWT() != "old-token" {
		t.Errorf("失败不该换票：%q", a.JWT())
	}
}

// TestAutoPasswordEndpoint 面板「自动设密码」接口。
func TestAutoPasswordEndpoint(t *testing.T) {
	iam := &fakeIAM{uid: "u-ep", phone: "13800000002"}
	pn, _, _ := newAutoPasswordPanel(t, iam, "u-ep", "13800000002", "")
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-ep/auto-password", "{}")
	if code != http.StatusOK || body["action"] != "password_set" {
		t.Fatalf("status=%d body=%v", code, body)
	}
	// 再调一次：已保存密码，接口仍 200 且返回同一个密码（幂等）。
	code2, body2 := call(t, pn, http.MethodPost, "/panel/api/accounts/u-ep/auto-password", "{}")
	if code2 != http.StatusOK || body2["password"] != body["password"] {
		t.Fatalf("幂等调用 status=%d body=%v", code2, body2)
	}
	// 密码列读得到。
	code3, body3 := call(t, pn, http.MethodGet, "/panel/api/accounts/u-ep/password", "")
	if code3 != http.StatusOK || body3["has_password"] != true {
		t.Fatalf("密码查看 status=%d body=%v", code3, body3)
	}
}

// TestSaveAccountInheritsPassword 重新登录（同 uid 再入池）不会冲掉已保存的密码/手机号/设备 ID。
func TestSaveAccountInheritsPassword(t *testing.T) {
	iam := &fakeIAM{uid: "u-re", phone: "13800000009"}
	pn, p, path := newAutoPasswordPanel(t, iam, "u-re", "13800000009", "saved-secret")
	// 模拟一次重新登录：上游只给了新票，没有任何附加字段。
	fresh := &auth.Auth{Data: auth.Data{
		AccessToken: "relogin-token", RefreshToken: "relogin-token",
		ExpiresAt: time.Now().Add(30 * 24 * time.Hour).UnixMilli(),
		UID:       "u-re", Nickname: "重登号",
	}}
	if _, _, err := pn.saveAccount(fresh); err != nil {
		t.Fatalf("saveAccount: %v", err)
	}
	a := p.AuthByUID("u-re")
	if a.PasswordValue() != "saved-secret" {
		t.Errorf("重登后密码丢了：%q", a.PasswordValue())
	}
	if phone, _ := a.PhoneValue(); phone != "13800000009" {
		t.Errorf("重登后手机号丢了：%q", phone)
	}
	if a.DeviceIDValue() == "" {
		t.Error("重登后设备 ID 丢了")
	}
	if a.JWT() != "relogin-token" {
		t.Errorf("新票没生效：%q", a.JWT())
	}
	raw, _ := os.ReadFile(path)
	back, _ := auth.Parse(raw)
	if back.PasswordValue() != "saved-secret" {
		t.Errorf("盘上密码被冲掉：%q", back.PasswordValue())
	}
}
