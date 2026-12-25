package upstream

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// 网关限流会拉起全局闸门；等待必须尊重 context，不能被 30s 安全阀拖住。
func TestWaitGateHonorsContext(t *testing.T) {
	c := New()
	c.noteChatReject(403, "u-1", "", []byte(`{"message":"too many requests"}`))
	c.throttleMu.Lock()
	gated := time.Now().Before(c.gateUntil)
	c.throttleMu.Unlock()
	if !gated {
		t.Fatal("403 限流未拉起闸门")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	c.WaitGate(ctx)
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("context 到期后仍等待了 %s", d)
	}
}

// 普通权限 403 不应拉起全局闸门（否则一个模型权限错误会拖慢整池）。
func TestPlain403DoesNotGate(t *testing.T) {
	c := New()
	c.noteChatReject(403, "u-1", "", []byte(`{"message":"insufficient permissions"}`))
	c.throttleMu.Lock()
	gated := time.Now().Before(c.gateUntil)
	c.throttleMu.Unlock()
	if gated {
		t.Fatal("权限 403 不应触发全局闸门")
	}
}

// 429 频率限制必须拉全局闸门：线上一次并发尖峰会让整池 130+ 个号同时 429，
// 只按账号冷却会不断缩池并放大级联。
func TestRateLimitGatesGlobally(t *testing.T) {
	c := New()
	c.noteChatReject(429, "u-1", "", []byte(`{"error":{"code":200108,"message":"您的模型请求频率超限，请稍后重试"}}`))
	c.throttleMu.Lock()
	gated := time.Now().Before(c.gateUntil)
	c.throttleMu.Unlock()
	if !gated {
		t.Fatal("429 应拉起全局闸门")
	}
}

// X-TT-System-Error 头是网关级限流标记，正文可能为空：必须归 ErrBusy，
// 否则 handler 会把它当权限错误，轮完所有号后仍把 403 甩给客户端。
func TestChat403WithTTHeaderIsBusy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-TT-System-Error", "3")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	c := New()
	c.SetAgentHosts(srv.URL, srv.URL)
	_, status, _, err := c.ChatStream(&auth.Auth{Data: auth.Data{UID: "u-1"}}, []byte(`{}`), "")
	if status != http.StatusForbidden {
		t.Fatalf("status = %d", status)
	}
	var ue *Error
	if !errors.As(err, &ue) || ue.Kind != ErrBusy || !ue.Throttled {
		t.Fatalf("err = %+v，期望 ErrBusy+Throttled", err)
	}
}

// 出站最小间隔：正常态连续调用至少隔开 sendGapFast，避免并发尖峰同时打到上游。
func TestSendSlotSpacing(t *testing.T) {
	c := New()
	ctx := context.Background()
	start := time.Now()
	c.WaitSendSlot(ctx)
	c.WaitSendSlot(ctx)
	if d := time.Since(start); d < sendGapFast/2 {
		t.Fatalf("两次出站仅间隔 %s，期望约 %s", d, sendGapFast)
	}
}

// 200109 账号级风控锁不拉起全局闸门：全局暂停 1~2s 救不了它，
// 应由 handler 长冷却该账号；日志也应走「账号风控」而不是「网关限流」。
func TestRiskLockDoesNotGate(t *testing.T) {
	c := New()
	throttled := c.noteChatReject(429, "u-1", "", []byte(`{"error":{"code":200109,"message":"检测到异常调用行为，当前账号已被临时限制使用 [200109]","type":"rate_limit_error"}}`))
	c.throttleMu.Lock()
	gated := time.Now().Before(c.gateUntil)
	c.throttleMu.Unlock()
	if throttled || gated {
		t.Fatalf("200109 不应触发全局闸门：throttled=%v gated=%v", throttled, gated)
	}
}

// 对话出站头对齐官方桌面端：Electron UA、设备 ID、请求 ID、OS 版本齐全，
// 缺任何一项都可能被上游判成「非官方客户端」→ 200109。
func TestChatHeadersMatchDesktopIdentity(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	c := New()
	c.SetAgentHosts(srv.URL, srv.URL)
	a := &auth.Auth{Data: auth.Data{UID: "u-1", AccessToken: "t", DeviceID: "dev-uuid-1"}}
	rc, _, _, err := c.ChatStream(a, []byte(`{"stream":true}`), "req-1")
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	rc.Close()
	// 不能发本地 device_id：与上游绑定值不一致会触发 device_session_mismatch → 403 200114。
	if got.Get("X-Client-Device-ID") != "" {
		t.Errorf("不应发送 X-Client-Device-ID，得到 %q", got.Get("X-Client-Device-ID"))
	}
	if got.Get("X-Request-Id") == "" {
		t.Error("缺少 X-Request-Id")
	}
	if got.Get("x-client-os-version") != "10.0.19045" {
		t.Errorf("x-client-os-version = %q", got.Get("x-client-os-version"))
	}
	if ua := got.Get("User-Agent"); ua != "AsyncOpenAI/Python 2.8.0" {
		t.Errorf("User-Agent = %q，期望官方 Python Agent UA", ua)
	}
	if got.Get("X-Stainless-Lang") != "python" || got.Get("X-Stainless-Package-Version") != "2.8.0" {
		t.Errorf("缺 X-Stainless 指纹头: %v", got)
	}
	if got.Get("X-RACCOON-Call-Kind") != "" {
		t.Errorf("主回合不应发 X-RACCOON-Call-Kind，得到 %q", got.Get("X-RACCOON-Call-Kind"))
	}
	if got.Get("x-client-version") != DefaultClientVersion {
		t.Errorf("x-client-version = %q，期望 %s", got.Get("x-client-version"), DefaultClientVersion)
	}
}
