// account.go 账号侧口径：额度/积分、每日签到、凭证准备（含授权码换票）。
//
// 小浣熊只有一套账号体系：GET {points_base}/balance 给积分（available_points
// 及各来源分类），每日发放由服务端 00:00 自动入账（bills 流水可查），
// GET {points_base}/bills 给逐笔发放/到期流水。
package upstream

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// 计量单位：小浣熊按积分计费，面板显示「积分」。
const (
	UnitCredit = "积分"
	UnitUSD    = "USD"
)

// EntUsage 是额度快照（面板/调度器共用）。
type EntUsage struct {
	Remain int64 `json:"remain"`
	Total  int64 `json:"total"`
	Expire int64 `json:"expire,omitempty"`
	// ExpirePoints 上面那个时刻会作废的积分额（只算每日批次，不含不会过期的奖励/充值）。
	ExpirePoints int64 `json:"expire_points,omitempty"`
	Daily        int64 `json:"daily,omitempty"`
	// DailyToday 今天发放的每日积分（顶部「今日已用每日额度」的基数）。
	DailyToday int64 `json:"daily_today,omitempty"`
	Monthly    int64 `json:"monthly,omitempty"`
	Reward     int64 `json:"reward,omitempty"`
	Topup      int64 `json:"topup,omitempty"`
	// Chargeable 是上游口径的「可扣费积分」（total_chargeable_points）。available_points
	// 可能含锁定/保留部分，选号与「还有没有额度」应以 Chargeable 为准；字段缺失时
	// ChargeableKnown=false，调用方回落到 Remain。
	Chargeable      int64 `json:"chargeable,omitempty"`
	ChargeableKnown bool  `json:"chargeable_known,omitempty"`
	// BucketsExact 四桶（每日/月会员/奖励/充值）是否来自 v1 balance 的权威拆分。
	// setting_info 回退路径只有总额，四桶是流水推算/合并的，此时为 false。
	BucketsExact bool `json:"buckets_exact,omitempty"`
	// BucketsKnown 四桶本次是否真的算出来了（v1 balance 或 QuotaBuckets 成功）。
	// 流水 403 时 QuotaBuckets 失败 → false，调用方应保留上一份桶快照，不能拿 0 覆盖。
	BucketsKnown bool `json:"buckets_known,omitempty"`
	// DailyTodayKnown 今天发放的每日积分是否已知（需要看流水；v1 balance 本身没有）。
	DailyTodayKnown bool `json:"daily_today_known,omitempty"`
	// 冻结/企业保留标记：为 true 时对应桶不能当可花费余额算。
	TopupFrozen        bool  `json:"topup_frozen,omitempty"`
	EnterpriseReserved bool  `json:"enterprise_reserved,omitempty"`
	EnterpriseTopup    int64 `json:"enterprise_topup,omitempty"`
	// FrozenTopup 是 topup_frozen=true 时被冻结的充值积分额：v1 不可用期间
	// 也要能从可花费余额里扣掉（Topup 桶本身可能在回退快照里为 0）。
	FrozenTopup int64 `json:"frozen_topup,omitempty"`
	// ExtrasKnown 表示上面冻结/企业/归属字段本次是否由上游权威给出。
	// setting_info 回退只有总额，不能拿它的空值覆盖上一次 v1 的快照。
	ExtrasKnown bool `json:"extras_known,omitempty"`
	// OwnerType / OwnerID 是上游对这份余额的归属声明，用来校验 token 是否串号。
	OwnerType     string `json:"owner_type,omitempty"`
	OwnerID       string `json:"owner_id,omitempty"`
	OwnerMismatch bool   `json:"owner_mismatch,omitempty"`
	// 面板/池子要的三件美元口径字段：小浣熊只有积分，恒 0 / 空。
	Unit     string  `json:"unit,omitempty"`
	UsedUSD  float64 `json:"used_usd,omitempty"`
	LimitUSD float64 `json:"limit_usd,omitempty"`
}

// ExpireAt 返回到期时刻（毫秒）。
func (u EntUsage) ExpireAt() int64 { return u.Expire }

// RemainUSD 是面板的美元口径占位：小浣熊只有积分，恒 0。
func (u EntUsage) RemainUSD() float64 { return 0 }

// entUsagePack 是面板「额度明细」里的一条。
type entUsagePack struct {
	Name    string `json:"name"`
	Balance int64  `json:"balance"`
}

// CreditPackage 是面板额度页的打包形状。字段是前端 app.js 的契约
// （pkBySource/pkAccountSegments 读 remain/size/expire），别再退回只有 credits 的窄版——
// 那会让构成页把每个桶都判成「已用完」（remain undefined → 0）。
type CreditPackage struct {
	Group  string `json:"group,omitempty"`
	Name   string `json:"name"`
	Unit   string `json:"unit"`
	Remain int64  `json:"remain"`
	Size   int64  `json:"size"`
	// Expire 是批次到期（unix 秒）；0 = 上游没给到期信息，前端如实不画到期分布。
	Expire int64 `json:"expire,omitempty"`
}

// FetchQuota 返回原始额度节点（面板排障用）。
func (c *Client) FetchQuota(a *auth.Auth) (map[string]any, error) {
	resp, err := c.doJSON(http.MethodGet, c.pointsBase()+BalancePath, nil, c.authHeader(a))
	if err != nil {
		return nil, err
	}
	return payloadOf(resp, "额度查询")
}

// FetchPlan 返回订阅节点：小浣熊没有订阅接口，交给同一个额度响应兜住。
func (c *Client) FetchPlan(a *auth.Auth) (map[string]any, error) { return c.FetchQuota(a) }

// quotaBlockDuration 余额接口 403 后的静默窗口。30 个号轮流重打只会让上游风控更久，
// 期间用最后一次成功快照顶上。
const quotaBlockDuration = 30 * time.Minute

// QuotaBlocked 余额接口当前是否处于 403 熔断窗口（面板用来解释「积分不刷新」）。
func (c *Client) QuotaBlocked() bool {
	c.quotaMu.Lock()
	defer c.quotaMu.Unlock()
	return time.Now().Before(c.quotaBlockedUntil)
}

// billsBlocked v1 /bills 是否处于 403 静默窗口。
func (c *Client) billsBlocked() bool {
	c.quotaMu.Lock()
	defer c.quotaMu.Unlock()
	return time.Now().Before(c.billsBlockedUntil)
}

// noteBillsError 把 v1 /bills 的 403 记成 30 分钟静默：这是与 v1 balance 同批的
// 权限收紧，不是账号故障，重试没有意义。
func (c *Client) noteBillsError(err error) {
	var ue *Error
	if errors.As(err, &ue) && ue.Status == http.StatusForbidden {
		c.quotaMu.Lock()
		c.billsBlockedUntil = time.Now().Add(quotaBlockDuration)
		c.quotaMu.Unlock()
	}
}

// v2BillsBlocked 报告 v2 积分流水（/points/v2/bills）是否处于 403 静默窗口。
func (c *Client) v2BillsBlocked() bool {
	c.quotaMu.Lock()
	defer c.quotaMu.Unlock()
	return time.Now().Before(c.v2BillsBlockedUntil)
}

// noteV2BillsError 把 v2 流水的 403 记成 30 分钟静默：网关频率风控（X-TT-System-Error:3）
// 一旦触发，全池逐号重打只会把风控窗口越撑越长（2026-12-19 实测：100 号余额刷新后全池 403）。
func (c *Client) noteV2BillsError(err error) {
	var ue *Error
	if errors.As(err, &ue) && ue.Status == http.StatusForbidden {
		c.quotaMu.Lock()
		c.v2BillsBlockedUntil = time.Now().Add(quotaBlockDuration)
		c.quotaMu.Unlock()
	}
}

// OfficeSettingInfo 工作台的实时设置信息（GET /api/web/office/v3/setting_info）。
//
// 这是官方网页自己用的余额来源：2026-11-19 抓包确认网页「资源用量」页同时调
// `points/v1/balance`（403）和 `setting_info`（200），页面余额来自后者的
// available_points；point_grant_popups 是最近到账的通知列表（不是未入账）。
func (c *Client) OfficeSettingInfo(a *auth.Auth) (map[string]any, error) {
	resp, err := c.doJSON(http.MethodGet,
		c.originBase()+"/api/web/office/v3/setting_info", nil, c.webAuthHeader(a))
	if err != nil {
		return nil, err
	}
	return payloadOf(resp, "工作台设置信息")
}

