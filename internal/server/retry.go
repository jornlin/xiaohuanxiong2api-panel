// retry.go 上游失败后的本地换号重试策略：预算、退避、最终错误口径与请求级尝试轨迹。
//
// 口径（2026-12-20）：
//   - 除「客户端主动断开/取消（499）」外，所有上游错误都换号重试，不再遇到错误立即抛出；
//   - 上游繁忙/限流/5xx/额度/凭证失效用宽预算（MaxRotate + BusyRotate，默认 3+6）；
//   - 其余（400/422/业务错误）用基础预算（MaxRotate，默认 3），仍会换号；
//   - 每次换号前做短退避（指数增长 + ±50% 抖动），避免并发请求同步撞上游；
//   - 预算耗尽后把最后一次上游错误如实回给调用方（保留状态码与原文），
//     不再一律伪装成 503「所有账号不可用」。
package server

import (
	"context"
	"errors"
	"math/rand"
	"net/http"
	"strings"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/reqlog"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

const (
	defaultMaxRotate   = 3
	defaultBusyRotate  = 6
	defaultRetryDelay  = 250 * time.Millisecond
	defaultRetryMaxGap = 2 * time.Second
)

// retryPolicy 读取热改后的重试参数（ApplyRuntime 写入）。
func (h *Handler) retryPolicy() (maxRotate, busyRotate int, delay, maxDelay time.Duration) {
	h.rtMu.RLock()
	defer h.rtMu.RUnlock()
	maxRotate, busyRotate = h.cfg.MaxRotate, h.cfg.BusyRotate
	delay, maxDelay = h.cfg.RetryDelay, h.cfg.RetryMaxDelay
	if maxRotate <= 0 {
		maxRotate = defaultMaxRotate
	}
	if busyRotate < 0 {
		busyRotate = 0
	}
	if busyRotate > 20 {
		busyRotate = 20
	}
	if delay <= 0 {
		delay = defaultRetryDelay
	}
	if maxDelay <= 0 {
		maxDelay = defaultRetryMaxGap
	}
	return maxRotate, busyRotate, delay, maxDelay
}

// retryBudget 返回本次失败后允许的最大尝试次数（含已尝试的）。
// busyLike 的上游错误放宽到 MaxRotate + BusyRotate，其余用 MaxRotate。
func (h *Handler) retryBudget(err error) int {
	maxRotate, busyRotate, _, _ := h.retryPolicy()
	if busyLike(err) {
		return maxRotate + busyRotate
	}
	return maxRotate
}

// busyLike 判断错误是否属于「上游侧抖动/繁忙」：值得多试几个号。
func busyLike(err error) bool {
	var ue *upstream.Error
	if errors.As(err, &ue) {
		switch ue.Kind {
		case upstream.ErrSoftRate, upstream.ErrPlanLimit, upstream.ErrServer, upstream.ErrSessionDead, upstream.ErrAccountDisabled, upstream.ErrRiskLock, upstream.ErrAccountRestricted:
			return true
		}
		return false
	}
	var se *upstream.StreamError
	if errors.As(err, &se) {
		switch se.Kind() {
		case upstream.ErrSoftRate, upstream.ErrPlanLimit, upstream.ErrServer, upstream.ErrSessionDead, upstream.ErrAccountDisabled, upstream.ErrRiskLock, upstream.ErrAccountRestricted:
			return true
		}
	}
	return false
}

// retryable 是否应该换号重试：客户端主动取消/断开时停止，其余上游错误都换号。
func retryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var ue *upstream.Error
	if errors.As(err, &ue) {
		// 499 是「调用方已取消」的合成状态码。
		return ue.Status != 499
	}
	var se *upstream.StreamError
	if errors.As(err, &se) {
		return se.Status != 499
	}
	return true
}

// retryBackoff 换号前的短退避（指数增长，±50% 抖动，封顶 maxDelay）。
// 返回 false 表示请求上下文已结束，调用方应停止轮转。
func (h *Handler) retryBackoff(ctx context.Context, attempt int) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	_, _, base, maxD := h.retryPolicy()
	mult := 1.0
	if attempt > 0 {
		mult = 1 + float64(attempt)*0.5
		if mult > 4 {
			mult = 4
		}
	}
	d := time.Duration(float64(base) * mult * (0.5 + rand.Float64()))
	if d > maxD {
		d = maxD
	}
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// writeFinalUpstreamError 重试预算耗尽后的最终错误：保留上游状态码与原文。
// 只有完全没有可尝试账号（lastErr == nil）时才回 503 no_healthy_account。
func writeFinalUpstreamError(w http.ResponseWriter, lastErr error) {
	if lastErr == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account",
			"all accounts unavailable (cooling/disabled)")
		return
	}
	var ue *upstream.Error
	if errors.As(lastErr, &ue) {
		status := ue.Status
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		writeOpenAIError(w, status, "upstream_rejected", ue.Msg)
		return
	}
	var se *upstream.StreamError
	if errors.As(lastErr, &se) {
		status := se.Status
		if se.Kind() == upstream.ErrNone {
			// 流内业务拒绝（模型/参数类）沿用原口径回 429，提示客户端退避/换模型。
			status = http.StatusTooManyRequests
		}
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		writeOpenAIError(w, status, "upstream_rejected", se.Error())
		return
	}
	writeOpenAIError(w, http.StatusBadGateway, "upstream_error", lastErr.Error())
}

// ---------------------------------------------------------------------------
// 换号重试轨迹：给请求记录/运行日志留下「换了几个号、每次为什么失败」的证据。

// noteAttempt 记录一次账号尝试：Account 覆盖为当前账号（成功时即实际服务号），Attempts 累加，
// 并在 Trail 里追加一条进行中的记录（finishAttempt 回填结果与耗时）。
func (t *reqTrace) noteAttempt(acct *auth.Auth) {
	if t == nil || acct == nil {
		return
	}
	t.Account = accountLabel(acct.UID, acct.Nickname)
	t.Attempts++
	t.attemptAt = time.Now()
	t.Trail = append(t.Trail, reqlog.Attempt{Account: t.Account, Proxy: t.Proxy})
}

// finishAttempt 回填最近一次尝试的结果：err==nil 记 200 成功，否则记上游状态码/错误分类/原因。
func (t *reqTrace) finishAttempt(err error) {
	if t == nil || len(t.Trail) == 0 {
		return
	}
	a := &t.Trail[len(t.Trail)-1]
	a.Ms = time.Since(t.attemptAt).Milliseconds()
	if a.Ms < 1 {
		a.Ms = 1
	}
	if err == nil {
		a.Status = http.StatusOK
		return
	}
	var ue *upstream.Error
	if errors.As(err, &ue) {
		a.Status = ue.Status
		a.Kind = ue.Kind.String()
		a.Msg = clipAttemptMsg(ue.Msg)
		return
	}
	var se *upstream.StreamError
	if errors.As(err, &se) {
		a.Status = se.Status
		a.Kind = se.Kind().String()
		a.Msg = clipAttemptMsg(se.Msg)
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		a.Status = 499
		a.Kind = "canceled"
		a.Msg = clipAttemptMsg(err.Error())
		return
	}
	a.Kind = "error"
	a.Msg = clipAttemptMsg(err.Error())
}

// clipAttemptMsg 截断单次尝试的错误原因，避免归档/面板被上游长报文撑大。
func clipAttemptMsg(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	r := []rune(s)
	if len(r) <= 160 {
		return s
	}
	return string(r[:160]) + "…"
}
