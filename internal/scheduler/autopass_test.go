package scheduler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// TestRunAutoPasswordInit 调度器每小时兜底：给没保存密码的有效号设随机密码 → 立即密码登录 → 落盘；
// 已有密码 / 已过期的号跳过；上游已设过密码（本地没有）的跳过不算失败。
func TestRunAutoPasswordInit(t *testing.T) {
	var mu sync.Mutex
	sets, logins := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/iam/v1/account/password/set"):
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["password"] == "" {
				w.WriteHeader(400)
				return
			}
			switch r.Header.Get("Authorization") {
			case "Bearer tok-u1":
				// u1：正常设密码
				sets++
				_, _ = io.WriteString(w, `{"code":0,"data":{}}`)
			case "Bearer tok-u2":
				// u2：上游已设过密码（本地没有）
				w.WriteHeader(401)
				_, _ = io.WriteString(w, `{"code":"AUTH_CREDENTIAL_INVALID","message":"password status cannot be changed"}`)
			default:
				w.WriteHeader(401)
			}
		case strings.HasSuffix(r.URL.Path, "/api/iam/v1/auth/login/password/phone"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["password"] == nil || body["phone"] == nil {
				w.WriteHeader(401)
				_, _ = io.WriteString(w, `{"code":"AUTH_ACCOUNT_OR_PASSWORD_INVALID","message":"password invalid"}`)
				return
			}
			logins++
			exp := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
			_, _ = io.WriteString(w, `{"code":0,"data":{"access_token":"new-u1","expires_at":`+strconvI64(exp)+`}}`)
		case r.URL.Path == "/user_info":
			_, _ = io.WriteString(w, `{"code":0,"data":{"id":"u1","name":"自动设密码"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	up.SetAPIHosts(srv.URL, srv.URL)
	dir := t.TempDir()
	p := pool.New("")
	add := func(uid, pw string, exp time.Duration) *auth.Auth {
		a := &auth.Auth{Data: auth.Data{
			AccessToken: "tok-" + uid, RefreshToken: "tok-" + uid,
			ExpiresAt: time.Now().Add(exp).UnixMilli(),
			UID:       uid, Nickname: uid, Phone: "1380000000" + uid, NationCode: "86", Password: pw,
			DeviceID: "m-" + uid,
		}}
		a.FilePath = filepath.Join(dir, auth.FileNameFor(uid))
		if err := a.SaveAtomic(); err != nil {
			t.Fatalf("save %s: %v", uid, err)
		}
		p.Add(a)
		return a
	}
	add("u1", "", 48*time.Hour)         // 没密码、有效 → 设密码
	add("u2", "", 48*time.Hour)         // 上游已设过 → 跳过
	add("u3", "saved-pw", 48*time.Hour) // 已有保存密码 → 跳过
	add("u4", "", -time.Hour)           // 已过期 → 跳过
	u5 := &auth.Auth{Data: auth.Data{
		AccessToken: "tok-u5", RefreshToken: "tok-u5", ExpiresAt: time.Now().Add(48 * time.Hour).UnixMilli(),
		UID: "u5", Nickname: "u5", DeviceID: "m-u5",
	}}
	u5.FilePath = filepath.Join(dir, auth.FileNameFor("u5"))
	_ = u5.SaveAtomic()
	p.Add(u5) // 缺手机号 → 跳过

	s := New(Config{Pool: p, Upstream: up})
	set, skipped, failed := s.RunAutoPasswordInit()
	if set != 1 || failed != 0 || skipped != 4 {
		t.Fatalf("set=%d skipped=%d failed=%d，期望 1/4/0", set, skipped, failed)
	}
	if sets != 1 || logins != 1 {
		t.Fatalf("上游调用 set=%d login=%d，期望 1/1", sets, logins)
	}
	u1 := p.AuthByUID("u1")
	if u1.PasswordValue() == "" {
		t.Fatal("u1 密码没保存")
	}
	if u1.JWT() != "new-u1" {
		t.Errorf("u1 没换成新票：%q", u1.JWT())
	}
	raw, _ := os.ReadFile(u1.FilePath)
	back, _ := auth.Parse(raw)
	if back.PasswordValue() != u1.PasswordValue() {
		t.Errorf("盘上密码 = %q，期望 %q", back.PasswordValue(), u1.PasswordValue())
	}
	if p.AuthByUID("u3").PasswordValue() != "saved-pw" {
		t.Error("已有密码被覆盖了")
	}
	if p.AuthByUID("u4").PasswordValue() != "" {
		t.Error("过期号不该被设密码")
	}
}

func strconvI64(v int64) string { b, _ := json.Marshal(v); return string(b) }