// EnsureWebSession 保证账号以 **web 会话** 调一次 setting_info。
//
// 2026-11-20 实测：每日 300 积分在第一次 web 会话 setting_info 时惰性入账
// （v2 流水 client_type=web、created_at=调用时刻、grant_at=当天 00:00）。
// 桌面会话调 setting_info 会被网关 403（X-TT-System-Error:3）。所以流程是：
//  1. 先用现有票试一次（已经是 web 会话就直接触发）；
//  2. 403 时用 web 头续期换一张 web 会话票，再试一次。
//
// 返回 refreshed=true 时调用方必须 a.SaveAtomic()（refresh_token 已轮换）。
func (c *Client) EnsureWebSession(a *auth.Auth) (refreshed bool, popupPoints int64, err error) {
	data, err := c.OfficeSettingInfo(a)
	if err == nil {
		return false, popupPointsOf(data), nil
	}
	var ue *Error
	if !errors.As(err, &ue) || ue.Status != http.StatusForbidden {
		return false, 0, err
	}
	if _, rerr := c.refreshWeb(a); rerr != nil {
		return false, 0, rerr
	}
	data, err = c.OfficeSettingInfo(a)
	if err != nil {
		// 并发普通续期可能抢到了单飞，拿回的是桌面会话票 → 再 web 续期一次。
		// refresh_token 已轮换，这一次拿到的一定是 web 会话。
		if _, rerr2 := c.refreshWeb(a); rerr2 != nil {
			return true, 0, rerr2
		}
		data, err = c.OfficeSettingInfo(a)
		if err != nil {
			return true, 0, err
		}
	}
	return true, popupPointsOf(data), nil
}

// popupPointsOf 汇总 setting_info.point_grant_popups 里的到账积分。
// 注意：通知列表可能已被网页/客户端消费为空，0 不代表没到账——最终以流水复核为准。
func popupPointsOf(data map[string]any) int64 {
	items, _ := data["point_grant_popups"].([]any)
	var sum int64
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		sum += nonNeg(mustInt(item["points"]))
	}
	return sum
}

// UserEntUsageDetail 查一次积分余额并归一成 EntUsage。
//
// 两个来源，按可靠性排序：
//  1. v1 /points/v1/balance：有分类桶（每日/月/奖励/充值），但 2026-11-19 起对
//     Bearer 令牌一律 403（官方网页也 403，不是我们的请求差异）。
//  2. 工作台 /api/web/office/v3/setting_info 的 available_points：**官方网页在
//     balance 403 后就是用它显示余额**，只有总额、没有分类桶。
//
// balance 403 后进入 30 分钟熔断，期间直接走 setting_info，不再每轮对 30+ 个号
// 重打被拦的端点；两者都失败才回退最后一次成功快照。
func (c *Client) UserEntUsageDetail(a *auth.Auth) (EntUsage, error) {
	uid := ""
	if a != nil {
		uid = a.UID
	}
	c.quotaMu.Lock()
	blocked := time.Now().Before(c.quotaBlockedUntil)
	settingBlocked := time.Now().Before(c.settingBlockedUntil)
	cached, hasCache := c.quotaCache[uid]
	c.quotaMu.Unlock()

	cache := func(u EntUsage) {
		c.quotaMu.Lock()
		c.quotaCache[uid] = u
		c.quotaMu.Unlock()
	}

	if !blocked {
		if data, err := c.FetchQuota(a); err == nil {
			avail := mustInt(data["available_points"])
			if avail < 0 {
				return EntUsage{}, &Error{Kind: ErrServer, Status: 502, Msg: "小浣熊额度响应里没有 available_points"}
			}
			// 四个桶缺失时按 0 处理（必须显式钳住：mustInt 的「缺失 = -1」直接写进池子
			// 会让汇总变负、构成条百分比被算成负数）。
			daily, dailyOK := optInt(data["daily_points"])
			monthly, monthlyOK := optInt(data["monthly_points"])
			reward, rewardOK := optInt(data["reward_points"])
			topup, topupOK := optInt(data["topup_points"])
			daily, monthly, reward, topup = nonNeg(daily), nonNeg(monthly), nonNeg(reward), nonNeg(topup)
			// 可扣费积分：available_points 是「账面可用」，total_chargeable_points 才是
			// 上游实际会拿来扣费的额度（可能剔除了冻结/企业保留部分）。缺失时回落。
			chargeable, chargeableOK := optInt(data["total_chargeable_points"])
			if !chargeableOK {
				chargeable = avail
			}
			frozen := boolOf(data["topup_frozen"])
			var frozenTopup int64
			if frozen {
				frozenTopup = topup
			}
			usage := EntUsage{
				Unit:   UnitCredit,
				Remain: avail,
				// 国内积分不存在「总额」：上游不返回、可用也不等于额度上限。
				// 以前把 Total 写成 Remain，前端就永远显示「47528/47528」这种假分母。
				Total:              0,
				Daily:              daily,
				Monthly:            monthly,
				Reward:             reward,
				Topup:              topup,
				Chargeable:         chargeable,
				ChargeableKnown:    chargeableOK,
				BucketsExact:       dailyOK && monthlyOK && rewardOK && topupOK,
				BucketsKnown:       true,
				TopupFrozen:        frozen,
				FrozenTopup:        frozenTopup,
				EnterpriseReserved: boolOf(data["enterprise_reserved"]),
				EnterpriseTopup:    nonNeg(mustInt(data["enterprise_topup_points"])),
				OwnerType:          text(data, "owner_type"),
				ExtrasKnown:        true,
			}
			if oid := text(data, "owner_id"); oid != "" {
				usage.OwnerID = oid
				// 企业/组织号的 owner_id 是组织标识，本来就不等于个人 uid；
				// 只有个人归属（users/缺省）才做串号比对。
				if (usage.OwnerType == "" || usage.OwnerType == "users") &&
					a != nil && a.UID != "" && oid != a.UID {
					usage.OwnerMismatch = true
				}
			}
			cache(usage)
			return usage, nil
		} else {
			var ue *Error
			if errors.As(err, &ue) && ue.Status == http.StatusForbidden {
				c.quotaMu.Lock()
				c.quotaBlockedUntil = time.Now().Add(quotaBlockDuration)
				c.quotaMu.Unlock()
			}
		}
	}

	// 工作台 setting_info：官方网页同款余额口径（只有可用总额）。
	// 它同样会被网关频率风控（X-TT-System-Error:3）——403 后短期熔断 10 分钟，
	// 避免全池逐号重打把风控窗口越撑越长。
	if !settingBlocked {
		if data, serr := c.OfficeSettingInfo(a); serr == nil {
			if v := mustInt(data["available_points"]); v >= 0 {
				// setting_info 没有可扣费/桶字段：可扣费按总额兜底，但明确标 unknown，
				// 调用方不会把「账面可用」误当成「上游保证能扣」。
				usage := EntUsage{Unit: UnitCredit, Remain: v, Chargeable: v}
				// setting_info 只有总额：用 v2 发放流水按 FEFO 推算每日/永久两桶。
				// 失败保持 0（未知），不猜——daily=0 时「每日优先」自然不生效。
				if bk, berr := c.QuotaBuckets(a); berr == nil {
					daily := bk.Daily
					if perm := v - bk.Permanent; perm < daily {
						daily = perm
					}
					if daily < 0 {
						daily = 0
					}
					usage.Daily = daily
					usage.DailyToday = bk.TodayGrant
					usage.DailyTodayKnown = true
					usage.Reward = v - daily // 永久（月会员/奖励/充值合并口径）
					if usage.Reward < 0 {
						usage.Reward = 0
					}
					usage.Expire = bk.EarliestExpire
					usage.BucketsKnown = true
				}
				// setting_info 带 daily_point_claim（每日积分手动领取状态）：顺手写进账号对象，
				// 面板行上的「积分已领 / 可领积分」标签与每日积分状态就靠它——不额外发请求。
				if a != nil {
					if cl := DailyPointClaimOf(data); cl.Enabled || cl.Status != "" {
						a.SetClaimState(cl.Status == "claimed", cl.Status == "claimable")
					}
				}
				cache(usage)
				return usage, nil
			}
		} else {
			var ue *Error
			if errors.As(serr, &ue) && ue.Status == http.StatusForbidden {
				c.quotaMu.Lock()
				c.settingBlockedUntil = time.Now().Add(10 * time.Minute)
				c.quotaMu.Unlock()
			}
		}
	}
	if hasCache {
		return cached, nil
	}
	return EntUsage{}, &Error{Kind: ErrClient, Status: http.StatusForbidden,
		Msg: "余额接口受限（v1 balance 与 setting_info 均不可用）"}
}

