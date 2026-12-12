package panel

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// dailyClaimAuth 取某 uid 的活凭证；凭证不在池里返回 404。
func (p *Panel) dailyClaimAuth(w http.ResponseWriter, uid string) (*auth.Auth, bool) {
	if p.cfg.Upstream == nil || p.cfg.Pool == nil {
		writeErr(w, http.StatusNotImplemented, "upstream unavailable")
		return nil, false
	}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return nil, false
	}
	return a, true
}

// dailyClaimStatus 查某账号今日领取资格（走 setting_info，免费）。
//
// 面板「每日积分」列据此显示：今日可领 N / 已领取 / 未开启。
func (p *Panel) dailyClaimStatus(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a, ok := p.dailyClaimAuth(w, uid)
	if !ok {
		return
	}
	claim, err := p.cfg.Upstream.DailyClaimPermission(a)
	if err != nil {
		writeErr(w, http.StatusBadGateway, publicErr(err))
		return
	}
	writeJSON(w, http.StatusOK, claim)
}

// dailyClaimPrepare 准备领取：后端拿一次性 claim_token（不需要验证码）交给浏览器，
// **不泄露账号凭证**。浏览器拿 claim_token 去跑阿里云验证，再调 claim。
func (p *Panel) dailyClaimPrepare(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a, ok := p.dailyClaimAuth(w, uid)
	if !ok {
		return
	}
	prep, err := p.cfg.Upstream.PrepareDailyClaim(a)
	if err != nil {
		writeErr(w, dailyClaimStatus(err), publicErr(err))
		return
	}
	writeJSON(w, http.StatusOK, prep)
}

type dailyClaimRequest struct {
	ClaimToken   string `json:"claim_token"`
	CaptchaParam string `json:"captcha_param"`
}

// dailyClaimCommit 提交领取：浏览器阿里云验证产出的 captcha_param 回传，后端用账号 token 完成 claim。
func (p *Panel) dailyClaimCommit(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a, ok := p.dailyClaimAuth(w, uid)
	if !ok {
		return
	}
	var req dailyClaimRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	res, err := p.cfg.Upstream.ClaimDailyPoints(a, req.ClaimToken, req.CaptchaParam)
	if err != nil {
		if upstream.IsAlreadyClaimed(err) {
			// 今日已领取不是错误：如实回报终态，前端据此刷新为「已领取」。
			writeJSON(w, http.StatusOK, map[string]any{"status": "already_claimed", "upstream_status": "claimed"})
			return
		}
		writeErr(w, dailyClaimStatus(err), publicErr(err))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// dailyClaimStatus 把领取错误码映射成 HTTP 状态，便于前端区分重试/终态。
func dailyClaimStatus(err error) int {
	var de *upstream.DailyClaimError
	if !errors.As(err, &de) {
		return http.StatusBadGateway
	}
	switch de.Code {
	case upstream.CodeDailyCaptchaInvalid:
		return http.StatusUnprocessableEntity // 422：验证未通过，前端重新验证
	case upstream.CodeDailyCaptchaUnavail, upstream.CodeDailyProcessing:
		return http.StatusServiceUnavailable // 503：稍后重试
	case upstream.CodeDailyTokenExpired, upstream.CodeDailyTokenExpiredAlt:
		return http.StatusGone // 410：claim_token 过期，需重新 prepare
	case upstream.CodeDailyAlreadyClaimed:
		return http.StatusOK
	case 100000:
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}
