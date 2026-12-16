package upstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// 社区活动域（2026-winter 21 天打卡挑战）。与积分/鉴权域同属 xiaohuanxiong.com，
// 但活动接口挂在 community 子域下，单独一个基址：
//
//	https://community.xiaohuanxiong.com/api/web/community/v1
//
// 活动接口用账号的 Bearer access_token（与桌面端同源）；无 Bearer 也能读的只有
// checkin/rewards/public（阶段奖励公开表）。
const (
	CommunityBase      = "https://community.xiaohuanxiong.com"
	CommunityAPIPrefix = "/api/web/community/v1"
	// WinterActivityCode 是「21 天打卡挑战」的活动码。
	WinterActivityCode = "2026-winter"
)

// communityBase 返回社区活动 API 基址（可被 config.upstream.community_base 覆盖）。
func (c *Client) communityBase() string {
	c.hostMu.RLock()
	base := c.community
	c.hostMu.RUnlock()
	if base == "" {
		base = CommunityBase + CommunityAPIPrefix
	}
	return base
}

// SetCommunityBase 覆盖社区 API 基址（测试/自建镜像用）。空 = 恢复默认。
func (c *Client) SetCommunityBase(base string) {
	c.hostMu.Lock()
	c.community = strings.TrimRight(strings.TrimSpace(base), "/")
	c.hostMu.Unlock()
}

// CommunityBaseURL 返回社区 API 基址（面板展示「生效地址」用）。
func (c *Client) CommunityBaseURL() string { return c.communityBase() }

// commHeaders 构造社区接口请求头（Bearer + JSON）。a 为 nil 时只发匿名。
func (c *Client) commHeaders(a *auth.Auth) map[string]string {
	h := map[string]string{
		"Accept":       "application/json",
		"User-Agent":   DefaultWebUserAgent,
		"Content-Type": "application/json",
	}
	if a != nil && a.JWT() != "" {
		h["Authorization"] = "Bearer " + a.JWT()
	}
	return h
}

// communityCall 发一次社区接口请求，返回 data 节点（对象或数组皆可）。
//
// 社区接口信封是 {"biz_code":"success","message":"","data":…}（不是 office/points
// 的 {"code":0,"data":…}）。biz_code 非 success 时返回业务错误，便于面板区分
// 「未同意规则 / 活动已结束 / 次数不足」等状态。
func (c *Client) communityCall(method, path string, a *auth.Auth, body any) (any, error) {
	url := c.communityBase() + path
	resp, err := c.doJSON(method, url, body, c.commHeaders(a))
	if err != nil {
		return nil, err
	}
	if resp.Status < 200 || resp.Status >= 300 {
		hint := ""
		switch resp.Status {
		case 401:
			hint = "，登录态可能已失效"
		case 403:
			hint = "，接口权限受限（不是登录态失效）"
		case 429:
			hint = "，请求过于频繁，请稍后重试"
		}
		return nil, &Error{
			Kind:   Classify(resp.Status, string(resp.Body)),
			Status: resp.Status,
			Msg:    fmt.Sprintf("小浣熊社区接口 %s 失败（HTTP %d）%s: %s", path, resp.Status, hint, truncate(errorText(resp.Body), 200)),
		}
	}
	env := map[string]any{}
	if err := decodeJSONNumber(resp.Body, &env); err != nil {
		return nil, &Error{Kind: ErrServer, Status: 502, Msg: "小浣熊社区接口未返回有效 JSON"}
	}
	if bc := text(env, "biz_code"); bc != "" && bc != "success" && bc != "OK" {
		msg := text(env, "message", "msg")
		if msg == "" {
			msg = "业务码 " + bc
		}
		// 带上 biz_code 让调用方判断具体状态（如 insufficient_nuts / makeup_cycle_limit）。
		return nil, &BusinessError{Code: 0, Message: msg + " (" + bc + ")"}
	}
	return env["data"], nil
}

// decodeJSONNumber 解码 JSON（保留 Number 精度，与 payloadOf 同口径）。
func decodeJSONNumber(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(out)
}

// ── 活动详情 / 规则同意 ────────────────────────────────────────────────

// WinterActivity 是活动详情（GET community/v1/activities/2026-winter）。
type WinterActivity struct {
	ActivityCode string `json:"activity_code"`
	Name         string `json:"name"`
	Title        string `json:"title"`
	Status       int64  `json:"status"`
	Stage        string `json:"stage"` // in_progress / ...
	StartTime    string `json:"start_time"`
	EndTime      string `json:"end_time"`
	CanSubmit    bool   `json:"can_submit"`
}