// UserEntUsage 是老接口形状（remain,total,expire）。
func (c *Client) UserEntUsage(a *auth.Auth) (remain, total, expire int64, err error) {
	u, err := c.UserEntUsageDetail(a)
	return u.Remain, u.Total, u.Expire, err
}

// BalancePackages 返回面板额度页需要的钱包明细。
//
// 上游没有「资源包」概念，构成页口径 = balance 的四个来源分类（每日/每月会员/
// 奖励/充值），每桶 remain=size（余额本身没有"面额"概念，两者一致就是诚实口径）。
// 「可用积分」不单独成包——它就是四桶之和，再进列表会把构成条撑爆、和桶重复计数。
// 每日桶的到期取自 bills 里**最近未过期**的 daily_grant 批次（上游现在批次是发放
// 后 7 天滚动过期，不是午夜清零）；流水取不到就不猜，expire 留空。
// 全 0 的桶不输出：否则前端把每个空桶归进「已用完（面额合计 0）」，纯噪音。
func (c *Client) BalancePackages(a *auth.Auth) ([]CreditPackage, EntUsage, error) {
	usage, err := c.UserEntUsageDetail(a)
	if err != nil {
		return nil, EntUsage{}, err
	}
	dailyExpire := c.dailyBatchExpiry(a)
	wallet := []struct {
		name   string
		value  int64
		expire int64
	}{
		{"每日积分", usage.Daily, dailyExpire},
		{"每月会员积分", usage.Monthly, 0},
		{"奖励积分", usage.Reward, 0},
		{"充值积分", usage.Topup, 0},
	}
	packs := make([]CreditPackage, 0, len(wallet))
	for _, w := range wallet {
		if w.value <= 0 {
			continue
		}
		packs = append(packs, CreditPackage{
			Name: w.name, Unit: UnitCredit, Remain: w.value, Size: w.value, Expire: w.expire,
		})
	}
	a.SetCredit(usage.Remain)
	return packs, usage, nil
}

// dailyBatchExpiry 查 bills，取每日发放批次里最早的**未过期**到期时刻（unix 秒）。
// 失败静默返回 0（构成页照常显示余额，只是到期分布缺这一列——不拿流水故障拖累额度页）。
func (c *Client) dailyBatchExpiry(a *auth.Auth) int64 {
	if c.billsBlocked() {
		return 0
	}
	resp, err := c.doJSON(http.MethodGet,
		c.pointsBase()+PointsBillsPath+"?"+PointsBillsQuery, nil, c.authHeader(a))
	if err != nil {
		c.noteBillsError(err)
		return 0
	}
	data, err := payloadOf(resp, "积分流水")
	if err != nil {
		c.noteBillsError(err)
		return 0
	}
	now := time.Now()
	var earliest int64
	items, _ := data["items"].([]any)
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item == nil || text(item, "biz_type") != "daily_grant" {
			continue
		}
		exp := parseRFC3339(text(item, "expire_at"))
		if exp <= 0 || time.Unix(exp, 0).Before(now) {
			continue
		}
		if earliest == 0 || exp < earliest {
			earliest = exp
		}
	}
	return earliest
}

// UserEntUsageDetailWithExpiry 在余额之外补上「最早会作废的那批积分」的到期时刻（unix 秒）。
//
// 面板上「到期」这一列与「积分到期提醒」卡片吃的就是它。为什么要专门算：
// 上游的 /points/v1/balance **完全不返回到期时间**（只有 available/daily/monthly/
// reward/topup 这些余额桶），所以模型里的 EntUsage.Expire 永远是 0，那两处 UI 就一直是空的。
// 真正带到期语义的只有积分流水：每笔 daily_grant 都有自己的 expire_at，上游按「失效时刻
// 先后」扣减（FEFO），所以「最近会作废的那批」= 所有未过期批次里最早的那个 expire_at。
//
// 实测口径（2026-10-21，账号 1000002）：早期批次是当天 23:59:59 过期，10 月下旬起改成
// 发放后 6~7 天滚动过期（10-21 发 → 10-27 23:59:59），所以这一列的天数会明显大于「今天」。
func (c *Client) UserEntUsageDetailWithExpiry(a *auth.Auth) (EntUsage, error) {
	usage, err := c.UserEntUsageDetail(a)
	if err != nil {
		return usage, err
	}
	// 只有这里补到期：UserEntUsageDetail 保持「一次余额请求」的廉价口径，
	// 签到前的紧迫度探询、面板刷新等调用点自己决定要不要多花一次流水请求。
	expire, points := c.earliestBatchExpiry(a)
	// v1 流水 403 时这里恒 0：**不能覆盖** UserEntUsageDetail 已经用 v2 流水
	// （QuotaBuckets）算好的到期时刻，否则「到期」列又被抹空。
	if expire > 0 {
		usage.Expire, usage.ExpirePoints = expire, points
	}
	return usage, nil
}

// earliestBatchExpiry 返回「最早过期的那批每日积分」的到期时刻与它的积分额。
//
// 只报时刻是不够的：账号余额里往往混着不会过期的奖励/充值积分，面板若拿可用总额去算
// 「哪天会作废多少」，会得出「6490 分 5 天后全没」这种吓人的假数（实际只有每日批次那
// 几百分会作废）。所以按 expire_at 分组，取最早那组的积分合计。
func (c *Client) earliestBatchExpiry(a *auth.Auth) (expire, points int64) {
	if c.billsBlocked() {
		return 0, 0
	}
	resp, err := c.doJSON(http.MethodGet,
		c.pointsBase()+PointsBillsPath+"?"+PointsBillsQuery, nil, c.authHeader(a))
	if err != nil {
		c.noteBillsError(err)
		return 0, 0
	}
	data, err := payloadOf(resp, "积分流水")
	if err != nil {
		c.noteBillsError(err)
		return 0, 0
	}
	now := time.Now()
	byExpire := map[int64]int64{}
	items, _ := data["items"].([]any)
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item == nil || text(item, "biz_type") != "daily_grant" {
			continue
		}
		exp := parseRFC3339(text(item, "expire_at"))
		if exp <= 0 || time.Unix(exp, 0).Before(now) {
			continue
		}
		pts := mustInt(item["points"])
		if pts <= 0 {
			continue
		}
		byExpire[exp] += pts
	}
	for exp, pts := range byExpire {
		if expire == 0 || exp < expire {
			expire, points = exp, pts
		}
	}
	return expire, points
}

// parseRFC3339 把上游时间戳（2006-01-02T15:04:05+08:00）转 unix 秒；解析不了返回 0。
func parseRFC3339(s string) int64 {
	if s == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return 0
	}
	return t.Unix()
}

// CreditPackages 是 BalancePackages 的老签名（credits, total, expire）。
func (c *Client) CreditPackages(a *auth.Auth) ([]CreditPackage, int64, int64, error) {
	packs, usage, err := c.BalancePackages(a)
	return packs, usage.Remain, usage.Expire, err
}

// 每日积分按服务端 00:00（东八区）自动发放、午夜自动清零：bills 流水里
// 有当天的 daily_grant 即为「今日已到账」。不存在可触发的签到开关，面板的
// 「签到」只是登录领取检查 + 以流水为准的状态确认。
var shanghaiTZ = func() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}()

