package server

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/reqlog"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/usage"
)

// 请求级指标追踪：给对话类入站路径套一层中间件，记录时间/结果/模型/账号/来源/耗时/请求 ID。
// 只记元数据——不写提示词、响应正文、Authorization 或其它凭证（与 reqlog 的约定一致）。
// 这是「运行日志」页请求记录的取数来源；归档开关与 client_info 见 config.logging。

type reqTraceKey struct{}

// reqTrace 一次请求的追踪游标。model / account 由业务 handler 回填（中间件拿不到它们）；
// 用量字段由 noteUsage 在同一请求上下文里累加（一次请求可能换号重试多次）。
type reqTrace struct {
	ID       string
	Start    time.Time
	ClientIP string
	UA       string
	Model    string
	Account  string
	// Proxy 最近一次出站使用的代理地址（空 = 直连/未走代理）。
	Proxy string
	// Proxied 本次请求是否至少有一次尝试经代理出站。
	Proxied bool
	// Attempts 本请求实际尝试过的账号次数（含同账号排队重试与换号轮转）。
	Attempts int
	// Trail 逐次尝试轨迹（账号 / 上游状态 / 错误分类 / 耗时），面板据此展示
	// 「换号重试记录」并支持按是否重试筛选。
	Trail     []reqlog.Attempt
	attemptAt time.Time
	// TTFBMs 客户端感知的首字延迟：从入站请求开始到上游第一帧可用（含排队/重试/换号）。
	// 只记第一次成功出站的首帧；reqlog 归档与面板据此定位「首字慢」是网关还是上游。
	TTFBMs int64
	// UpTTFBMs 是最后一次成功出站的**上游**首字节耗时（不含选号/闸门/重试等待）。
	// TTFBMs - UpTTFBMs ≈ 网关自身增加的首字开销；同时用于账号延迟 EWMA。
	UpTTFBMs int64

	// 以下由 addUsage 累加：多账号重试时 token 相加，积分按单价估算（与用量台账同一套
	// pricing，见 internal/usage）。上游没报的维度保持零值 —— 零值在 Event 上被 omitempty
	// 省略，面板显示「—」而不是 0。
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	// ProxyTokens 本请求经代理出站时消耗的 token（按代理 IP 统计用；同一请求可能换号，
	// 由 addUsage 按当前代理地址分别记入 proxy.Pool）。
	ProxyTokens    int64
	CacheHitTokens int64
	Credit         float64
	HasCredit      bool
	// CreditPending = 这次请求会产生扣费，但金额要等上游流水落账（面板稍后对账回填）。
	CreditPending bool
	// ToolsDeclared / ToolCalls 工具面观测量：声明数与实际调用数。声明了工具却一次没调用
	// 的「正常收尾」在客户端看来就是工具停摆，两个数一起才判得出发生率。
	ToolsDeclared int
	ToolCalls     int
}

// addUsage 把一次出站尝试的用量吸收进本请求的追踪游标。
//
// 只吸收上游真报了的维度（Has* 置位）：这些字段在面板上区分「没观测到」与「就是 0」，
// 无脑累加会把没上报的请求显示成 0 token。积分用 usage.EstimateCredit 估算（上游不报
// 单请求积分），没收录单价的模型不计分——面板据此显示「—」而不是编一个数。
func (t *reqTrace) addUsage(model string, d usage.Delta) {
	if t == nil {
		return
	}
	if d.HasPromptTokens {
		t.PromptTokens += d.PromptTokens
	}
	if d.HasCompletion {
		t.CompletionTokens += d.CompletionTokens
	}
	if d.HasTotal {
		t.TotalTokens += d.TotalTokens
	} else if d.HasPromptTokens || d.HasCompletion {
		// 与 usage.Add 同口径：上游没给 total 时用 pt+ct 兜底，别让请求记录显示 0 而台账有值。
		t.TotalTokens += d.PromptTokens + d.CompletionTokens
	}
	if d.HasCacheHit {
		t.CacheHitTokens += d.CacheHitTokens
	}
	// 零 token 不标「已计价」：EstimateCredit 对 0/0/0 会正常返回 0，标了就等于在面板上
	// 声称「这次扣了 0 积分」，而实际是这次没有可计价的产出（失败尝试大多如此）。
	if d.PromptTokens+d.CompletionTokens > 0 {
		if v, ok := usage.EstimateCredit(model, d.PromptTokens, d.CompletionTokens, d.CacheHitTokens); ok {
			t.Credit += v
			t.HasCredit = true
		} else {
			// 有真实产出的请求必然会被上游扣费（实测每轮固定 2 分），只是金额滞后到账。
			t.CreditPending = true
		}
	}
}

