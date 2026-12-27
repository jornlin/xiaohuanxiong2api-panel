package panel

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// TestDeviceAuditBatch 设备体检走批量任务：suspicious 标 device_untrusted，bound 清除旧标记。
func TestDeviceAuditBatch(t *testing.T) {
	var suspicious int32 = 1 // 1 = u-1 返回 suspicious，2 = u-2 返回 bound
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user_info" {
			http.NotFound(w, r)
			return
		}
		state := "suspicious"
		if atomic.LoadInt32(&suspicious) == 2 {
			state = "bound"
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"id":"u-1","name":"测试号","trusted_device":{"device_bind_state":"`+state+`"}}}`)
	}))
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	p := pool.New("")
	p.Add(&auth.Auth{Data: auth.Data{AccessToken: "tok", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), UID: "u-1", Nickname: "测试号"}})
	pn := New(Config{Pool: p, Upstream: up, AuthDir: t.TempDir(), Version: "test"})

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/device-audit", "{}")
	if code != http.StatusOK {
		t.Fatalf("device-audit status = %d body=%v", code, body)
	}
	job := waitBatchIdle(t, pn, batchKindDeviceAudit)
	if job.Suspicious != 1 || job.OK != 0 || job.Failed != 0 {
		t.Fatalf("设备体检计数不对: %+v", job)
	}
	st, _ := p.Status("u-1")
	if !st.DeviceUntrusted {
		t.Fatalf("suspicious 应标记 device_untrusted: %+v", st)
	}

	// 重新登录后状态变 bound：再体检一次应清除标记。
	atomic.StoreInt32(&suspicious, 2)
	if code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/device-audit", "{}"); code != http.StatusOK {
		t.Fatalf("device-audit(2) status = %d body=%v", code, body)
	}
	job = waitBatchIdle(t, pn, batchKindDeviceAudit)
	if job.Suspicious != 0 || job.OK != 1 {
		t.Fatalf("第二次设备体检计数不对: %+v", job)
	}
	st, _ = p.Status("u-1")
	if st.DeviceUntrusted {
		t.Fatalf("bound 应清除 device_untrusted: %+v", st)
	}
}

// TestAccountProbeSingle 单号测活：同步返回结果，恢复则解除冷却。
func TestAccountProbeSingle(t *testing.T) {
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
	p.Add(&auth.Auth{Data: auth.Data{AccessToken: "tok", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), DeviceID: "d-1", UID: "u-1", Nickname: "测试号"}})
	p.CooldownRisk("u-1")
	pn := New(Config{Pool: p, Upstream: up, AuthDir: t.TempDir(), Version: "test"})

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/probe", "{}")
	if code != http.StatusOK {
		t.Fatalf("单号测活 status = %d body=%v", code, body)
	}
	if body["passed"] != true || body["message"] == "" {
		t.Fatalf("单号测活返回不对: %v", body)
	}
	st, _ := p.Status("u-1")
	if st.Cooling || st.RiskStreak != 0 {
		t.Fatalf("单号测活成功后应解除冷却: %+v", st)
	}
}

// TestAccountProbeAllowsDeviceUntrusted 设备异常仅提示，不影响单号测活。
func TestAccountProbeAllowsDeviceUntrusted(t *testing.T) {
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
	p.SetDeviceUntrusted("u-1", true)
	pn := New(Config{Pool: p, Upstream: up, AuthDir: t.TempDir(), Version: "test"})

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/probe", "{}")
	if code != http.StatusOK || body["passed"] != true {
		t.Fatalf("设备异常账号应可测活: status=%d body=%v", code, body)
	}
}