// UserCreatedAt 取账号注册时间（东八区语义由调用方解释）。
//
// 只用来区分「上游今天还没发每日积分」和「签到了但没落账」：小浣熊的每日积分发放是
// 服务端 00:00 的定时任务，当天新注册的号要等次日首批，此前 bills 里根本没有
// daily_grant——那不是签到失败，是还没到发放时点。
func (c *Client) UserCreatedAt(a *auth.Auth) (time.Time, bool) {
	if a == nil || a.JWT() == "" {
		return time.Time{}, false
	}
	resp, err := c.doJSON(http.MethodGet, c.authBase()+UserInfoPath, nil,
		map[string]string{"Accept": "application/json", "Authorization": "Bearer " + a.JWT()})
	if err != nil {
		return time.Time{}, false
	}
	data, err := payloadOf(resp, "用户资料")
	if err != nil {
		return time.Time{}, false
	}
	raw := text(data, "created_at", "register_time", "createdAt")
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
		if t, perr := time.Parse(layout, raw); perr == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// RecentBills 拉最近若干条积分流水（含消费行），用于把「每次请求到底扣了多少分」
// 对回面板记录：消费行的 event_name 会带上我们出站时的 X-RACCOON-Title
// （「桌面端 LLM 对话消耗」或「任务消耗 · <title>」），points 是负值。
func (c *Client) RecentBills(a *auth.Auth, limit int) ([]BillRow, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	// v1 /bills 对 Bearer 令牌 403（2026-11-19 实测），现行端点是 v2（cursor 分页；
	// 这里只要最近一页，不需要 cursor）。
	query := fmt.Sprintf("paging.limit=%d&type=all", limit)
	resp, err := c.doJSON(http.MethodGet, c.pointsV2Base()+PointsBillsV2Path+"?"+query, nil, c.authHeader(a))
	if err != nil {
		return nil, err
	}
	data, err := payloadOf(resp, "积分流水")
	if err != nil {
		return nil, err
	}
	items, _ := data["items"].([]any)
	out := make([]BillRow, 0, len(items))
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		row := BillRow{
			BillID:    text(item, "bill_id"),
			BizID:     text(item, "biz_id"),
			BizType:   text(item, "biz_type"),
			EventName: text(item, "event_name"),
			Points:    mustInt(item["points"]),
			CreatedAt: text(item, "created_at"),
		}
		out = append(out, row)
	}
	return out, nil
}

// BillRow 一条积分流水（只保留对账要用的字段）。
type BillRow struct {
	BillID    string `json:"bill_id"`
	BizID     string `json:"biz_id"`
	BizType   string `json:"biz_type"`
	EventName string `json:"event_name"`
	Points    int64  `json:"points"` // 消费为负，发放为正
	CreatedAt string `json:"created_at"`
	// ExpireAt 每日批次自带的到期时刻（RFC3339，v2 income 实锤）；永久积分没有。
	ExpireAt string `json:"expire_at,omitempty"`
}

// PointsBreakdown 是「每日积分 / 永久积分 / 是否已领」的细分快照。
//
// 数据来源（均为实测可用接口）：
//   - setting_info：available_points（总额）+ daily_point_claim.status（今日是否已领）
//   - points/v2/bills（type=income）：每笔发放带 biz_type 与 expire_at。
//     每日批次 daily_grant 有 expire_at（领取后 7 天有效）；永久积分（reward_grant 等）
//     无 expire_at。据此可精确算出「当前有效的每日积分余额」与「永久积分余额」，
//     不再依赖已被限流（403）的 v1 /balance 分类桶。
type PointsBreakdown struct {
	Available    int64 `json:"available"`    // 账面可用总额（setting_info.available_points）
	ClaimedToday bool  `json:"claimed_today"` // 今日每日积分已领
	Claimable    bool  `json:"claimable"`    // 今日仍可领（claimable）
	DailyPoints  int64 `json:"daily_points"`  // 未过期的每日积分余额
	Permanent    int64 `json:"permanent_points"` // 不会过期的积分余额
	DailyExpireAt int64 `json:"daily_expire_at,omitempty"` // 最早到期的每日积分时刻（Unix 毫秒）
	DailyKnown   bool  `json:"daily_known"`   // DailyPoints 是否来自真实流水
	ClaimKnown   bool  `json:"claim_known"`   // ClaimedToday/Claimable 是否可信（setting_info 成功）
	Err          error `json:"-"`
}

// UserPointsBreakdown 查询账号的积分细分：总额、今日领取状态、每日/永久余额。
//
// 即使 bills 查询失败也会返回 available_points + claim 状态（这两个来自稳定的
// setting_info），并把错误放进 Err 供调用方判断 DailyPoints 是否可信。
func (c *Client) UserPointsBreakdown(a *auth.Auth) PointsBreakdown {
	out := PointsBreakdown{}
	if data, err := c.OfficeSettingInfo(a); err == nil {
		out.Available = nonNeg(mustInt(data["available_points"]))
		claim := DailyPointClaimOf(data)
		out.ClaimedToday = claim.Status == "claimed"
		out.Claimable = claim.Claimable()
		out.ClaimKnown = true
	} else {
		out.Err = err
	}

	bills, berr := c.IncomeBills(a, 2)
	if berr != nil {
		if out.Err == nil {
			out.Err = berr
		}
		return out
	}
	now := time.Now()
	today := now.In(shanghaiTZ).Format("2006-01-02")
	for _, b := range bills {
		// 今日是否已领：bills 里今天的 daily_grant 存在即已领。
		// 这条判定不依赖 setting_info（它对 Bearer 令牌常 403），bills 只要可用就准。
		if b.BizType == "daily_grant" {
			if at, ok := parseBillTime(b.CreatedAt); ok &&
				at.In(shanghaiTZ).Format("2006-01-02") == today {
				out.ClaimedToday = true
				out.ClaimKnown = true
			}
		}
		pts := nonNeg(b.Points)
		if pts == 0 {
			continue
		}
		if b.ExpireAt != "" {
			// 带到期的发放（每日批次）：只累计未过期的部分。
			if t, ok := parseBillTime(b.ExpireAt); ok && t.After(now) {
				out.DailyPoints += pts
				if out.DailyExpireAt == 0 || t.UnixMilli() < out.DailyExpireAt {
					out.DailyExpireAt = t.UnixMilli()
				}
			}
			continue
		}
		// 无到期的发放（奖励/充值等）：永久积分。
		out.Permanent += pts
	}
	out.DailyKnown = true
	return out
}

// CheckinState 是一次签到状态查询的结果。
type CheckinState struct {
	CheckedIn    bool      // 今天（东八区）是否已有 daily_grant 入账
	Credits      int64     // 可用积分（CreditsKnown=false 时无意义）
	CreditsKnown bool      // 余额快照是否拿到了
	Enable       bool      // 上游是否允许该账号使用积分
	EverGranted  bool      // 历史上有没有过 daily_grant
	LastGrant    time.Time // 最近一次 daily_grant 的时间（零值 = 没有）
	// TodayPoints 今天已入账的每日积分合计（0 = 今天没有 daily_grant）。
	TodayPoints int64
	// TodayGrantAt 今天这笔每日积分在上游的入账时刻（created_at，零值 = 未知）。
	// 用来判断「是不是本次调用刚触发的」：签到面板据此回报 +300 而不是「已签」。
	TodayGrantAt time.Time
	// GrantErr 非 nil 表示流水查询失败（接口/权限问题）：此时 CheckedIn 不可信，
	// 调用方不能据此判「签到失败」，更不能记签到冷却。
	GrantErr error

	// 以下来自 PointsBreakdown（bills 流水 + setting_info），用于面板展示
	// 每日积分 / 永久积分 / 领取状态。DailyKnown=false 时 DailyPoints/Permanent 不可信。
	ClaimedToday    bool  `json:"claimed_today,omitempty"`
	Claimable       bool  `json:"claimable,omitempty"`
	DailyPoints     int64 `json:"daily_points,omitempty"`   // 未过期的每日积分余额
	PermanentPoints int64 `json:"permanent_points,omitempty"` // 不会过期的积分余额
	DailyExpireAt   int64 `json:"daily_expire_at,omitempty"` // 最早到期时刻（Unix 毫秒）
	PointsKnown     bool  `json:"points_known,omitempty"`
	ClaimKnown      bool  `json:"claim_known,omitempty"`
}

