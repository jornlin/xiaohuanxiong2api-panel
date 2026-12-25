package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

// 分类判据必须「宁可漏判，不可误伤」：误判的代价是给一个好号写 12 小时计划冷却、
// 或者把它记成登录态失效直到自动禁用。
func TestClassifyNoFalsePenalty(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   ErrKind
	}{
		// 上下文太长 ≠ 额度不足（曾把 insufficient 单独当额度信号）
		{"context window insufficient", 400,
			`{"code":4001,"message":"context window is insufficient for this model"}`, ErrClient},
		{"max_tokens exceeded", 400,
			`{"error":{"message":"max_tokens exceeded: 80001 > 80000"}}`, ErrClient},
		// 真的额度不足：要能认出来
		{"积分不足", 400, `{"code":14018,"message":"积分不足"}`, ErrPlanLimit},
		{"credits exhausted", 400, `{"message":"credits exhausted"}`, ErrPlanLimit},
		{"insufficient credit", 402, `{"message":"insufficient credit balance"}`, ErrPlanLimit},
		// 403 是权限（某接口只对网页会话开放、模型权限不足），不是登录态失效：
		// 判成 session dead 会让好号在连续三次 403 后被自动禁用（bills v1 的 403 就是实例）。
		{"403 forbidden", 403, `{"message":"insufficient permissions to access this resource"}`, ErrClient},
		// 403 也可能是上游排队/网关限流的投放方式（高并发下的批量 403）：
		// 必须归 ErrBusy 走等待/退避，别按权限错误处理。
		{"403 queue", 403, `{"message":"model is queued","serviceAvailable":false}`, ErrBusy},
		{"403 Queue", 403, `{"message":"request isQueued, retryAfterSeconds":15}`, ErrBusy},
		{"403 throttle", 403, `{"message":"too many requests, rate limit exceeded"}`, ErrBusy},
		{"403 busy", 403, `{"message":"服务繁忙，请稍后重试"}`, ErrBusy},
		// 额度信号优先于 403 的忙判据：该罚计划冷却，不能当排队到处重试。
		{"403 quota", 403, `{"message":"积分不足，服务繁忙"}`, ErrPlanLimit},
		{"429 queue", 429, `{"message":"busy","serviceAvailable":false}`, ErrBusy},
		{"401", 401, `{"message":"unauthorized"}`, ErrSessionDead},
		// 499 是调用方断开：不能换号重发
		{"499 abort", 499, `client has aborted request`, ErrClient},
		{"408", 408, `timeout`, ErrClient},
		{"429", 429, `slow down`, ErrSoftRate},
		{"502", 502, `bad gateway`, ErrGateway},
	}
	for _, c := range cases {
		if got := Classify(c.status, c.body); got != c.want {
			t.Errorf("%s: Classify(%d) = %v，期望 %v", c.name, c.status, got, c.want)
		}
	}
}

// 流内文案分类与 HTTP 同一张表：同一报文在两条路径上「罚不罚号」必须一致。
//
// 两者允许的差异只有「不罚号的那一侧怎么叫」：HTTP 会给 4xx 一个 ErrClient（好据实回给
// 调用方），流内没有状态码、认不出来就归 ErrNone（模型/参数问题）。罚号的三种
// （计划冷却 / 软限流 / 登录态失效）则必须逐格一致——否则同一个报文在流式与非流式
// 下会给账号记两种不同的账。
func TestStreamClassifyMatchesHTTP(t *testing.T) {
	penalty := func(k ErrKind) bool {
		return k == ErrPlanLimit || k == ErrSoftRate || k == ErrSessionDead
	}
	// status 给「这条报文真会伴随的状态码」：流内没有状态码，比的是「认不认得出罚号」。
	cases := []struct {
		status int
		body   string
	}{
		{400, `{"message":"context window is insufficient for this model"}`},
		{400, `{"message":"max_tokens exceeded"}`},
		{400, `{"message":"积分不足"}`},
		{401, `{"message":"unauthorized"}`},
		{400, `{"message":"insufficient credit balance"}`},
		{429, `{"message":"rate limit exceeded"}`},
	}
	for _, c := range cases {
		a, b := Classify(c.status, c.body), classifyErrorText(c.body)
		if penalty(a) != penalty(b) || (penalty(a) && a != b) {
			t.Errorf("报文 %s（HTTP %d）: HTTP=%v 流内=%v（罚号口径应一致）", c.body, c.status, a, b)
		}
	}
	// 特别是 "token" 单独出现，不能再被判成登录态失效。
	if got := classifyErrorText(`max_tokens exceeded`); got == ErrSessionDead {
		t.Errorf("max_tokens 报文被误判成登录态失效")
	}
	if got := classifyErrorText(`context window is insufficient for this model`); got == ErrPlanLimit {
		t.Errorf("上下文过长被误判成额度不足")
	}
}