// ChallengeActivity 查活动详情（需登录）。
func (c *Client) ChallengeActivity(a *auth.Auth) (WinterActivity, error) {
	raw, err := c.communityCall(http.MethodGet, "/activities/"+WinterActivityCode, a, nil)
	if err != nil {
		return WinterActivity{}, err
	}
	data := asMap(raw)
	return WinterActivity{
		ActivityCode: text(data, "activity_code"),
		Name:         text(data, "name"),
		Title:        text(data, "title"),
		Status:       nonNegative(data["status"]),
		Stage:        text(data, "stage"),
		StartTime:    text(data, "start_time"),
		EndTime:      text(data, "end_time"),
		CanSubmit:    boolOf(data["can_submit"]),
	}, nil
}

// ChallengeConsent 查是否已同意活动规则（GET community/v1/winter/consent）。
func (c *Client) ChallengeConsent(a *auth.Auth) (bool, error) {
	raw, err := c.communityCall(http.MethodGet, "/winter/consent", a, nil)
	if err != nil {
		return false, err
	}
	return boolOf(asMap(raw)["accepted"]), nil
}

// ChallengeAcceptRules 同意活动规则（POST community/v1/winter/consent {accepted:true}）。
func (c *Client) ChallengeAcceptRules(a *auth.Auth) (bool, error) {
	raw, err := c.communityCall(http.MethodPost, "/winter/consent", a, map[string]any{"accepted": true})
	if err != nil {
		return false, err
	}
	return boolOf(asMap(raw)["accepted"]), nil
}

// ── 打卡日历 / 资产 ────────────────────────────────────────────────────

// CheckinDay 是日历中的一天。
type CheckinDay struct {
	Date   string `json:"date"`
	Status string `json:"status"` // checked_auto / checked_makeup / today / future / missed
}

// CheckinCycle 是一个周期（周一～周日）。
type CheckinCycle struct {
	CycleIndex      int64        `json:"cycle_index"`
	CycleStart      string       `json:"cycle_start"`
	CycleEnd        string       `json:"cycle_end"`
	ConsecutiveDays int64        `json:"consecutive_days"`
	MakeupUsed      int64        `json:"makeup_used"`
	MakeupLimit     int64        `json:"makeup_limit"`
	Days            []CheckinDay `json:"days"`
}

// CheckinCalendar 是打卡日历（GET .../activities/2026-winter/checkin/calendar）。
type CheckinCalendar struct {
	ActivityStatus string         `json:"activity_status"`
	Cycles         []CheckinCycle `json:"cycles"`
}

// ChallengeCalendar 查打卡日历。
func (c *Client) ChallengeCalendar(a *auth.Auth) (CheckinCalendar, error) {
	raw, err := c.communityCall(http.MethodGet, "/activities/"+WinterActivityCode+"/checkin/calendar", a, nil)
	if err != nil {
		return CheckinCalendar{}, err
	}
	data := asMap(raw)
	out := CheckinCalendar{ActivityStatus: text(data, "activity_status")}
	for _, rawCycle := range asSlice(data["cycles"]) {
		cy := asMap(rawCycle)
		if cy == nil {
			continue
		}
		cc := CheckinCycle{
			CycleIndex:      nonNegative(cy["cycle_index"]),
			CycleStart:      text(cy, "cycle_start"),
			CycleEnd:        text(cy, "cycle_end"),
			ConsecutiveDays: nonNegative(cy["consecutive_days"]),
			MakeupUsed:      nonNegative(cy["makeup_used"]),
			MakeupLimit:     nonNegative(cy["makeup_limit"]),
		}
		for _, rawDay := range asSlice(cy["days"]) {
			dm := asMap(rawDay)
			if dm == nil {
				continue
			}
			cc.Days = append(cc.Days, CheckinDay{Date: text(dm, "date"), Status: text(dm, "status")})
		}
		out.Cycles = append(out.Cycles, cc)
	}
	return out, nil
}

// ChallengeAssets 是「我的资产」（GET .../activities/2026-winter/me/assets）。
type ChallengeAssets struct {
	ActivityCode            string `json:"activity_code"`
	DrawCount               int64  `json:"draw_count"`
	NutBalance              int64  `json:"nut_balance"`
	RemainingCheckinCount   int64  `json:"remaining_checkin_count"`
	TotalCheckinDays        int64  `json:"total_checkin_days"`
	CurrentCycleConsecutive int64  `json:"current_cycle_consecutive_days"`
	RemainingMakeupQuota    int64  `json:"remaining_makeup_quota"`
	TotalActivatedInvites   int64  `json:"total_activated_invitations"`
	Bag15d                  int64  `json:"checkin_bag_15d"`
	Badge20d                int64  `json:"checkin_badge_20d"`
	Badge28d                int64  `json:"checkin_badge_28d"`
}