// CheckinStatus 查「今日每日发放是否已到账」：口径是 v2 流水里今天有没有 daily_grant。
//
// 流水查不到时**不再**退回 `usage.Daily > 0`：daily 是「今日剩余额度」，花完就是 0，
// 拿它当「今天已发放」会把正常号误判成未签到。2026-11-19 实测 v1 bills 全线 403，
// 回退逻辑导致 13/15 个号每轮签到失败并反复记冷却——那是「动不动冷却」的主要来源。
//
// 余额查询失败**不阻断签到**：v1 /points/v1/balance 从 2026-11-19 下午起对 Bearer
// 令牌返回 403（与 v1 bills 同一批次收紧），而余额只是展示字段。签到判定只看 v2 流水，
// 余额拿不到就标记 CreditsKnown=false，交给调用方沿用池里的旧快照。
func (c *Client) CheckinStatus(a *auth.Auth) (CheckinState, error) {
	st := CheckinState{Enable: true}
	if usage, uerr := c.UserEntUsageDetail(a); uerr == nil {
		st.Credits, st.CreditsKnown = usage.Remain, true
	}
	today, ever, last, todayPoints, todayAt, berr := c.DailyGrant(a)
	if berr != nil {
		st.GrantErr = berr
		return st, nil
	}
	st.EverGranted, st.LastGrant, st.CheckedIn = ever, last, today
	st.TodayPoints, st.TodayGrantAt = todayPoints, todayAt
	if today {
		a.MarkCheckedIn()
	}

	// 顺带查积分细分（bills 流水算每日/永久余额，setting_info 给领取状态）。
	// 失败不阻断签到：账单查询失败时这些字段保持零值、PointsKnown=false，
	// 面板显示「—」，与旧行为一致。
	pb := c.UserPointsBreakdown(a)
	st.ClaimedToday = pb.ClaimedToday
	st.Claimable = pb.Claimable
	st.DailyPoints = pb.DailyPoints
	st.PermanentPoints = pb.Permanent
	st.DailyExpireAt = pb.DailyExpireAt
	st.PointsKnown = pb.DailyKnown
	st.ClaimKnown = pb.ClaimKnown

	// 顺带更新账号对象上的细分快照（调用方在确认后 SaveAtomic 落盘）。
	if a != nil && pb.DailyKnown {
		a.DailyPoints = pb.DailyPoints
		a.PermanentPoints = pb.Permanent
		a.DailyExpireAt = pb.DailyExpireAt
		if pb.ClaimKnown {
			a.ClaimedToday = pb.ClaimedToday
			a.Claimable = pb.Claimable
		}
		a.ClaimKnown = pb.ClaimKnown
		a.PointsAt = time.Now().Format(time.RFC3339)
	}
	return st, nil
}

// DailyGrant 读 v2 发放流水：今天（东八区）是否已有 daily_grant、历史上有没有过、
// 最近一次是何时。
//
// 后两者给「上游压根不给这个号发每日积分」与「曾经发过、后来停发」两种情况用：
// 实测 2026-11-19，多个号最后一次 daily_grant 停在 11-12，之后每天都是 0；老逻辑
// 只要有历史就判「签到复核未通过」，于是每轮都失败 + 冷却。看到最近发放时间，
// 调度器就能把「停发」如实报成 skipped，而不是谎报失败。
func (c *Client) DailyGrant(a *auth.Auth) (today, ever bool, last time.Time, points int64, todayAt time.Time, err error) {
	items, err := c.IncomeBills(a, 2)
	if err != nil {
		return false, false, time.Time{}, 0, time.Time{}, err
	}
	day := time.Now().In(shanghaiTZ).Format("2006-01-02")
	for _, item := range items {
		if item.BizType != "daily_grant" {
			continue
		}
		ever = true
		at, ok := parseBillTime(item.CreatedAt)
		if !ok {
			if len(item.CreatedAt) >= 10 && item.CreatedAt[:10] == day {
				today = true
			}
			continue
		}
		if at.In(shanghaiTZ).Format("2006-01-02") == day {
			today = true
			points += item.Points
			if created, ok := parseBillTime(item.CreatedAt); ok && created.After(todayAt) {
				todayAt = created
			}
		}
		if at.After(last) {
			last = at
		}
	}
	return today, ever, last, points, todayAt, nil
}

// EarliestDailyExpiry 从 v2 发放流水里找**未过期的每日批次**最早到期时刻（Unix 秒）。
//
// v1 balance/bills 403 时，「到期」列仍要有数：每日批次在 v2 income 里自带 expire_at
// （2026-11-19 实测），永久积分没有。返回 0 = 没有未过期的每日批次。
func (c *Client) EarliestDailyExpiry(a *auth.Auth) (int64, error) {
	items, err := c.IncomeBills(a, 2)
	if err != nil {
		return 0, err
	}
	now := time.Now()
	var earliest int64
	for _, it := range items {
		if it.BizType != "daily_grant" || it.ExpireAt == "" {
			continue
		}
		t, ok := parseBillTime(it.ExpireAt)
		if !ok || !t.After(now) {
			continue
		}
		if earliest == 0 || t.Unix() < earliest {
			earliest = t.Unix()
		}
	}
	return earliest, nil
}

// QuotaBuckets 从 v2 发放流水推算「每日/限时」与「永久」两桶。
//
// 上游按失效先后（FEFO）扣减：先花未过期的 daily_grant，再花不过期的
// reward/topup/invite 等。所以：
//
//	每日剩余 = min(未过期每日发放合计, max(0, available - 永久发放合计))
//	永久剩余 = available - 每日剩余
//
// 不需要 v1 balance（它 403）；income 通常只有几十条，10 页上限足够。
type QuotaBuckets struct {
	Daily          int64 // 未过期 daily_grant 发放合计
	Permanent      int64 // 不过期的 reward/topup/invite 等发放合计
	TodayGrant     int64 // 今天发放的 daily_grant 合计
	EarliestExpire int64 // 最早未过期每日批次的到期时刻（Unix 秒）
}

// QuotaBuckets 拉发放流水并汇总两桶（只读，一次 1-2 个请求）。
func (c *Client) QuotaBuckets(a *auth.Auth) (QuotaBuckets, error) {
	// income 通常只有几十条，2 页（100 条）足够覆盖一个多月；原 10 页 × 100 号 = 上千请求，
	// 是 2026-12-19 网关 403 风控的直接诱因。
	items, err := c.IncomeBills(a, 2)
	if err != nil {
		return QuotaBuckets{}, err
	}
	now := time.Now()
	today := now.In(shanghaiTZ).Format("2006-01-02")
	var b QuotaBuckets
	for _, it := range items {
		if it.Points <= 0 {
			continue
		}
		if it.BizType == "daily_grant" {
			if it.ExpireAt == "" {
				continue
			}
			t, ok := parseBillTime(it.ExpireAt)
			if !ok || !t.After(now) {
				continue
			}
			b.Daily += it.Points
			if b.EarliestExpire == 0 || t.Unix() < b.EarliestExpire {
				b.EarliestExpire = t.Unix()
			}
			if at, ok := parseBillTime(it.CreatedAt); ok &&
				at.In(shanghaiTZ).Format("2006-01-02") == today {
				b.TodayGrant += it.Points
			}
		} else {
			b.Permanent += it.Points
		}
	}
	return b, nil
}

