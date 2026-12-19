package scheduler

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// TestClaimNewcomerNowForcesUpstream 面板上的手动领取不受进程内「已问过」标记限制：
// 显式点一次就该真问上游一次（标记只是省幂等请求，不是「已领到」的凭据）。
func TestClaimNewcomerNowForcesUpstream(t *testing.T) {
	mobileCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/web/desktop/v1/login/points/grant":
			_, _ = io.WriteString(w, `{"code":0,"data":{"granted":false,"popup":null}}`)
		case "/api/web/mobile/v1/login/points/grant":
			mobileCalls++
			_, _ = io.WriteString(w, `{"code":0,"data":{"granted":false,"popup":null}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	up := upstream.New()
	up.SetAPIHosts(srv.URL, srv.URL)
	p := pool.New("")
	p.Add(&auth.Auth{Data: auth.Data{
		AccessToken: "dt", ExpiresAt: time.Now().Add(48 * time.Hour).UnixMilli(), UID: "u-2",
	}})
	s := New(Config{Pool: p, Upstream: up, KeepaliveEnabled: true})

	for i := 1; i <= 2; i++ {
		grants, err := s.ClaimNewcomerNow("u-2")
		if err != nil {
			t.Fatalf("第 %d 次 ClaimNewcomerNow 出错: %v", i, err)
		}
		if len(grants) != 2 {
			t.Fatalf("第 %d 次返回 %+v，期望两笔", i, grants)
		}
		for _, g := range grants {
			if g.UID != "u-2" {
				t.Errorf("面板口径要带 uid: %+v", g)
			}
			if g.Key != "desktop_login" && g.Key != "mobile_login" {
				t.Errorf("未知礼包 key: %+v", g)
			}
		}
	}
	if mobileCalls != 2 {
		t.Errorf("手动领取调用上游 %d 次，期望 2 次（每次点击都真问）", mobileCalls)
	}
}

// TestRunNewcomerNowSkipsDisabled 禁用账号不参与全池领取（与签到同口径）。
func TestRunNewcomerNowSkipsDisabled(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.WriteString(w, `{"code":0,"data":{"granted":true,"popup":null}}`)
	}))
	defer srv.Close()

	up := upstream.New()
	up.SetAPIHosts(srv.URL, srv.URL)
	p := pool.New("")
	p.Add(&auth.Auth{Data: auth.Data{
		AccessToken: "dt", ExpiresAt: time.Now().Add(48 * time.Hour).UnixMilli(), UID: "u-3",
	}})
	p.Disable("u-3", "测试禁用")
	s := New(Config{Pool: p, Upstream: up, KeepaliveEnabled: true})

	if grants, err := s.RunNewcomerNow(); err != nil || len(grants) != 0 {
		t.Fatalf("禁用账号不该领礼包: %+v (err=%v)", grants, err)
	}
	if calls != 0 {
		t.Errorf("禁用账号仍然打了上游 %d 次", calls)
	}
}

// TestRunNewcomerNowSingleFlight 全池领取与单号领取共用单飞锁：
// 两边同时打同一批端点就是秒级重复请求（上游 9074 会被延长），必须挡住一边。
func TestRunNewcomerNowSingleFlight(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":{"granted":false,"popup":null}}`)
	}))
	defer srv.Close()

	up := upstream.New()
	up.SetAPIHosts(srv.URL, srv.URL)
	p := pool.New("")
	p.Add(&auth.Auth{Data: auth.Data{
		AccessToken: "dt", ExpiresAt: time.Now().Add(48 * time.Hour).UnixMilli(), UID: "u-lock",
	}})
	s := New(Config{Pool: p, Upstream: up, KeepaliveEnabled: true})

	// 模拟"这一轮领取正在跑"：手动占住那把锁
	if !s.checkinLock.TryLock() {
		t.Fatal("测试自己拿不到锁")
	}
	if _, err := s.RunNewcomerNow(); !errors.Is(err, ErrRoundBusy) {
		t.Errorf("领取在跑时全池领取应回 ErrRoundBusy，得到 %v", err)
	}
	if _, err := s.ClaimNewcomerNow("u-lock"); !errors.Is(err, ErrRoundBusy) {
		t.Errorf("领取在跑时单号领取应回 ErrRoundBusy，得到 %v", err)
	}
	s.checkinLock.Unlock()

	// 放开之后要能正常工作
	if _, err := s.RunNewcomerNow(); err != nil {
		t.Errorf("锁放开后全池领取仍失败: %v", err)
	}
}