// ChallengeAssetsOf 查活动资产。
func (c *Client) ChallengeAssetsOf(a *auth.Auth) (ChallengeAssets, error) {
	raw, err := c.communityCall(http.MethodGet, "/activities/"+WinterActivityCode+"/me/assets", a, nil)
	if err != nil {
		return ChallengeAssets{}, err
	}
	data := asMap(raw)
	return ChallengeAssets{
		ActivityCode:            text(data, "activity_code"),
		DrawCount:               nonNegative(data["draw_count"]),
		NutBalance:              nonNegative(data["nut_balance"]),
		RemainingCheckinCount:   nonNegative(data["remaining_checkin_count"]),
		TotalCheckinDays:        nonNegative(data["total_checkin_days"]),
		CurrentCycleConsecutive: nonNegative(data["current_cycle_consecutive_days"]),
		RemainingMakeupQuota:    nonNegative(data["remaining_makeup_quota"]),
		TotalActivatedInvites:   nonNegative(data["total_activated_invitations"]),
		Bag15d:                  nonNegative(data["checkin_bag_15d"]),
		Badge20d:                nonNegative(data["checkin_badge_20d"]),
		Badge28d:                nonNegative(data["checkin_badge_28d"]),
	}, nil
}

// ── 阶段奖励 ───────────────────────────────────────────────────────────

// ChallengeReward 是累计打卡阶段奖励（3/7/14/21 天）。
type ChallengeReward struct {
	ID             int64  `json:"id"`
	Days           int64  `json:"days"`
	PrizeName      string `json:"prize_name"`
	PrizeType      string `json:"prize_type"` // virtual / nut / physical
	ImageURL       string `json:"image_url,omitempty"`
	StockRemaining *int64 `json:"stock_remaining,omitempty"`
	Available      bool   `json:"available"` // 当前天数已达标可领
	Claimed        bool   `json:"claimed"`
	SoldOut        bool   `json:"sold_out"`
}

func parseChallengeRewards(raw any) []ChallengeReward {
	out := []ChallengeReward{}
	for _, item := range asSlice(raw) {
		obj := asMap(item)
		if obj == nil {
			continue
		}
		rw := ChallengeReward{
			ID:        nonNegative(obj["id"]),
			Days:      nonNegative(obj["days"]),
			PrizeName: text(obj, "prize_name"),
			PrizeType: text(obj, "prize_type"),
			ImageURL:  text(obj, "image_url"),
			Available: boolOf(obj["available"]),
			Claimed:   boolOf(obj["claimed"]),
			SoldOut:   boolOf(obj["sold_out"]),
		}
		if sr, ok := obj["stock_remaining"]; ok && sr != nil {
			v := nonNegative(sr)
			rw.StockRemaining = &v
		}
		out = append(out, rw)
	}
	return out
}

// ChallengePublicRewards 查阶段奖励公开表（无需登录，GET .../winter/checkin/rewards/public）。
func (c *Client) ChallengePublicRewards() ([]ChallengeReward, error) {
	raw, err := c.communityCall(http.MethodGet, "/winter/checkin/rewards/public", nil, nil)
	if err != nil {
		return nil, err
	}
	return parseChallengeRewards(raw), nil
}

// ChallengeRewards 查当前账号的阶段奖励（需登录，含 available/claimed）。
func (c *Client) ChallengeRewards(a *auth.Auth) ([]ChallengeReward, error) {
	raw, err := c.communityCall(http.MethodGet, "/winter/checkin/rewards", a, nil)
	if err != nil {
		return nil, err
	}
	return parseChallengeRewards(raw), nil
}

// ChallengeClaimReward 领取阶段奖励（POST .../winter/checkin/rewards/{id}/claim），返回 reward_order_id。
func (c *Client) ChallengeClaimReward(a *auth.Auth, rewardID int64) (int64, error) {
	raw, err := c.communityCall(http.MethodPost, fmt.Sprintf("/winter/checkin/rewards/%d/claim", rewardID), a, map[string]any{})
	if err != nil {
		return 0, err
	}
	return nonNegative(asMap(raw)["reward_order_id"]), nil
}

// ── 抽奖 ───────────────────────────────────────────────────────────────

// LotteryDraw 是一次抽奖结果。
type LotteryDraw struct {
	ActivityCode   string `json:"activity_code"`
	RequestID      string `json:"request_id"`
	SectorCode     string `json:"sector_code"`
	PrizeCode      string `json:"prize_code"`
	PrizeName      string `json:"prize_name"`
	PrizeType      string `json:"prize_type"`
	WheelSector    string `json:"wheel_sector"`
	DrawCount      int64  `json:"draw_count"`
	NutBalance     int64  `json:"nut_balance"`
	RedeemCode     string `json:"redeem_code"`
	RewardOrderID  int64  `json:"reward_order_id"`
	DeliveryStatus int64  `json:"delivery_status"`
}