// 200 信封里的 statusCodeValue=403 是上游「排队」的另一种投递形状：
// 必须与 HTTP 403 一样归 ErrBusy，而不是当限流去软冷却账号。
func TestStreamEnvelope403IsBusy(t *testing.T) {
	for _, raw := range []string{
		`{"message":"model is queued","statusCodeValue":403}`,
		`{"error":{"message":"busy","statusCode":403}}`,
		`{"status_code":403,"message":"暂不可服务"}`,
	} {
		if got := classifyErrorText(raw); got != ErrBusy {
			t.Errorf("classifyErrorText(%s) = %v，期望 ErrBusy", raw, got)
		}
	}
}

// statusCodeValue 在外层 chunk 上，parseSSELine 必须按 status 兜底：
// 200 信封 + 403 是排队，不能漏判成普通错误。
func TestParseSSEEnvelope403(t *testing.T) {
	ev := parseSSELine(`{"error":{"message":"暂不可服务"},"statusCodeValue":403}`)
	if ev.Kind != sseError || ev.Status != 403 || ev.Class != ErrBusy {
		t.Fatalf("事件 = %+v，期望 sseError/403/ErrBusy", ev)
	}
	// 额度不足仍按额度处理，不被 403 覆盖。
	ev = parseSSELine(`{"error":{"message":"积分不足","statusCodeValue":403}}`)
	if ev.Class != ErrPlanLimit {
		t.Fatalf("额度错误被 403 覆盖成 %v", ev.Class)
	}
}

// serviceAvailable/retryAfterSeconds 在外层 chunk：解析时要读到，
// 否则队列「永远排不上」的会白等两轮 15s。
func TestParseSSEOuterQueueFields(t *testing.T) {
	ev := parseSSELine(`{"error":{"message":"busy"},"statusCodeValue":403,` +
		`"serviceAvailable":false,"retryAfterSeconds":20}`)
	if ev.Class != ErrBusy || !ev.ServiceUnavailable || ev.RetryAfterSecs != 20 {
		t.Fatalf("事件 = %+v，期望 Busy/hopeless/20s", ev)
	}
}

// 403 platform account unavailable 是上游对账号的封禁（终态），必须单独归类为
// ErrAccountDisabled：既不能被 403 的排队/权限分支吞成 ErrBusy/ErrClient，
// 也不能在 SSE 的 envelope 403 兜底里被改写成 ErrBusy。
func TestClassifyAccountDisabled(t *testing.T) {
	cases := []struct {
		status int
		body   string
	}{
		{403, `{"message":"platform account unavailable"}`},
		{403, `{"error":{"message":"Platform Account Unavailable"}}`},
		{401, `{"code":"PLATFORM_ACCOUNT_UNAVAILABLE","message":"platform account unavailable"}`},
	}
	for _, c := range cases {
		if got := Classify(c.status, c.body); got != ErrAccountDisabled {
			t.Errorf("Classify(%d, %s) = %v，期望 ErrAccountDisabled", c.status, c.body, got)
		}
		if got := classifyErrorText(c.body); got != ErrAccountDisabled {
			t.Errorf("classifyErrorText(%s) = %v，期望 ErrAccountDisabled", c.body, got)
		}
	}
	// SSE 信封 403 兜底不能把它覆盖成排队。
	ev := parseSSELine(`{"error":{"message":"platform account unavailable"},"statusCodeValue":403}`)
	if ev.Kind != sseError || ev.Class != ErrAccountDisabled {
		t.Fatalf("SSE 事件 = %+v，期望 sseError/ErrAccountDisabled", ev)
	}
}

