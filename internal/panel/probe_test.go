package panel

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// 200114 账号的 model_catalog 仍返回 200，测活必须走 chat，不能拿 model_catalog 当恢复依据。
func TestProbeModelRestrictedUsesChat(t *testing.T) {
	var chatHits, catalogHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/model_catalog":
			atomic.AddInt32(&catalogHits, 1)
			_, _ = io.WriteString(w, `{"code":0,"data":{"categories":[{"type":"chat","models":[{"name":"raccoon-090dd3","tags":["general"]}]}]}}`)
		case "/chat/completions":
			atomic.AddInt32(&chatHits, 1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"code":200114,"message":"当前请求无权访问模型服务","type":"invalid_request_error"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	p := pool.New("")
	p.Add(&auth.Auth{Data: auth.Data{AccessToken: "tok", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), UID: "u-1", Nickname: "测试号"}})
	if disabled := p.CooldownModelRestricted("u-1"); disabled {
		t.Fatal("首次 200114 不应直接禁用")
	}
	pn := New(Config{Pool: p, Upstream: up, AuthDir: t.TempDir(), Version: "test"})

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/probe", "{}")
	if code != http.StatusOK {
		t.Fatalf("单号测活 status = %d body=%v", code, body)
	}
	if body["passed"] != false {
		t.Fatalf("200114 账号 chat 仍 403，测活不应判通过: %v", body)
	}
	if msg, _ := body["message"].(string); !strings.Contains(msg, "200114") {
		t.Fatalf("提示文案应包含 200114: %v", body)
	}
	if atomic.LoadInt32(&chatHits) != 1 {
		t.Fatalf("测活应走 chat 一次，实际 %d", chatHits)
	}
	if atomic.LoadInt32(&catalogHits) != 0 {
		t.Fatalf("测活不应再走 model_catalog，实际 %d", catalogHits)
	}
	st, _ := p.Status("u-1")
	if !st.Cooling || st.Reason != "model_restricted" || st.RestrictedStreak != 1 {
		t.Fatalf("冷却期内测活失败应保持原冷却不升档: %+v", st)
	}
}

// 复测禁用：200114 自动禁用的账号 chat 通过后自动重新启用；仍 403 保持禁用。
func TestRescueDisabled200114(t *testing.T) {
	var pass int32 // 1 = chat 返回 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if atomic.LoadInt32(&pass) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"x\",\"choices\":[{\"delta\":{\"content\":\"pong\"}}]}\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":200114,"message":"当前请求无权访问模型服务"}}`)
	}))
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	p := pool.New("")
	p.Add(&auth.Auth{Data: auth.Data{AccessToken: "tok", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), UID: "u-1", Nickname: "测试号"}})
	p.Disable("u-1", "200114 无权访问模型服务（自动禁用）")
	pn := New(Config{Pool: p, Upstream: up, AuthDir: t.TempDir(), Version: "test"})

	// 第一次复测：仍 200114 → 保持禁用。
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/probe", `{"include_disabled":true}`)
	if code != http.StatusOK {
		t.Fatalf("复测 status = %d body=%v", code, body)
	}
	job := waitBatchIdle(t, pn, batchKindRescue)
	if job.OK != 0 || job.Failed != 1 {
		t.Fatalf("仍 200114 应失败: %+v", job)
	}
	if st, _ := p.Status("u-1"); !st.Disabled {
		t.Fatalf("仍 200114 应保持禁用: %+v", st)
	}

	// 放行 chat：再复测 → 自动重新启用。
	atomic.StoreInt32(&pass, 1)
	code, body = call(t, pn, http.MethodPost, "/panel/api/accounts/probe", `{"include_disabled":true}`)
	if code != http.StatusOK {
		t.Fatalf("复测(2) status = %d body=%v", code, body)
	}
	job = waitBatchIdle(t, pn, batchKindRescue)
	if job.OK != 1 || job.Failed != 0 {
		t.Fatalf("恢复后复测应成功: %+v", job)
	}
	st, _ := p.Status("u-1")
	if st.Disabled || st.Cooling {
		t.Fatalf("u-1 复测通过后应重新启用: %+v", st)
	}
}

// 单号测活也允许 200114 自动禁用的账号（成功自动启用），其他禁用原因仍 409。
func TestAccountProbeDisabled200114(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat/completions" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"x\",\"choices\":[{\"delta\":{\"content\":\"pong\"}}]}\n\ndata: [DONE]\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	p := pool.New("")
	p.Add(&auth.Auth{Data: auth.Data{AccessToken: "tok", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), UID: "u-1", Nickname: "测试号"}})
	p.Add(&auth.Auth{Data: auth.Data{AccessToken: "tok", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), UID: "u-2", Nickname: "测试号2"}})
	p.Disable("u-1", "200114 无权访问模型服务（自动禁用）")
	p.Disable("u-2", "session dead")
	pn := New(Config{Pool: p, Upstream: up, AuthDir: t.TempDir(), Version: "test"})

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/probe", "{}")
	if code != http.StatusOK || body["passed"] != true {
		t.Fatalf("200114 禁用账号应可单号复测: status=%d body=%v", code, body)
	}
	if st, _ := p.Status("u-1"); st.Disabled {
		t.Fatalf("单号复测通过后应重新启用: %+v", st)
	}
	code, _ = call(t, pn, http.MethodPost, "/panel/api/accounts/u-2/probe", "{}")
	if code != http.StatusConflict {
		t.Fatalf("session dead 禁用账号单号测活应 409，实际 %d", code)
	}
}
