package scheduler

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// TestRunPasswordRenewPuAccount 导入的 pu- 账号（本地 uid 是平台 UUID）在定时密码续期里
// 不能被 /user_info 返回的数字 uid 误判成「不同账号」：新票 JWT sub 是 pu-…，应认回同一人。
func TestRunPasswordRenewPuAccount(t *testing.T) {
	const pu = "pu-01a28ffd-6aef-769e-99b8-b43bf2a14f31"
	sub := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + pu + `","iss":"xiaohuanxiong.com/iam"}`))
	newTok := "eyJhbGciOiJub25lIn0." + sub + ".sig"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/iam/v1/auth/login/password/phone"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"access_token":"`+newTok+`","expires_at":`+
				strconvI64(time.Now().Add(30*24*time.Hour).UnixMilli())+`}}`)
		case r.URL.Path == "/user_info":
			_, _ = io.WriteString(w, `{"code":0,"data":{"id":"8741899","uuid":"u-bbba3d05","name":"RaccoonJayden"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	up.SetAPIHosts(srv.URL, srv.URL)
	p := pool.New("")
	dir := t.TempDir()
	a := &auth.Auth{Data: auth.Data{
		AccessToken: "old-token", RefreshToken: "old-token",
		ExpiresAt: time.Now().Add(24 * time.Hour).UnixMilli(), // 在 7 天续期窗口内
		UID:       pu, Nickname: "18088459473(RaccoonJayden)", Phone: "18088459473", NationCode: "86",
		Password: "Yy.123456", DeviceID: "dev-1",
		PlatformUserID: pu,
	}}
	a.FilePath = filepath.Join(dir, auth.FileNameFor(pu))
	if err := a.SaveAtomic(); err != nil {
		t.Fatalf("save: %v", err)
	}
	p.Add(a)

	s := New(Config{Pool: p, Upstream: up})
	renewed, failed := s.RunPasswordRenew()
	if renewed != 1 || failed != 0 {
		t.Fatalf("renewed=%d failed=%d，期望 1/0", renewed, failed)
	}
	got := p.AuthByUID(pu)
	if got == nil {
		t.Fatal("pu- 账号丢了")
	}
	if got.JWT() != newTok {
		t.Errorf("token 未更新: %q", got.JWT())
	}
	if got.UID != pu {
		t.Errorf("本地 uid 被改了: %q", got.UID)
	}
}