// 200109 账号级风控锁：新旧两种文案都要单独归类为 ErrRiskLock，
// 不能被 429 的 soft_rate 吞掉（否则 10s 后就重试，越撞越久）。
func TestClassifyRiskLock(t *testing.T) {
	cases := []string{
		`{"error":{"code":200109,"message":"检测到异常调用或非官方客户端访问，账号已临时限制使用，限制将在几小时后自动解除，期间不支持提前恢复 [200109]","type":"rate_limit_error"}}`,
		`{"error":{"code":200109,"message":"检测到异常调用行为，当前账号已被临时限制使用 [200109]","type":"rate_limit_error"}}`,
	}
	for _, body := range cases {
		if got := Classify(429, body); got != ErrRiskLock {
			t.Errorf("Classify(429, %s) = %v，期望 ErrRiskLock", body, got)
		}
		if got := classifyErrorText(body); got != ErrRiskLock {
			t.Errorf("classifyErrorText(%s) = %v，期望 ErrRiskLock", body, got)
		}
	}
	// SSE 信封 403 兜底不能把风控锁改写成排队。
	ev := parseSSELine(`{"error":{"message":"检测到异常调用行为，当前账号已被临时限制使用 [200109]"},"statusCodeValue":403}`)
	if ev.Kind != sseError || ev.Class != ErrRiskLock {
		t.Fatalf("SSE 事件 = %+v，期望 sseError/ErrRiskLock", ev)
	}
}

// 200108 是模型请求频率超限（普通限流），不是账号风控锁，不能被误判成长冷却。
func TestClassify200108IsNotRiskLock(t *testing.T) {
	body := `{"error":{"code":200108,"message":"您的模型请求频率超限，请稍后重试"}}`
	if got := Classify(429, body); got != ErrSoftRate {
		t.Errorf("200108 频率超限分类 = %v，期望 ErrSoftRate", got)
	}
}

// 200114「当前请求无权访问模型服务」是上游账号级限制，必须单独归类并长冷却，
// 否则会被池子反复选中，把整池请求都拖成 403。
func TestClassifyAccountRestricted(t *testing.T) {
	body := `{"error":{"code":200114,"message":"当前请求无权访问模型服务","type":"invalid_request_error"}}`
	if got := Classify(403, body); got != ErrAccountRestricted {
		t.Errorf("Classify(403, 200114) = %v，期望 ErrAccountRestricted", got)
	}
	if got := classifyErrorText(body); got != ErrAccountRestricted {
		t.Errorf("classifyErrorText(200114) = %v，期望 ErrAccountRestricted", got)
	}
}

// NormalizeChatBody 对齐官方请求体：剔除未知字段、补 max_tokens 默认值、
// extra_body.thinking 提到顶层、按官方字段顺序输出。
func TestNormalizeChatBody(t *testing.T) {
	body := `{"temperature":0.5,"model":"x","messages":[{"role":"user","content":"hi"}],"extra_body":{"thinking":{"type":"enabled"}},"bogus":1}`
	got := NormalizeChatBody([]byte(body), "sn-deepseek-v4-1-flash-1214", 64000)
	var obj map[string]any
	if err := json.Unmarshal(got, &obj); err != nil {
		t.Fatalf("输出不是合法 JSON: %v", err)
	}
	if _, ok := obj["bogus"]; ok {
		t.Error("未知字段 bogus 应被剔除")
	}
	if _, ok := obj["extra_body"]; ok {
		t.Error("extra_body 应被展开")
	}
	if _, ok := obj["thinking"]; !ok {
		t.Error("thinking 应提到顶层")
	}
	if obj["model"] != "sn-deepseek-v4-1-flash-1214" {
		t.Errorf("model = %v", obj["model"])
	}
	if mt, ok := obj["max_tokens"].(float64); !ok || mt != 64000 {
		t.Errorf("max_tokens = %v，期望按模型上限 64000", obj["max_tokens"])
	}
	// 字段顺序：messages 在 model 前，model 在 temperature 前
	s := string(got)
	if !(strings.Index(s, `"messages"`) < strings.Index(s, `"model"`) && strings.Index(s, `"model"`) < strings.Index(s, `"temperature"`)) {
		t.Errorf("字段顺序不符官方形态: %s", s)
	}
}
