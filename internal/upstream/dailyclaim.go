// dailyclaim.go 每日积分「手动领取」协议（2026-12-09 起上游规则变更）。
//
// 旧规则：每日 300 分由服务端 00:00 自动入账、当晚 24:00 清零，客户端侧无可触发开关。
// 新规则：必须用户主动领取，且领取要过阿里云无痕/滑块验证；领取后有效期 7 天（含当天）。
//
// 协议（网页端 v1.3.1 实测确认）：
//
//	① 资格查询：GET {origin}/api/web/office/v3/setting_info → data.daily_point_claim
//	   = {enabled, status:"claimable"|"claimed"|..., points, business_date_timestamp}
//	② 准备领取：POST {points}/v2/daily-claim/prepare  body {}
//	   → data {claim_token, business_date, points, registered_at}     ← 不需要验证码
//	③ 阿里云验证：浏览器里由 SDK(SceneId 1pkmy0x3) 产出 CaptchaVerifyParam 字符串
//	④ 提交领取：POST {points}/v2/daily-claim  body {claim_token, captcha_param}
//	   → data {status:"claimed", granted_points, available_points, expire_at}
//
// 关键结论：③ 无法纯服务端伪造——上游校验阿里云签名（假/空 captcha_param 分别被
// 1000201 captcha_invalid / 100000 request_body_error 拒绝）。自动化必须三段式：
// 后端 prepare → 浏览器 SDK 产 captcha_param → 后端 claim（见 panel 的 daily-claim 端点）。
//
// 领取业务码（与网页端 es 表一致）：
//
//	1000201 captcha_invalid     验证未通过 → 重新验证
//	1000202 captcha_unavailable 验证服务不可用 → 稍后
//	1000203 expired             claim_token 过期 → 重新 prepare
//	1000204 already_claimed     今日已领取（终态）
//	1000205 processing          处理中 → 稍后复查
//	1000206 failed              业务失败
//	1000207 expired             claim_token 过期
package upstream

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// 每日积分领取路径（v2 前缀拼在 pointsV2Base() 后）。
const (
	DailyClaimPreparePath = "/daily-claim/prepare"
	DailyClaimPath        = "/daily-claim"
)

// 领取业务码常量。
const (
	CodeDailyCaptchaInvalid   = 1000201
	CodeDailyCaptchaUnavail   = 1000202
	CodeDailyTokenExpired     = 1000203
	CodeDailyAlreadyClaimed   = 1000204
	CodeDailyProcessing       = 1000205
	CodeDailyFailed           = 1000206
	CodeDailyTokenExpiredAlt  = 1000207
)

// DailyPointClaim 是 setting_info.daily_point_claim 的解析结果。
type DailyPointClaim struct {
	Enabled               bool   `json:"enabled"`
	Status                string `json:"status"` // claimable | claimed | ...（上游原文）
	Points                int64  `json:"points"` // 今日可领/已领面额
	BusinessDateTimestamp int64  `json:"business_date_timestamp"`
}

// Claimable 今日是否还能领取。
func (d DailyPointClaim) Claimable() bool { return d.Enabled && d.Status == "claimable" }

// DailyClaimPreparation 是 prepare 的返回（claim_token 一次性，交给浏览器验证后回传）。
type DailyClaimPreparation struct {
	ClaimToken   string `json:"claim_token"`
	BusinessDate string `json:"business_date"`
	Points       int64  `json:"points"`
	RegisteredAt string `json:"registered_at"`
}

// DailyClaimResult 是 claim 成功后的返回。
type DailyClaimResult struct {
	Status          string `json:"status"` // 期望 "claimed"
	GrantedPoints   int64  `json:"granted_points"`
	AvailablePoints int64  `json:"available_points"`
	ExpireAt        string `json:"expire_at"`
}

// DailyClaimError 带业务码的领取错误，方便面板按码给出准确提示。
type DailyClaimError struct {
	Code int    `json:"code"`
	Msg  string `json:"message"`
}

func (e *DailyClaimError) Error() string {
	return fmt.Sprintf("每日积分领取失败(%d): %s", e.Code, e.Msg)
}

// IsAlreadyClaimed 判定「今日已领取」终态。
func IsAlreadyClaimed(err error) bool {
	var de *DailyClaimError
	return errors.As(err, &de) && de.Code == CodeDailyAlreadyClaimed
}

// asDailyClaimError 把 payloadOf 抛出的 *BusinessError 归一成 *DailyClaimError（带码）。
func asDailyClaimError(err error) error {
	var be *BusinessError
	if errors.As(err, &be) {
		return &DailyClaimError{Code: be.Code, Msg: be.Message}
	}
	return err
}

// DailyPointClaimOf 从 setting_info 的 data 里解析 daily_point_claim（缺字段返回零值）。
func DailyPointClaimOf(data map[string]any) DailyPointClaim {
	raw, _ := data["daily_point_claim"].(map[string]any)
	if raw == nil {
		return DailyPointClaim{}
	}
	out := DailyPointClaim{
		Enabled: raw["enabled"] == true,
		Status:  text(raw, "status"),
		Points:  mustInt(raw["points"]),
	}
	if n, ok := asInt64(raw["business_date_timestamp"]); ok {
		out.BusinessDateTimestamp = n
	}
	return out
}

// DailyClaimPermission 查今日领取资格（走 setting_info，稳定 200、免费）。
func (c *Client) DailyClaimPermission(a *auth.Auth) (DailyPointClaim, error) {
	data, err := c.OfficeSettingInfo(a)
	if err != nil {
		return DailyPointClaim{}, err
	}
	return DailyPointClaimOf(data), nil
}