// IncomeBills 拉 v2 发放流水（type=income，cursor 分页），最多 pages 页。
//
// 只取 income 而不是 all：重度使用一天几十条消耗记录，all 要翻很多页才能碰到一条发放；
// income 通常总共只有几十条（每日一条 + 几个礼包），两页足够覆盖一个多月。
func (c *Client) IncomeBills(a *auth.Auth, pages int) ([]BillRow, error) {
	if pages <= 0 {
		pages = 1
	}
	if c.v2BillsBlocked() {
		return nil, &Error{Kind: ErrSoftRate, Status: http.StatusForbidden, Msg: "积分流水接口 403 静默中，稍后再试"}
	}
	out := []BillRow{}
	cursor := ""
	for i := 0; i < pages; i++ {
		q := PointsBillsV2Query
		if cursor != "" {
			q += "&cursor=" + url.QueryEscape(cursor)
		}
		resp, err := c.doJSON(http.MethodGet, c.pointsV2Base()+PointsBillsV2Path+"?"+q, nil, c.authHeader(a))
		if err != nil {
			c.noteV2BillsError(err)
			return nil, err
		}
		data, err := payloadOf(resp, "积分流水")
		if err != nil {
			c.noteV2BillsError(err)
			return nil, err
		}
		items, _ := data["items"].([]any)
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			if item == nil {
				continue
			}
			out = append(out, BillRow{
				BillID:    text(item, "bill_id"),
				BizID:     text(item, "biz_id"),
				BizType:   text(item, "biz_type"),
				EventName: text(item, "event_name"),
				Points:    mustInt(item["points"]),
				// v2 用 created_at；v1（以及部分镜像）用 grant_at，两处都认。
				CreatedAt: text(item, "created_at", "grant_at"),
				ExpireAt:  text(item, "expire_at"),
			})
		}
		more, _ := data["has_more"].(bool)
		if !more {
			break
		}
		cursor = text(data, "next_cursor")
		if cursor == "" {
			break
		}
	}
	return out, nil
}