// cacheMissTokens 缓存未命中量 = prompt − 命中（上游只报命中量，未命中量由此推导；
// 两者都缺失时不猜，保持 0 = 面板不显示命中率）。
func (t *reqTrace) cacheMissTokens() int64 {
	if t.PromptTokens <= 0 {
		return 0
	}
	miss := t.PromptTokens - t.CacheHitTokens
	if miss < 0 {
		return 0
	}
	return miss
}

func traceFrom(r *http.Request) *reqTrace {
	t, _ := r.Context().Value(reqTraceKey{}).(*reqTrace)
	return t
}

// tracedPath 只追对话类入站；/v1/models、/status、/panel/ 不产生请求记录。
func tracedPath(p string) bool {
	switch p {
	case "/v1/chat/completions", "/v1/responses", "/v1/messages", "/messages":
		return true
	// 生图：面板「运行日志」与请求记录同样要能看到（与 chat 共用 feed）。
	case "/v1/images/generations", "/v1/images/edits":
		return true
	}
	return false
}

// clientIPForLog 取调用来源 IP：X-Forwarded-For 首段，无代理头时回落 TCP 对端。
func clientIPForLog(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i >= 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// accountLabel 请求记录里的账号显示名：昵称(uid 前 8 位)，与面板账号表/用量台账同一口径。
// 只写裸 uid 在表里扫不动——同一批账号的 uid 前缀都一样，肉眼分不出是哪个号。
func accountLabel(uid, nick string) string {
	uid, nick = strings.TrimSpace(uid), strings.TrimSpace(nick)
	if nick == "" {
		return uid
	}
	if len(uid) > 8 {
		uid = uid[:8]
	}
	return nick + "(" + uid + ")"
}

// traceWriter 只捕获响应状态码：写头/写体任一先到都立刻定格。
// 必须实现 Flush，否则内层 SSE 写手的 `w.(http.Flusher)` 断言会失败，流式响应会被静默降级成缓冲。
type traceWriter struct {
	http.ResponseWriter
	status int
}

func (t *traceWriter) WriteHeader(code int) {
	if t.status != 0 {
		// 已经写过状态行：重复 WriteHeader 只会让 net/http 打 superfluous 日志。
		return
	}
	t.status = code
	t.ResponseWriter.WriteHeader(code)
}

func (t *traceWriter) Write(b []byte) (int, error) {
	if t.status == 0 {
		t.status = 200
	}
	return t.ResponseWriter.Write(b)
}

func (t *traceWriter) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 让 http.ResponseController 能穿透这层包装（Go 1.20+）。
func (t *traceWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

// chatSeq 对话流水行的序号（只用于面板里一眼数得清第几条）。
var chatSeq atomic.Uint64

// logChatRow 每个对话请求往标准日志打一行流水。
//
// 为什么要这一行：面板「运行日志」页的「对话」频道是日志环按前缀归类的（见
// panel/ring.go 的 classifyLine），而此前只有**出错**才打 chat_stream 行——成功请求在
// 运行日志里完全看不见，用户报「请求不会记录在运行日志里面」就是这个。
// 前缀用 "| #"（与 WB 面板的表格行同一前缀），ring 据此归到「对话」。
//
// 字段都是面板已经展示的同一批：不发请求体、不发凭证、不发上游原始响应。
// withSource 关闭时不追加 src/ua（与请求归档同一个开关，见 logging.request_client_info）。
func logChatRow(tr *reqTrace, status int, outcome string, dur time.Duration, withSource bool) {
	tok, credit := "-", "-"
	if n := tr.PromptTokens + tr.CompletionTokens; n > 0 {
		tok = strconv.FormatInt(n, 10)
	}
	switch {
	case tr.HasCredit:
		credit = strconv.FormatFloat(tr.Credit, 'f', 4, 64)
	case tr.CreditPending:
		// 上游扣费流水滞后 1~3 分钟才落账，请求完成的这一刻还拿不到金额。
		// 面板会在打开「请求记录」时按流水回填（panel.reconcileCredits）。
		credit = "pending"
	}
	src := ""
	if withSource {
		src = fmt.Sprintf(" | src=%s ua=%q", tr.ClientIP, tr.UA)
	}
	ttfb := "-"
	if tr.TTFBMs > 0 {
		ttfb = strconv.FormatInt(tr.TTFBMs, 10) + "ms"
	}
	uttfb := "-"
	if tr.UpTTFBMs > 0 {
		uttfb = strconv.FormatInt(tr.UpTTFBMs, 10) + "ms"
	}
	// 发生过换号重试时追加 att=N，运行日志里一眼能看出重试次数（正常请求保持原格式）。
	att := ""
	if tr.Attempts > 1 {
		att = fmt.Sprintf(" | att=%d", tr.Attempts)
	}
	proxy := ""
	if tr.Proxied {
		if tr.Proxy != "" {
			proxy = fmt.Sprintf(" | proxy=%s", tr.Proxy)
		} else {
			proxy = " | proxy=-"
		}
	}
	log.Printf("| #%03d | %s | %s | %s | %d | tok=%s | credit=%s | ttfb=%s | uttfb=%s | dur=%s | rid=%s%s | out=%s%s%s",
		chatSeq.Add(1), tr.Start.Format("15:04:05"), tr.Model, tr.Account, status,
		tok, credit, ttfb, uttfb, dur.Round(time.Millisecond), tr.ID, att, outcome, proxy, src)
}

// modelBareName 去掉面板载荷里的域前缀（cn:raccoon-090dd3 → raccoon-090dd3），
// 用于按目录查模型（ResolveModel 收的是裸 id）。
func modelBareName(model string) string {
	if i := strings.Index(model, ":"); i >= 0 {
		return model[i+1:]
	}
	return model
}

// ServeHTTP 在有记录器时给对话路径套追踪，其余路径原样透传。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec, clientInfo := h.cfg.RequestLog, h.traceClientInfo()
	if rec == nil || !tracedPath(r.URL.Path) {
		h.mux.ServeHTTP(w, r)
		return
	}
	tr := &reqTrace{ID: reqlog.NewRequestID(), Start: time.Now()}
	if clientInfo {
		tr.ClientIP = clientIPForLog(r)
		tr.UA = r.Header.Get("User-Agent")
	}
	rec.Begin()
	tw := &traceWriter{ResponseWriter: w}
	// panic 兜在**内层**：net/http 只会断掉这条连接，而下面的 rec.Record 就跑不到了——
	// 面板的请求记录里这次请求会整条消失。恢复后把状态定格成 500，记录照常落。
	func() {
		defer func() {
			if p := recover(); p != nil {
				log.Printf("PANIC: %s %s: %v\n%s", r.Method, r.URL.Path, p, debug.Stack())
				if tw.status == 0 {
					writeOpenAIError(tw, http.StatusInternalServerError, "internal_error", "internal error")
				}
				tw.status = http.StatusInternalServerError
			}
		}()
		h.mux.ServeHTTP(tw, r.WithContext(context.WithValue(r.Context(), reqTraceKey{}, tr)))
	}()
	status := tw.status
	if status == 0 {
		status = 200 // 处理器什么都没写也已在 WriteHeader 前定格；此处兜底
	}
	outcome := reqlog.OutcomeSuccess
	ok := status >= 200 && status < 300
	if !ok {
		outcome = reqlog.OutcomeHTTPError
	}
	// 限免模型（目录里 billing_status=limited_free，Credits 归零为 x0）不产生扣费流水，
	// 也就永远等不到对账——直接记 0，面板显示「0 免」，而不是一条悬着的「待对账」。
	if ok && tr != nil && !tr.HasCredit {
		if mi, found := h.cfg.Upstream.ResolveModel(modelBareName(tr.Model), ""); found && mi.Credits == "x0" {
			tr.Credit, tr.HasCredit, tr.CreditPending = 0, true, false
		}
	}
	rec.Record(reqlog.Event{
		Time:             tr.Start,
		RequestID:        tr.ID,
		Path:             r.URL.Path,
		Account:          tr.Account,
		Model:            tr.Model,
		Proxy:            tr.Proxy,
		Proxied:          tr.Proxied,
		Status:           status,
		OK:               ok,
		Outcome:          outcome,
		Attempts:         tr.Attempts,
		Trail:            append([]reqlog.Attempt(nil), tr.Trail...),
		DurationMs:       time.Since(tr.Start).Milliseconds(),
		TTFBMs:           tr.TTFBMs,
		UpTTFBMs:         tr.UpTTFBMs,
		PromptTokens:     tr.PromptTokens,
		CompletionTokens: tr.CompletionTokens,
		TotalTokens:      tr.TotalTokens,
		Credit:           tr.Credit,
		HasCredit:        tr.HasCredit,
		CacheHitTokens:   tr.CacheHitTokens,
		CacheMissTokens:  tr.cacheMissTokens(),
		ToolsDeclared:    tr.ToolsDeclared,
		ToolCalls:        tr.ToolCalls,
		ClientIP:         tr.ClientIP,
		UserAgent:        tr.UA,
	})
	// 运行日志的「对话」频道（面板「运行日志」页）：归档开关关着也要打，这行是内存日志。
	logChatRow(tr, status, outcome, time.Since(tr.Start), clientInfo)
}

// traceClientInfo 读「记录调用来源」开关（热改，每次请求现读）。
func (h *Handler) traceClientInfo() bool {
	h.rtMu.RLock()
	defer h.rtMu.RUnlock()
	return h.cfg.RequestClientInfo
}

// SetRequestClientInfo 热改来源记录开关（面板保存 logging.request_client_info 时调用）。
func (h *Handler) SetRequestClientInfo(on bool) {
	h.rtMu.Lock()
	h.cfg.RequestClientInfo = on
	h.rtMu.Unlock()
}