// ChallengeDraw 抽 1 次奖（POST .../activities/2026-winter/lottery/draw {request_id}）。
func (c *Client) ChallengeDraw(a *auth.Auth, requestID string) (LotteryDraw, error) {
	raw, err := c.communityCall(http.MethodPost, "/activities/"+WinterActivityCode+"/lottery/draw", a,
		map[string]any{"request_id": requestID})
	if err != nil {
		return LotteryDraw{}, err
	}
	data := asMap(raw)
	return LotteryDraw{
		ActivityCode:   text(data, "activity_code"),
		RequestID:      text(data, "request_id"),
		SectorCode:     text(data, "sector_code"),
		PrizeCode:      text(data, "prize_code"),
		PrizeName:      text(data, "prize_name"),
		PrizeType:      text(data, "prize_type"),
		WheelSector:    text(data, "wheel_sector"),
		DrawCount:      nonNegative(data["draw_count"]),
		NutBalance:     nonNegative(data["nut_balance"]),
		RedeemCode:     text(data, "redeem_code"),
		RewardOrderID:  nonNegative(data["reward_order_id"]),
		DeliveryStatus: nonNegative(data["delivery_status"]),
	}, nil
}

// LotteryRecord 是一条抽奖记录。
type LotteryRecord struct {
	PrizeName string `json:"prize_name"`
	CreatedAt string `json:"created_at"`
}

// ChallengeLotteryRecords 查抽奖记录（GET .../me/lottery-records）。
func (c *Client) ChallengeLotteryRecords(a *auth.Auth, limit int) ([]LotteryRecord, int64, error) {
	if limit <= 0 {
		limit = 20
	}
	raw, err := c.communityCall(http.MethodGet,
		fmt.Sprintf("/activities/%s/me/lottery-records?paging.offset=0&paging.limit=%d", WinterActivityCode, limit), a, nil)
	if err != nil {
		return nil, 0, err
	}
	data := asMap(raw)
	out := []LotteryRecord{}
	for _, item := range asSlice(data["items"]) {
		obj := asMap(item)
		if obj == nil {
			continue
		}
		out = append(out, LotteryRecord{PrizeName: text(obj, "prize_name"), CreatedAt: text(obj, "created_at")})
	}
	return out, nonNegative(asMap(data["paging"])["total"]), nil
}

// ChallengeNutFlows 查坚果流水（GET .../me/nut-flows）。
func (c *Client) ChallengeNutFlows(a *auth.Auth, limit int) ([]map[string]any, int64, error) {
	if limit <= 0 {
		limit = 20
	}
	raw, err := c.communityCall(http.MethodGet,
		fmt.Sprintf("/activities/%s/me/nut-flows?paging.offset=0&paging.limit=%d", WinterActivityCode, limit), a, nil)
	if err != nil {
		return nil, 0, err
	}
	data := asMap(raw)
	out := []map[string]any{}
	for _, item := range asSlice(data["items"]) {
		if obj := asMap(item); obj != nil {
			out = append(out, obj)
		}
	}
	return out, nonNegative(asMap(data["paging"])["total"]), nil
}

// ── 阶段奖励 / 奖励单 ──────────────────────────────────────────────────

// ChallengeRewardOrders 查我的奖励单（GET .../me/reward-orders）。
func (c *Client) ChallengeRewardOrders(a *auth.Auth, limit int) ([]map[string]any, int64, error) {
	if limit <= 0 {
		limit = 20
	}
	raw, err := c.communityCall(http.MethodGet,
		fmt.Sprintf("/activities/%s/me/reward-orders?paging.offset=0&paging.limit=%d", WinterActivityCode, limit), a, nil)
	if err != nil {
		return nil, 0, err
	}
	data := asMap(raw)
	out := []map[string]any{}
	for _, item := range asSlice(data["items"]) {
		if obj := asMap(item); obj != nil {
			out = append(out, obj)
		}
	}
	return out, nonNegative(asMap(data["paging"])["total"]), nil
}

// ── 补卡 ───────────────────────────────────────────────────────────────

// ChallengeMakeup 补卡（POST .../checkin/makeup {target_date}）。
func (c *Client) ChallengeMakeup(a *auth.Auth, targetDate string) (string, error) {
	raw, err := c.communityCall(http.MethodPost, "/activities/"+WinterActivityCode+"/checkin/makeup", a,
		map[string]any{"target_date": targetDate})
	if err != nil {
		return "", err
	}
	return text(asMap(raw), "result"), nil
}

// ── 邀请 ───────────────────────────────────────────────────────────────

// ChallengeInvitations 查邀请聚合（GET .../invitations/aggregation）。
func (c *Client) ChallengeInvitations(a *auth.Auth) (map[string]any, error) {
	raw, err := c.communityCall(http.MethodGet, "/activities/"+WinterActivityCode+"/invitations/aggregation", a, nil)
	if err != nil {
		return nil, err
	}
	return asMap(raw), nil
}

// ── map 取值小工具 ────────────────────────────────────────────────────

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}