// parseBillTime 解析流水时间（上游给 RFC3339，带 +08:00 时区）。
func parseBillTime(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// Profile 是 /auth/v1/user_info 里面板要用的身份字段。
type Profile struct {
	UID        string
	Nickname   string
	Phone      string
	NationCode string
	// InvitedBy 注册时绑定的邀请码（registration_attribution.invite_code）。
	// 注册后无法补绑，这里只做事实记录。
	InvitedBy string
}

// FetchProfile 拉一次用户资料（只读、一次请求）。
//
// 授权码 / 浏览器授权入池的号没有 loginid，只有 7 位 uid 和上游随机昵称，
// 面板里认不出是哪个号；手机号只能从这条接口补。
func (c *Client) FetchProfile(a *auth.Auth) (Profile, error) {
	resp, err := c.doJSON(http.MethodGet, c.authBase()+UserInfoPath, nil, c.authHeader(a))
	if err != nil {
		return Profile{}, err
	}
	data, err := payloadOf(resp, "用户资料")
	if err != nil {
		return Profile{}, err
	}
	invited := ""
	if attr, ok := data["registration_attribution"].(map[string]any); ok {
		invited = text(attr, "invite_code")
	}
	return Profile{
		UID:        text(data, "id", "user_id", "uid"),
		Nickname:   text(data, "name", "nickname"),
		Phone:      text(data, "phone"),
		NationCode: text(data, "nation_code"),
		InvitedBy:  invited,
	}, nil
}

// ConfirmAttribution 补绑邀请关系（POST /auth/v1/iam/confirm）。
//
// 官网注册/登录后用它确认归因；实测对**未绑定**的号可以补 invite_code 并回
// {"code":0}。是否真正计入邀请人奖励以上游为准（部分注册来源的号会静默不生效，
// 返回 success 但邀请人计数不变）。
func (c *Client) ConfirmAttribution(a *auth.Auth, inviteCode string) error {
	body := map[string]any{
		"utm_source": "friend_invitation_action",
		"registration_attribution": map[string]any{
			"registration_source": "web",
			"utm_source":          "friend_invitation_action",
		},
		"invite_code": inviteCode,
	}
	headers := c.authHeader(a)
	headers["Origin"] = c.originBase()
	headers["Referer"] = c.originBase() + "/events/refer?code=" + inviteCode +
		"&utm_source=friend_invitation_action"
	resp, err := c.doJSON(http.MethodPost, c.authBase()+"/iam/confirm", body, headers)
	if err != nil {
		return err
	}
	_, err = payloadOf(resp, "邀请关系确认")
	return err
}

// ClaimDesktopGrant 领桌面端礼包（一次性新手福利之一，与每日 300 分无关）。
//
// 与 CheckinClaim 是同一条端点：上游对「还没领的桌面端礼包」和「手动登录领取」
// 共用 login/points/grant，granted 说的是本次到底发出去了什么（实测首次回
// granted=true + popup.source=desktop_login，此后恒 false）。所以调用方只需
// 关心 granted，不必区分是礼包还是每日兜底。
func (c *Client) ClaimDesktopGrant(a *auth.Auth) (bool, error) {
	resp, err := c.doJSON(http.MethodPost, c.desktopBase()+PointsGrantPath, map[string]any{}, c.authHeader(a))
	if err != nil {
		return false, err
	}
	data, err := payloadOf(resp, "桌面端登录领取")
	if err != nil {
		return false, err
	}
	granted, _ := data["granted"].(bool)
	return granted, nil
}

// CheckinClaim 走登录领取接口（上游幂等：今日已发放则 granted=false）。
// 只有 granted=true 才记本地签到台账——发放本体是服务端 00:00 做的，这里只是兜住
// 登录弹窗式的手动领取路径。
//
// 返回 granted：这条端点同时也是**桌面端一次性礼包**的领取入口，调用方要能如实回报
// "这一笔到底发出去了什么"（否则面板上只会看到移动端那笔，像是少领了）。
func (c *Client) CheckinClaim(a *auth.Auth) (bool, error) {
	granted, err := c.ClaimDesktopGrant(a)
	if err != nil {
		return false, err
	}
	if granted {
		a.MarkCheckedIn()
	}
	return granted, nil
}

// ClaimMobileGrant 领手机端首登奖励（一次性新手福利的另一笔，与桌面端额度独立）。
//
// 端点与桌面端同名不同域（/api/web/mobile/v1），身份头换成官方安卓 App 那两个；
// token 与桌面端是同一把 Bearer——JWT claims 里没有平台字段（实测确认）。
//
// granted=false 表示该号在手机端已领过：同样是「已结算」，调用方不必再问。
func (c *Client) ClaimMobileGrant(a *auth.Auth) (bool, error) {
	h := c.authHeader(a)
	// APK 逆向：平台值是 Capacitor getPlatform() 加 app- 前缀，版本头带 v。
	h["x-client-platform"] = "app-android"
	h["x-client-version"] = "v1.0.3"
	resp, err := c.doJSON(http.MethodPost, c.originBase()+"/api/web/mobile/v1"+MobileGrantPath, map[string]any{}, h)
	if err != nil {
		return false, err
	}
	data, err := payloadOf(resp, "手机端首登奖励")
	if err != nil {
		return false, err
	}
	granted, _ := data["granted"].(bool)
	return granted, nil
}

// PrepareAccount 把面板粘贴的内容变成账号：授权回调链接换票，或直接是凭证 JSON。
//
// payload 来自面板的导入端点：
//
//	{"access_token":"…","refresh_token":"…"}
//	{"callback":"office-raccoon://auth/callback?code=…&state=…"}
func (c *Client) PrepareAccount(_ context.Context, payload map[string]any, deviceID string) (*auth.Auth, error) {
	if raw, ok := payload["callback"].(string); ok && strings.TrimSpace(raw) != "" {
		code, _, valid := ParseCallbackCode(raw)
		if !valid {
			return nil, &Error{Kind: ErrClient, Status: 400, Msg: "回调链接不合法，应形如 office-raccoon://auth/callback?code=…&state=…"}
		}
		return c.exchangeCode(code)
	}
	if code, ok := payload["code"].(string); ok && strings.TrimSpace(code) != "" {
		return c.exchangeCode(strings.TrimSpace(code))
	}
	access := text(payload, "access_token", "accessToken", "token")
	refresh := text(payload, "refresh_token", "refreshToken")
	if access == "" && refresh == "" {
		return nil, &Error{Kind: ErrClient, Status: 400,
			Msg: "无法识别的内容：请粘贴小浣熊账号 JSON（access_token / refresh_token），或 office-raccoon:// 授权回调链接"}
	}
	account := &auth.Auth{Data: auth.Data{
		AccessToken:  stripBearerToken(access),
		RefreshToken: stripBearerToken(refresh),
		UID:          text(payload, "uid", "user_id", "userId"),
		Nickname:     text(payload, "nickname", "name"),
		ExpiresAt:    millisOf(payload["expires_at"]),
	}}
	if account.AccessToken == "" {
		// 只给了 refresh_token：先换一次票，顺带验证它还能用。
		probe := &auth.Auth{Data: auth.Data{UID: account.UID, RefreshToken: account.RefreshToken}}
		if err := c.RefreshToken(probe); err != nil {
			return nil, err
		}
		account.AccessToken, account.ExpiresAt = probe.JWT(), probe.ExpiresAtValue()
	}
	if account.ExpiresAt == 0 {
		account.ExpiresAt = auth.JWTExpiry(account.AccessToken)
	}
	if uid, nick, _, err := c.GetUserInfo(account); err == nil {
		if uid != "" {
			account.UID = uid
		}
		if account.Nickname == "" {
			account.Nickname = nick
		}
	}
	if account.Nickname == "" {
		account.Nickname = account.UID
	}
	if err := account.CompleteIdentity(deviceID); err != nil {
		return nil, &Error{Kind: ErrClient, Status: 400, Msg: err.Error()}
	}
	return account, nil
}

// exchangeCode 用一次性授权码换凭证。
func (c *Client) exchangeCode(code string) (*auth.Auth, error) {
	resp, err := c.doJSON(http.MethodPost, c.authBase()+LoginCodePath,
		map[string]string{"authorization_code": code}, c.clientIDHeaders())
	if err != nil {
		return nil, err
	}
	if code, ok := businessCodeOf(resp.Body); ok && code == CodeExpired {
		return nil, ErrCodeExpired
	}
	data, err := payloadOf(resp, "授权码换票")
	if err != nil {
		return nil, err
	}
	access := text(data, "access_token", "accessToken")
	refresh := text(data, "refresh_token", "refreshToken")
	if access == "" || refresh == "" {
		return nil, &Error{Kind: ErrServer, Status: 502, Msg: "小浣熊未返回完整凭证（access_token/refresh_token）"}
	}
	account := &auth.Auth{Data: auth.Data{
		AccessToken:  stripBearerToken(access),
		RefreshToken: stripBearerToken(refresh),
		Nickname:     text(data, "office_org_name", "office_identity"),
		ExpiresAt:    auth.JWTExpiry(access),
	}}
	// 授权码换票的响应里带 user_id，但那是**平台 id**（pu-…，iam 域的），不是 office 域的
	// 用户 id——同一个人在 token 导入路径里存的是 1000002/1000003 这种 office id，两条路
	// 用不同 id 会让同一个号在池子里出现两行。所以这里以 user_info 的 id 为准，
	// 换票响应里的 user_id 只当兜底。
	account.UID = orDefault(text(data, "user_id", "uid", "userId"), auth.JWTUserID(access))
	if uid, nick, _, err := c.GetUserInfo(account); err == nil {
		if uid != "" {
			account.UID = uid
		}
		if nick != "" {
			account.Nickname = nick
		}
	}
	if account.UID == "" {
		return nil, &Error{Kind: ErrServer, Status: 502, Msg: "小浣熊授权码换票未返回用户标识"}
	}
	if account.Nickname == "" {
		account.Nickname = account.UID
	}
	return account, nil
}

// DeviceLogin 是浏览器授权会话（不需要官方客户端，也不需要人工粘贴）。
//
// 官方网页授权页（抓包 [51] 起）本来就支持给「非官方桌面客户端」投递授权码：
//
//	/code/authorize?login_source=desktop&appname=…&state=<64 hex>
//	                &redirect=http://127.0.0.1:<port>/auth/callback
//	                &desktop_callback=loopback
//
// 页面（抓包 [68] 的 authorize chunk）校验：redirect 必须匹配
// ^http://127\.0\.0\.1:[1-9][0-9]{3,4}/auth/callback$、state 必须 64 位小写 hex、
// 且必须带 desktop_callback=loopback，否则退回默认的 office-raccoon:// 跳转。
// 同一处还认 vscode://sensetime.raccoon——这条通道是给 IDE/第三方客户端用的公开扩展点，
// 我们复用它，而不是去逆向客户端二进制。
//
// 于是流程是：面板给出授权页 URL → 用户在自己浏览器登录（图形验证码由页面自己做）
// → 页面把 code 打到我们自己的 /auth/callback → 面板 exchangeCode 换票入池。
type DeviceLogin struct {
	client  *Client
	realm   string
	deviceID string
	state   string
	url     string

	mu    sync.Mutex
	code  string // 回调已经送到的授权码（单次使用）
	spent bool   // 码已经换过票（成功即置位）：重复提交按幂等回报，不再把码装回
}

// ErrLoopbackUnsupported 说明当前监听端口不能用于环回回调。
var ErrLoopbackUnsupported = errors.New(
	"环回回调要求面板监听在 127.0.0.1 的 1024-65535 端口；请改用「导入账号」粘贴授权回调链接或账号 JSON")

// NewDeviceLogin 建一次浏览器授权会话，callbackBase 形如 http://127.0.0.1:17867。
func NewDeviceLogin(client *Client, realm, deviceID, callbackBase string) (*DeviceLogin, error) {
	if client == nil {
		return nil, ErrLoopbackUnsupported
	}
	state, err := randState()
	if err != nil {
		return nil, err
	}
	callback := strings.TrimRight(callbackBase, "/") + "/auth/callback"
	// 与网页端同一条正则：只认 127.0.0.1 + 1024~65535 端口。写在前端能挡住的就不让上游拒。
	if !loopbackCallbackPattern.MatchString(callback) {
		return nil, ErrLoopbackUnsupported
	}
	query := url.Values{}
	query.Set("login_source", "desktop")
	query.Set("appname", "办公小浣熊客户端")
	query.Set("state", state)
	query.Set("redirect", callback)
	query.Set("desktop_callback", "loopback")
	return &DeviceLogin{
		client:  client,
		realm:   realm,
		deviceID: deviceID,
		state:   state,
		url:     client.originBase() + "/code/authorize?" + query.Encode(),
	}, nil
}

// loopbackCallbackPattern 抄自官方 authorize 页：端口必须 1024-65535（四位以上且不以 0 开头）。
var loopbackCallbackPattern = regexp.MustCompile(`^http://127\.0\.0\.1:[1-9][0-9]{3,4}/auth/callback$`)

// randState 生成 32 字节随机数的 hex（64 位小写），与网页端 state 校验同形。
func randState() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// State 既是面板轮询用的会话 id，也是回调要核对的 state。
func (d *DeviceLogin) State() string { return d.state }

// Realm 返回地区。
func (d *DeviceLogin) Realm() string { return d.realm }

// AuthURL 返回授权页地址，面板展示 + 一键打开。
func (d *DeviceLogin) AuthURL() string { return d.url }

// AcceptCallback 收下浏览器送回的授权码（state 必须与本会话一致）。
//
// **同一个 code 重复提交是幂等的**（返回 nil）：面板上「提交回调链接」被点两次、
// 或浏览器自动回调与手工粘贴同时到达，都是正常操作，不该报错——报错会让人以为
// 链接失效，然后反复重开登录。只有「已收下一个 code，又来一个不同的」才拒绝。
func (d *DeviceLogin) AcceptCallback(state, code string) error {
	if subtle.ConstantTimeCompare([]byte(state), []byte(d.state)) != 1 {
		return errors.New("state 不匹配：这条回调不属于当前登录会话")
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return errors.New("回调里没有 code")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.spent {
		// 这个会话的码已经换过票了（可能正在落盘）：重复提交照样算"收下了"，
		// 但不能再把码装回去 —— 那是已经花掉的一次性码，装回去只会换票失败。
		return nil
	}
	if d.code == code {
		return nil // 重复提交同一条链接：收下了，不重复换票
	}
	if d.code != "" {
		return errors.New("这个登录会话已经收过另一个授权码了，请回面板重新发起登录")
	}
	d.code = code
	return nil
}

// Pending 会话手上是否已经有一个还没换票的授权码（面板据此回报「重复提交」）。
func (d *DeviceLogin) Pending() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	// spent 也算"手上已经有过码"：换票成功到会话被删之间有个窗口（含落盘），
	// 这期间重复提交要如实回报 duplicate，而不是装作第一次。
	return d.code != "" || d.spent
}

// Poll 还没收到回调 → (nil,false,nil)；收到了 → 换票并返回凭证。
//
// 授权码一次性，所以取走即清；但**只在得到确定结论时清**：
//   - 换票成功 → 清
//   - 上游说授权码失效（ErrCodeExpired）→ 清（这个码已经废了，留着只会每轮白打一次）
//   - 网络层/5xx 等可重试失败 → **保留**，下一轮再试
//
// 早先的实现在换票之前就把 code 清掉了：一次超时就能让会话永远拿不到票，
// 前端一直转圈、用户重复提交，最后看到的是「链接失效」。
func (d *DeviceLogin) Poll(context.Context) (*auth.Auth, bool, error) {
	d.mu.Lock()
	code := d.code
	d.mu.Unlock()
	if code == "" {
		return nil, false, nil
	}
	creds, err := d.client.exchangeCode(code)
	if err != nil {
		if errors.Is(err, ErrCodeExpired) {
			d.mu.Lock()
			if d.code == code {
				d.code = ""
			}
			d.mu.Unlock()
		}
		return nil, false, err
	}
	d.mu.Lock()
	if d.code == code {
		d.code = ""
	}
	d.spent = true // 码已换过票：之后任何重复提交都按幂等处理
	d.mu.Unlock()
	if creds != nil && d.deviceID != "" {
		if err := creds.CompleteIdentity(d.deviceID); err != nil {
			return nil, false, err
		}
	}
	return creds, true, nil
}

// ParseCallbackCode 从 office-raccoon://auth/callback?code=..&state=.. 取 code/state。
// 只认该 scheme+host+path，避免别的链接被当成回调。
func ParseCallbackCode(raw string) (code, state string, ok bool) {
	raw = strings.TrimSpace(raw)
	if i := strings.IndexAny(raw, "\r\n"); i >= 0 {
		raw = raw[:i]
	}
	// 裸授权码（ac_…）直接认：用户在浏览器里可能只截到 code。
	if strings.HasPrefix(raw, "ac_") && !strings.Contains(raw, "://") && !strings.Contains(raw, "?") {
		return raw, "", true
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", "", false
	}
	query := parsed.Query()
	switch {
	case strings.EqualFold(parsed.Scheme, "office-raccoon"):
		// 官方客户端回调：office-raccoon://auth/callback?code=…&state=…
		if parsed.Host != "auth" || parsed.Path != "/callback" {
			return "", "", false
		}
	case parsed.Scheme == "http" || parsed.Scheme == "https":
		// 我们的环回回调：http://127.0.0.1:<port>/auth/callback?code=…&state=…
		// 面板部署在服务器/局域网时，浏览器打不开这个本机地址，但地址栏里的链接是完整可用的——
		// 用户把它整条粘过来即可（host 不再限定 127.0.0.1：反正是我们自己的路径形状）。
		if parsed.Path != "/auth/callback" {
			return "", "", false
		}
	default:
		return "", "", false
	}
	code = query.Get("code")
	if code == "" {
		// 有的形态把授权码放 authorization_code（网页版口径）。
		code = query.Get("authorization_code")
	}
	return code, query.Get("state"), code != ""
}

// AuthorizeURL 构造网页授权页（面板展示给人手动打开用）。
func (c *Client) AuthorizeURL(appName string) string {
	if appName == "" {
		appName = "办公小浣熊客户端"
	}
	query := url.Values{}
	query.Set("login_source", "desktop")
	query.Set("client", "desktop")
	query.Set("app_name", appName)
	return c.originBase() + "/code/authorize?" + query.Encode()
}

func (c *Client) authHeader(a *auth.Auth) map[string]string {
	h := c.clientIDHeaders()
	if a == nil {
		h["Accept"] = "application/json"
		return h
	}
	h["Accept"] = "application/json"
	h["Authorization"] = "Bearer " + a.JWT()
	return h
}

// DefaultWebUserAgent 是 web 会话请求使用的浏览器 UA。web 网关对 UA/平台头敏感：
// 桌面客户端 UA 打 setting_info 会被 X-TT-System-Error:3 拒掉。
const DefaultWebUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) " +
	"AppleWebKit/537.36 (KHTML, like Gecko) Chrome/157.0.0.0 Safari/537.36"

