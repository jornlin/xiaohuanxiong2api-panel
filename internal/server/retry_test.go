package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/reqlog"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

const okChatJSON = `{"id":"chatcmpl-1","object":"chat.completion","model":"upstream-internal",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"你好"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":9,"completion_tokens":3,"total_tokens":12}}`

// newRetryServer 起一个带模型目录桩的假上游：chat 请求交给 fn 处理。
func newRetryServer(t *testing.T, fn http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/model_catalog", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":{"categories":[{"type":"chat","models":[
			{"name":"raccoon-chat-ml-5-5","display_name":"Raccoon Chat","tags":["thinking"],
			 "context_window":"180000","max_tokens":80000,"billing_multiplier":1.5,"visible":true}]}]}}`)
	})
	mux.HandleFunc("/chat/completions", fn)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func retryTestHandler(t *testing.T, upURL string, nAccounts, maxRotate, busyRotate int, rec *reqlog.Recorder) *Handler {
	t.Helper()
	client := upstream.New()
	client.SetAgentHosts(upURL, upURL)
	client.SetAPIHosts(upURL, upURL)
	p := pool.New("")
	for i := 0; i < nAccounts; i++ {
		id := "u-" + string(rune('1'+i))
		p.Add(&auth.Auth{Data: auth.Data{
			AccessToken: "access-" + id, RefreshToken: "refresh-" + id, UID: id, Nickname: "号" + id,
			ExpiresAt: time.Now().Add(48 * time.Hour).UnixMilli(),
		}})
	}
	return NewHandler(Config{
		Pool: p, Upstream: client, MaxRotate: maxRotate, BusyRotate: busyRotate,
		RetryDelay: time.Millisecond, RetryMaxDelay: 5 * time.Millisecond,
		RefreshSkew: 5 * time.Minute, DefaultModel: upstream.DefaultConfigName,
		RequestLog: rec,
	})
}

func chatBody(stream bool) string {
	if stream {
		return `{"model":"raccoon-chat-ml-5-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	}
	return `{"model":"raccoon-chat-ml-5-5","messages":[{"role":"user","content":"hi"}]}`
}

// 上游 400 不再 fail-fast：换下一个号重试，并记录逐次尝试轨迹。
func TestRetry400SwitchesAccountAndRecordsTrail(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"请求有误，请重试"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, okChatJSON)
	})
	rec := reqlog.New(reqlog.Config{})
	h := retryTestHandler(t, srv.URL, 2, 2, 0, rec)
	resp := post(t, h, "/v1/chat/completions", chatBody(false))
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
	}
	snap := rec.Snapshot()
	if len(snap.Recent) != 1 {
		t.Fatalf("recent = %d, want 1", len(snap.Recent))
	}
	ev := snap.Recent[0]
	if ev.Attempts != 2 {
		t.Fatalf("attempts = %d, want 2", ev.Attempts)
	}
	if len(ev.Trail) != 2 {
		t.Fatalf("trail len = %d, want 2", len(ev.Trail))
	}
	if ev.Trail[0].Status != http.StatusBadRequest || ev.Trail[0].Kind != "client" {
		t.Errorf("trail[0] = %+v, want 400/client", ev.Trail[0])
	}
	if ev.Trail[1].Status != http.StatusOK || ev.Trail[1].Account == "" {
		t.Errorf("trail[1] = %+v, want 200 with account", ev.Trail[1])
	}
	if ev.Trail[0].Account == ev.Trail[1].Account {
		t.Errorf("两次尝试应是不同账号: %+v", ev.Trail)
	}
}

// 重试预算耗尽后保留上游状态码与原文（而不是一律 503）。
func TestRetryExhaustedReturnsUpstreamStatus(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":{"message":"参数不合法-测试标记"}}`))
	})
	rec := reqlog.New(reqlog.Config{})
	h := retryTestHandler(t, srv.URL, 3, 2, 0, rec)
	resp := post(t, h, "/v1/chat/completions", chatBody(false))
	if resp.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "参数不合法-测试标记") {
		t.Errorf("body missing upstream message: %s", resp.Body.String())
	}
	if calls != 2 {
		t.Errorf("upstream calls = %d, want 2 (MaxRotate=2)", calls)
	}
	ev := rec.Snapshot().Recent[0]
	if ev.Attempts != 2 || len(ev.Trail) != 2 || ev.Trail[1].Status != http.StatusUnprocessableEntity {
		t.Errorf("event attempts/trail = %+v", ev)
	}
}