// PrepareDailyClaim 走 ② prepare，拿一次性 claim_token（不需要验证码）。
// 用 web 会话头：这是 points 域网页接口，桌面头会偏离真实流量。
func (c *Client) PrepareDailyClaim(a *auth.Auth) (DailyClaimPreparation, error) {
	resp, err := c.doJSON(http.MethodPost, c.pointsV2Base()+DailyClaimPreparePath, map[string]any{},
		c.clientClaimHeaders(a))
	if err != nil {
		return DailyClaimPreparation{}, err
	}
	data, err := claimPayload(resp, "每日积分准备")
	if err != nil {
		return DailyClaimPreparation{}, err
	}
	out := DailyClaimPreparation{
		ClaimToken:   text(data, "claim_token"),
		BusinessDate: text(data, "business_date"),
		Points:       mustInt(data["points"]),
		RegisteredAt: text(data, "registered_at"),
	}
	if out.ClaimToken == "" {
		return DailyClaimPreparation{}, &Error{Kind: ErrServer, Status: 502, Msg: "每日积分准备响应缺少 claim_token"}
	}
	return out, nil
}

// ClaimDailyPoints 走 ④ 提交领取，captchaParam 为浏览器里阿里云 SDK 产出的 CaptchaVerifyParam。
func (c *Client) ClaimDailyPoints(a *auth.Auth, claimToken, captchaParam string) (DailyClaimResult, error) {
	claimToken = strings.TrimSpace(claimToken)
	captchaParam = strings.TrimSpace(captchaParam)
	if claimToken == "" || captchaParam == "" {
		return DailyClaimResult{}, &DailyClaimError{Code: 100000, Msg: "claim_token 与 captcha_param 均为必填"}
	}
	body := map[string]any{"claim_token": claimToken, "captcha_param": captchaParam}
	resp, err := c.doJSON(http.MethodPost, c.pointsV2Base()+DailyClaimPath, body, c.clientClaimHeaders(a))
	if err != nil {
		return DailyClaimResult{}, err
	}
	data, err := claimPayload(resp, "每日积分领取")
	if err != nil {
		return DailyClaimResult{}, err
	}
	return DailyClaimResult{
		Status:          text(data, "status"),
		GrantedPoints:   mustInt(data["granted_points"]),
		AvailablePoints: mustInt(data["available_points"]),
		ExpireAt:        text(data, "expire_at"),
	}, nil
}

// claimPayload 解析每日积分响应：**先看业务码再判 HTTP 状态**。
// 上游对验证失败（captcha_invalid 等）返回 HTTP 400 + 业务码，若直接走 payloadOf
// 会被当成普通 HTTP 错误、丢掉业务码（面板就无法据此给出「重新验证/已领取」提示）。
func claimPayload(resp *apiResponse, action string) (map[string]any, error) {
	if code, msg := businessCode(resp); code != 0 {
		return nil, &DailyClaimError{Code: code, Msg: orDefault(msg, fmt.Sprintf("code=%d", code))}
	}
	data, err := payloadOf(resp, action)
	if err != nil {
		return nil, asDailyClaimError(err)
	}
	return data, nil
}

// businessCode 从响应体里取业务码（没有返回 0）。与 account.go 的 businessCodeOf 不同：
// 这里同时返回 message，便于把上游文案透传给面板。
func businessCode(resp *apiResponse) (int, string) {
	var envelope struct {
		Code    any    `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(resp.Body, &envelope) != nil {
		return 0, ""
	}
	switch v := envelope.Code.(type) {
	case float64:
		return int(v), envelope.Message
	case string:
		n, _ := strconv.Atoi(v)
		return n, envelope.Message
	}
	return 0, envelope.Message
}


// 每日积分请求专用的客户端标识（2026-12-12 从 v1.3.1 桌面客户端抓包实测）。
//
// 关键：daily-claim 的 captcha_param 由**桌面客户端身份**签发，上游会用同一套头
// 向阿里云核验身份；若用 web 身份（x-client-platform: web + Origin/Referer）去 claim，
// 身份不匹配，一律 captcha_invalid。所以这两个请求必须复刻桌面头：
//   - X-Client-Platform: desktop-macos（不是 web）
//   - X-Client-Name: raccoon-work / X-Client-Version: 1.3.1 / X-Client-Page: local-agent
//   - **不带** Origin / Referer（客户端发的是空 Referer）
//   - UA 用客户端真实串（含「商汤小浣熊/1.3.1 ... Electron/41.0.1」）
const (
	DefaultClaimClientName     = "raccoon-work"
	DefaultClaimClientPlatform = "desktop-macos"
	DefaultClaimClientVersion  = "1.3.1"
	DefaultClaimClientPage     = "local-agent"
	// 与客户端 CDP 抓到的 UA 一致（Chrome/146 + 商汤小浣熊/1.3.1 + Electron/41）。
	DefaultClaimUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) " +
		"AppleWebKit/537.36 (KHTML, like Gecko) 商汤小浣熊/1.3.1 Chrome/146.0.7680.72 " +
		"Electron/41.0.1 Safari/537.36"
)

// clientClaimHeaders 复刻桌面客户端领每日积分的身份头（不含 Origin/Referer）。
func (c *Client) clientClaimHeaders(a *auth.Auth) map[string]string {
	h := map[string]string{
		"Accept":            "application/json",
		"User-Agent":        DefaultClaimUserAgent,
		"X-Client-Name":     DefaultClaimClientName,
		"X-Client-Platform": DefaultClaimClientPlatform,
		"X-Client-Version":  DefaultClaimClientVersion,
		"X-Client-Page":     DefaultClaimClientPage,
	}
	if a != nil {
		h["Authorization"] = "Bearer " + a.JWT()
	}
	return h
}