// webHeaders 复刻官方网页的请求头（不含 Authorization）。
func (c *Client) webHeaders() map[string]string {
	return map[string]string{
		"Accept":             "application/json",
		"Content-Type":       "application/json",
		"User-Agent":         DefaultWebUserAgent,
		"Origin":             c.originBase(),
		"Referer":            c.originBase() + "/work/home",
		"x-client-platform":  "web",
		"x-raccoon-language": "zh",
	}
}

func (c *Client) webAuthHeader(a *auth.Auth) map[string]string {
	h := c.webHeaders()
	if a != nil {
		h["Authorization"] = "Bearer " + a.JWT()
	}
	return h
}

// clientIDHeaders 复刻 v1.3.1 桌面客户端的识别头：上游网关按客户端渠道做风控。
//
// 对齐要点（相对 v1.1.0）：
//   - name 改为 package.json 的 clientName "raccoon-work"（旧值 @raccoon/office-desktop 已过时）
//   - version 改为裸版本号（1.3.1，不再带 v）
//   - platform 改为按运行主机推导/配置覆盖（desktop-macos/windows/linux），不再写死 windows-x64
//   - 不再发送 x-client-channel（v1.3.1 已移除该头）
//   - 补发 X-Raccoon-Language（客户端全局带，值 zh/en）
// 三项均可被 config.upstream（client_version/client_platform）覆盖。
func (c *Client) clientIDHeaders() map[string]string {
	h := map[string]string{
		"x-client-name":      DefaultClientName,
		// 临时回滚：平台头恢复写死 windows-x64（旧行为）。新版 desktop-* 命名会触发风控。
		"x-client-platform":  "desktop-windows-x64",
		"x-client-version":   c.currentVersion(),
		"x-client-channel":   "official",
		"X-Raccoon-Language": "zh",
	}
	return h
}

func stripBearerToken(v string) string {
	v = strings.TrimSpace(v)
	return strings.TrimSpace(strings.TrimPrefix(v, "Bearer "))
}

// mustInt 读整数字段；缺失/非法返回 -1（与「真的是 0」区分开）。
func mustInt(value any) int64 {
	if value == nil {
		return -1
	}
	if n, ok := asInt64(value); ok {
		return n
	}
	return -1
}

// optInt 与 mustInt 同源，但把「字段有没有给」显式返回：额度桶要据此决定
// 是「真为 0」还是「上游没给」，不能都折叠成 0。
func optInt(value any) (int64, bool) {
	n := mustInt(value)
	return n, n >= 0
}

// nonNeg 把缺失/负数钳成 0：mustInt 的 -1 只能用于判断，不能进入余额汇总。
func nonNeg(n int64) int64 {
	if n < 0 {
		return 0
	}
	return n
}

// businessCodeOf 从响应体里取业务码（没有返回 false）。
func businessCodeOf(body []byte) (int, bool) {
	var envelope map[string]any
	if err := json.Unmarshal(body, &envelope); err != nil {
		return 0, false
	}
	return intOf(envelope["code"])
}

// businessCodeText 取响应体里 code 字段的**文本**形式：有的服务用字符串码
// （iam 域就是 "COMMON_INVALID_ARGUMENT" / "captcha_verify_error" 这种），
// 只按数字码翻译会漏掉它们。
func businessCodeText(body []byte) string {
	var envelope map[string]any
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ""
	}
	return text(envelope, "code")
}

// businessMessageOf 取响应体里的 message/msg（上游原话），没有就空串。
// 与 businessCodeOf 配套：翻成人话时要把上游原文附上，排障不至于只剩一句中文。
func businessMessageOf(body []byte) string {
	var envelope map[string]any
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ""
	}
	return text(envelope, "message", "msg")
}