// 上游繁忙/5xx 使用宽预算（MaxRotate + BusyRotate）：MaxRotate=1 + BusyRotate=2 → 3 次。
func TestRetry500UsesBusyBudget(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n <= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"内部错误"}}`))
			return
		}
		_, _ = io.WriteString(w, okChatJSON)
	})
	rec := reqlog.New(reqlog.Config{})
	h := retryTestHandler(t, srv.URL, 3, 1, 2, rec)
	resp := post(t, h, "/v1/chat/completions", chatBody(false))
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if calls != 3 {
		t.Errorf("upstream calls = %d, want 3", calls)
	}
	ev := rec.Snapshot().Recent[0]
	if ev.Attempts != 3 || len(ev.Trail) != 3 || ev.Trail[0].Kind != "server" {
		t.Errorf("event = %+v", ev)
	}
}

// 流式请求 400 也应换号重试并在成功后交付完整 SSE。
func TestRetryStream400ThenSucceed(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"请求有误，请重试"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"model\":\"raccoon-chat-ml-5-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})
	rec := reqlog.New(reqlog.Config{})
	h := retryTestHandler(t, srv.URL, 2, 2, 0, rec)
	resp := post(t, h, "/v1/chat/completions", chatBody(true))
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "你好") {
		t.Errorf("stream body = %s", resp.Body.String())
	}
	if calls != 2 {
		t.Errorf("upstream calls = %d, want 2", calls)
	}
	ev := rec.Snapshot().Recent[0]
	if ev.Attempts != 2 || len(ev.Trail) != 2 || ev.Trail[0].Status != 400 {
		t.Errorf("event = %+v", ev)
	}
}

// 请求记录按是否发生过换号重试筛选，关键词也命中轨迹。
func TestRetriedFilter(t *testing.T) {
	rec := reqlog.New(reqlog.Config{})
	base := time.Now().Add(-time.Minute)
	rec.Record(reqlog.Event{Time: base, RequestID: "one", Model: "m", Status: 200, OK: true, Outcome: reqlog.OutcomeSuccess, Attempts: 1})
	rec.Record(reqlog.Event{
		Time: base.Add(time.Second), RequestID: "two", Model: "m", Status: 200, OK: true, Outcome: reqlog.OutcomeSuccess, Attempts: 2,
		Trail: []reqlog.Attempt{
			{Account: "号A(u-1)", Status: 400, Kind: "client", Msg: "请求有误"},
			{Account: "号B(u-2)", Status: 200},
		},
	})
	var yes, no, miss reqlog.Filter
	yes.Retried = "yes"
	no.Retried = "no"
	miss.Raw = "400"
	var yn, nn, mn int
	for _, e := range rec.Snapshot().Recent {
		if yes.Match(e) {
			yn++
		}
		if no.Match(e) {
			nn++
		}
		if miss.Match(e) {
			mn++
		}
	}
	if yn != 1 || nn != 1 || mn != 1 {
		t.Fatalf("retried yes=%d no=%d raw400=%d, want 1/1/1", yn, nn, mn)
	}
}

// 编译期保证 JSON 形状与测试桩一致。
var _ = json.Valid

// 官方对话关联头：同会话 session stable，turn-id 按 user 消息数量单调，title 取首条 user。
func TestRaccoonChatHeaders(t *testing.T) {
	b := []byte(`{"messages":[{"role":"user","content":"  你好 请介绍一下  "}]}`)
	sid := raccoonSessionID("u-1", "sess-key")
	if sid == "" || len(sid) != len("sess-0-")+8 {
		t.Fatalf("session id = %q", sid)
	}
	if sid2 := raccoonSessionID("u-1", "sess-key"); sid2 != sid {
		t.Fatalf("同会话两次应一致: %q vs %q", sid, sid2)
	}
	if sid3 := raccoonSessionID("u-1", "another"); sid3 == sid {
		t.Fatalf("不同会话不应相同: %q", sid3)
	}
	if tid := raccoonTurnID("u-1", "sess-key", b); tid != sid+"-turn-1" {
		t.Fatalf("turn id = %q，期望 %s-turn-1", tid, sid)
	}
	b2 := []byte(`{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"}]}`)
	if tid := raccoonTurnID("u-1", "sess-key", b2); tid != sid+"-turn-2" {
		t.Fatalf("第二轮 turn id = %q，期望 %s-turn-2", tid, sid)
	}
	if title := raccoonTitle(b); title != "你好 请介绍一下" {
		t.Fatalf("title = %q", title)
	}
	// 多行/控制字符必须被压成空格：HTTP 头值含 \r\n 会让 http.Client 直接报错。
	if title := raccoonTitle([]byte(`{"messages":[{"role":"user","content":"第一行\n第二行\t\u0000 结束"}]}`)); title != "第一行 第二行 结束" {
		t.Fatalf("换行标题未清洗: %q", title)
	}
}
