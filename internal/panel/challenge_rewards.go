// challenge_rewards.go 「21 天打卡挑战」全池奖励汇总页接口。
//
// 单号的抽奖记录 / 奖励单只能按 uid 查（community/v1 activities/{code}/me/*），
// 以前只能逐个点开账号详情看。这里并发拉全池，聚合成一张「全部奖品」总账：
//   - 奖品维度（按 prize_name 聚合）：出现次数、来源（抽奖 / 阶段奖励）、面值（坚果数）、
//     最近获得时间、获得账号数
//   - 明细维度：谁在什么时候抽到/领到哪个奖，便于搜索、筛选（奖品/账号/来源/类型）
//   - 可兑信息：兑换码、过期时间（虚拟券）；实物：物流单号、是否已填地址
//
// 数据一律来自上游，本层只做聚合展示；缓存 TTL 与概览一致（3 分钟）。
package panel

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// chalRewardLimitPerAccount 每号最多拉多少条记录（台账当前量级单号几条）。
	chalRewardLimitPerAccount = 100
	// chalRewardConc 并发查全池的并发度（与概览一致，社区接口按账号走）。
	chalRewardConc = 4
)

// chalRewardDetail 一行奖励明细（一次抽奖 / 一次阶段奖励领取）。
type chalRewardDetail struct {
	UID            string `json:"uid"`
	Nickname       string `json:"nickname,omitempty"`
	Phone          string `json:"phone,omitempty"`
	PrizeName      string `json:"prize_name"`
	PrizeCode      string `json:"prize_code,omitempty"`
	PrizeType      string `json:"prize_type,omitempty"` // nut / virtual / physical
	Source         string `json:"source"`               // lottery | stage | ""
	SourceLabel    string `json:"source_label,omitempty"`
	Days           int64  `json:"days,omitempty"` // 阶段奖励档位（2026-winter 是 3/7/14/21 天）
	NutAmount      int64  `json:"nut_amount,omitempty"`
	ObtainedAt     string `json:"obtained_at,omitempty"` // ISO8601（北京时间）
	RedeemCode     string `json:"redeem_code,omitempty"`
	RedeemExpireAt string `json:"redeem_expire_at,omitempty"`
	DeliveryStatus int64  `json:"delivery_status,omitempty"`
	LogisticsCo    string `json:"logistics_company,omitempty"`
	LogisticsNo    string `json:"logistics_no,omitempty"`
	AddressFilled  bool   `json:"address_filled,omitempty"`
	OrderID        int64  `json:"order_id,omitempty"`
}

// chalPrizeAgg 按奖品聚合的一行（奖品排行榜）。
type chalPrizeAgg struct {
	PrizeName    string `json:"prize_name"`
	PrizeType    string `json:"prize_type,omitempty"`
	Count        int    `json:"count"`         // 出现次数
	Accounts     int    `json:"accounts"`      // 涉及账号数
	LotteryCount int    `json:"lottery_count"` // 其中抽奖来源次数
	StageCount   int    `json:"stage_count"`   // 其中阶段奖励次数
	NutTotal     int64  `json:"nut_total,omitempty"`
	LastAt       string `json:"last_at,omitempty"`
	SampleCode   string `json:"sample_code,omitempty"`
	ImageURL     string `json:"image_url,omitempty"`
}

// chalRewardSummary 汇总指标（页面顶部 KPI）。
type chalRewardSummary struct {
	Accounts      int    `json:"accounts"`       // 参与统计的账号数
	AccountsWith  int    `json:"accounts_with"`  // 有奖励记录的账号数
	TotalCount    int    `json:"total_count"`    // 明细条数（抽奖记录条数）
	OrderCount    int    `json:"order_count"`    // 奖励单条数
	LotteryCount  int    `json:"lottery_count"`  // 抽奖来源条数
	StageCount    int    `json:"stage_count"`    // 阶段奖励条数
	NutTotal      int64  `json:"nut_total"`      // 坚果合计（记录里的坚果数量）
	VirtualCount  int    `json:"virtual_count"`  // 虚拟券张数
	PhysicalCount int    `json:"physical_count"` // 实物件数
	RedeemLeft    int    `json:"redeem_left"`    // 未过期的虚拟券
	UpdatedAt     string `json:"updated_at"`     // 汇总生成时间（北京时间）
}

// chalRewardOverview 全池奖励汇总响应。
type chalRewardOverview struct {
	OK        bool               `json:"ok"`
	Activity  string             `json:"activity"`
	Today     string             `json:"today"`
	UpdatedAt string             `json:"updated_at"`
	Summary   chalRewardSummary  `json:"summary"`
	Prizes    []chalPrizeAgg     `json:"prizes"`
	Items     []chalRewardDetail `json:"items"`
	Errors    map[string]string  `json:"errors,omitempty"`   // uid -> 整号失败原因（不阻断整页）
	Partials  map[string]string  `json:"partials,omitempty"` // uid -> 部分数据缺失（已兜底）
	CachedAt  time.Time          `json:"cached_at,omitzero"`
}

func chalStr(m map[string]any, k string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[k]; ok && v != nil {
		switch t := v.(type) {
		case string:
			return t
		}
	}
	return ""
}

func chalNum(m map[string]any, k string) int64 {
	v, ok := m[k]
	if !ok || v == nil {
		return 0
	}
	switch t := v.(type) {
	case float64:
		return int64(t)
	case json.Number:
		n, _ := t.Int64()
		if n == 0 {
			f, _ := t.Float64()
			return int64(f)
		}
		return n
	case int64:
		return t
	case int:
		return int64(t)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n
	}
	return 0
}

func chalBool(m map[string]any, k string) bool {
	v, ok := m[k]
	if !ok {
		return false
	}
	b, _ := v.(bool)
	return b
}

// prizeTypeLabel 奖品类型展示文案。上游 prize_type：nut / virtual / physical。
func prizeTypeLabel(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "nut":
		return "坚果"
	case "virtual":
		return "虚拟券"
	case "physical":
		return "实物"
	case "coupon":
		return "优惠券"
	}
	return t
}

// sourceLabel 奖励来源展示文案。source_type：lottery / checkin（阶段奖励）/ ""
func sourceLabel(source, text string) string {
	if text != "" {
		return text
	}
	switch source {
	case "lottery":
		return "抽奖获得"
	case "stage", "checkin", "stage_reward", "checkin_reward":
		return "阶段奖励"
	case "makeup":
		return "补卡"
	case "shop":
		return "商店兑换"
	}
	return source
}

// prizeBaseName 去掉数量后缀的奖品基名：「坚果 ×68」→「坚果」。
func prizeBaseName(name string) string {
	for _, sep := range []string{" ×", " x", " *", "（", "("} {
		if i := strings.Index(name, sep); i > 0 {
			return strings.TrimSpace(name[:i])
		}
	}
	return name
}

// chalRewardOne 单号拉取结果。
type chalRewardOne struct {
	items   []chalRewardDetail
	images  map[string]string // prize_name -> image_url
	err     string            // 整号失败（抽奖记录与奖励单都拿不到）
	partial string            // 部分缺失（如奖励单失败但抽奖记录可用），提示用
}

// chalRewardCollect 逐号并发拉奖励记录并聚合。
func (p *Panel) chalRewardCollect() *chalRewardOverview {
	accounts := p.cfg.Pool.List()
	results := make([]chalRewardOne, len(accounts))
	var wg sync.WaitGroup
	sem := make(chan struct{}, chalRewardConc)
	for i := range accounts {
		st := accounts[i]
		wg.Add(1)
		go func(i int, uid, nick string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			st, _ := p.cfg.Pool.Status(uid)
			results[i] = p.chalRewardOne(uid, nick, st.Phone)
		}(i, st.UID, st.Nickname)
	}
	wg.Wait()

	out := &chalRewardOverview{OK: true, Activity: "2026-winter", Today: bjToday()}
	errors := map[string]string{}
	partials := map[string]string{}
	all := make([]chalRewardDetail, 0, 256)
	images := map[string]string{}
	for i := range accounts {
		r := results[i]
		if r.err != "" {
			errors[accounts[i].UID] = r.err
		} else if r.partial != "" {
			partials[accounts[i].UID] = r.partial
		}
		all = append(all, r.items...)
		for name, img := range r.images {
			if _, ok := images[name]; !ok {
				images[name] = img
			}
		}
	}
	if len(errors) > 0 {
		out.Errors = errors
	}
	if len(partials) > 0 {
		out.Partials = partials
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].ObtainedAt == all[j].ObtainedAt {
			return all[i].UID < all[j].UID
		}
		return all[i].ObtainedAt > all[j].ObtainedAt
	})
	out.Items = all
	out.Prizes = aggregatePrizes(all, images)
	out.Summary = aggregateSummary(len(accounts), len(errors), all)
	out.UpdatedAt = time.Now().In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04:05")
	out.Summary.UpdatedAt = out.UpdatedAt
	return out
}

// chalRewardOne 拉单个账号的抽奖记录 + 奖励单，合并成明细行。
func (p *Panel) chalRewardOne(uid, nick, phone string) chalRewardOne {
	one := chalRewardOne{images: map[string]string{}}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		one.err = "account not found"
		return one
	}
	// 奖励单（含虚拟券兑换码 / 实物物流 / 阶段奖励档位），信息最全。
	orders, _, orderErr := p.cfg.Upstream.ChallengeRewardOrders(a, chalRewardLimitPerAccount)
	recs, _, recErr := p.cfg.Upstream.ChallengeLotteryRecords(a, chalRewardLimitPerAccount)
	if orderErr != nil {
		p.noteAuthFailureMaybe(uid, orderErr)
	}
	if recErr != nil {
		p.noteAuthFailureMaybe(uid, recErr)
	}
	if orderErr != nil && recErr != nil {
		one.err = publicErr(orderErr)
		return one
	}
	if orderErr != nil {
		// 奖励单拉不到（个别号上游 authorization verify failed）：用抽奖记录兜底，
		// 记在 partial 里只做提示，不能当整号失败。
		one.partial = "奖励单缺失（" + shortErr(orderErr) + "），已用抽奖记录兜底"
	}
	// 去重：抽奖记录与奖励单是**同一笔抽奖的两个视图**（奖励单信息更全），
	// 两边时间戳差几毫秒（订单 09:52:53.522787 / 抽奖记录 09:52:53.520479），
	// 精确比字符串永远对不上 → 每笔抽奖都显示两遍（一遍有码一遍无码）。
	// 所以按「奖品名 + 与已收录条目的时间差 ≤2 秒」判重：奖励单先入，抽奖记录只补没有的。
	type seenItem struct {
		name string
		at   time.Time
	}
	var seenList []seenItem
	dupeOf := func(name, at string) bool {
		t, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return false // 解析不了的时间不参与判重（宁可多展示也别误删）
		}
		for _, s := range seenList {
			if s.name == name && absDuration(s.at.Sub(t)) <= 2*time.Second {
				return true
			}
		}
		return false
	}
	remember := func(name, at string) {
		if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
			seenList = append(seenList, seenItem{name: name, at: t})
		}
	}
	for _, o := range orders {
		d := chalRewardDetail{
			UID: uid, Nickname: nick, Phone: phone,
			PrizeName:      chalStr(o, "prize_name"),
			PrizeCode:      chalStr(o, "prize_code"),
			PrizeType:      chalStr(o, "prize_type"),
			Source:         chalStr(o, "source_type"),
			Days:           chalNum(o, "days"),
			NutAmount:      chalNum(o, "nut_amount"),
			ObtainedAt:     firstNonEmpty(chalStr(o, "obtained_at"), chalStr(o, "created_at")),
			RedeemCode:     chalStr(o, "redeem_code"),
			RedeemExpireAt: chalStr(o, "redeem_code_expired_at"),
			DeliveryStatus: chalNum(o, "delivery_status"),
			LogisticsCo:    chalStr(o, "logistics_company"),
			LogisticsNo:    chalStr(o, "logistics_no"),
			AddressFilled:  chalBool(o, "address_filled"),
			OrderID:        chalNum(o, "id"),
		}
		if d.PrizeName == "" {
			d.PrizeName = d.PrizeCode
		}
		d.SourceLabel = sourceLabel(d.Source, chalStr(o, "text"))
		// 阶段奖励来源的订单没写 days：按奖品名推断档位（如「坚果 ×40」→ 7 天档）。
		if d.Source != "lottery" && d.Days == 0 {
			d.Days = stageDaysOfPrize(d.PrizeName)
		}
		img := chalStr(o, "image_url")
		if img != "" && d.PrizeName != "" {
			one.images[d.PrizeName] = img
		}
		remember(d.PrizeName, d.ObtainedAt)
		one.items = append(one.items, d)
	}
	// 抽奖记录：奖励单里没有的补上（奖励单可能因类型/时延缺失）。
	for _, rw := range recs {
		if dupeOf(rw.PrizeName, rw.CreatedAt) {
			continue
		}
		remember(rw.PrizeName, rw.CreatedAt)
		one.items = append(one.items, chalRewardDetail{
			UID: uid, Nickname: nick, Phone: phone,
			PrizeName:   rw.PrizeName,
			PrizeType:   inferPrizeType(rw.PrizeName),
			Source:      "lottery",
			SourceLabel: "抽奖获得",
			ObtainedAt:  rw.CreatedAt,
		})
	}
	sort.SliceStable(one.items, func(i, j int) bool { return one.items[i].ObtainedAt > one.items[j].ObtainedAt })
	return one
}

// isStageReward 判断一条明细是否阶段奖励：source_type=checkin 的奖励单
// （上游对「累计打卡 3 天」这类订单写 source_type=checkin，source_label 是
// 奖励单自带的 text，如「累计打卡3天」，不一定等于「阶段奖励」），或 label 已标成阶段奖励。
func isStageReward(it chalRewardDetail) bool {
	switch it.Source {
	case "checkin", "stage", "stage_reward", "checkin_reward":
		return true
	}
	return it.SourceLabel == "阶段奖励"
}

// absDuration 返回时长绝对值（比较毫秒级时间差用）。
func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// shortErr 取错误摘要（一行，最多 80 字符），给汇总页的错误提示用。
func shortErr(err error) string {
	if err == nil {
		return ""
	}
	msg := publicErr(err)
	if i := strings.IndexAny(msg, "\n"); i >= 0 {
		msg = msg[:i]
	}
	if len(msg) > 80 {
		msg = msg[:80] + "…"
	}
	return msg
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// stageDaysOfPrize 从阶段奖励奖品名反推档位（公开奖励表 3/7/14/21 天档）。
func stageDaysOfPrize(name string) int64 {
	switch {
	case strings.Contains(name, "40"):
		return 7
	case strings.Contains(name, "100"):
		return 14
	case strings.Contains(name, "盲盒"):
		return 21
	case strings.Contains(name, "10 元") || strings.Contains(name, "10元"):
		return 3
	}
	return 0
}

// inferPrizeType 奖品名猜类型（无 prize_type 的抽奖记录兜底）。
func inferPrizeType(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "坚果"):
		return "nut"
	case strings.Contains(n, "盲盒") || strings.Contains(n, "实物") || strings.Contains(n, "周边"):
		return "physical"
	case strings.Contains(name, "券") || strings.Contains(name, "会员"):
		return "virtual"
	}
	return ""
}

// aggregatePrizes 按奖品名聚合（数量/账号/来源/最近时间/样例券码）。
func aggregatePrizes(items []chalRewardDetail, images map[string]string) []chalPrizeAgg {
	idx := map[string]*chalPrizeAgg{}
	acct := map[string]map[string]bool{}
	for _, it := range items {
		name := it.PrizeName
		if name == "" {
			continue
		}
		p := idx[name]
		if p == nil {
			p = &chalPrizeAgg{PrizeName: name, PrizeType: it.PrizeType}
			idx[name] = p
		}
		if p.PrizeType == "" {
			p.PrizeType = it.PrizeType
		}
		p.Count++
		if it.Source == "lottery" {
			p.LotteryCount++
		} else if isStageReward(it) {
			p.StageCount++
		}
		if it.NutAmount > 0 {
			p.NutTotal += it.NutAmount
		} else if strings.Contains(name, "坚果") && it.PrizeType == "nut" {
			p.NutTotal += nutCountOfName(name)
		}
		if it.ObtainedAt > p.LastAt {
			p.LastAt = it.ObtainedAt
		}
		if p.SampleCode == "" && it.RedeemCode != "" {
			p.SampleCode = it.RedeemCode
		}
		if acct[name] == nil {
			acct[name] = map[string]bool{}
		}
		acct[name][it.UID] = true
	}
	out := make([]chalPrizeAgg, 0, len(idx))
	for name, p := range idx {
		p.Accounts = len(acct[name])
		p.ImageURL = images[name]
		out = append(out, *p)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].PrizeName < out[j].PrizeName
	})
	return out
}

// nutCountOfName 从奖品名拿坚果数量：「坚果 ×68」→ 68。
func nutCountOfName(name string) int64 {
	i := strings.LastIndex(name, "×")
	if i < 0 {
		i = strings.LastIndex(name, "x")
	}
	if i < 0 {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(name[i+len("×"):]), 10, 64)
	if n < 0 {
		return 0
	}
	return n
}

// aggregateSummary 汇总 KPI。
func aggregateSummary(totalAccounts, errCount int, items []chalRewardDetail) chalRewardSummary {
	s := chalRewardSummary{Accounts: totalAccounts - errCount}
	withSet := map[string]bool{}
	now := time.Now()
	for _, it := range items {
		withSet[it.UID] = true
		if it.Source == "lottery" || it.SourceLabel == "抽奖获得" {
			s.LotteryCount++
			s.TotalCount++ // 抽奖来源条数（与 orders 口径一致；不再把阶段奖励也累加进来）
		}
		// 阶段奖励：来源是 checkin（累计打卡领的阶段奖励单），或 source_label 已标成阶段奖励。
		if isStageReward(it) {
			s.StageCount++
		}
		if it.NutAmount > 0 {
			s.NutTotal += it.NutAmount
		} else if it.PrizeType == "nut" {
			s.NutTotal += nutCountOfName(it.PrizeName)
		}
		if it.OrderID > 0 {
			s.OrderCount++
		}
		switch it.PrizeType {
		case "virtual", "coupon":
			s.VirtualCount++
			if it.RedeemExpireAt == "" || chalTimeAfter(it.RedeemExpireAt, now) {
				s.RedeemLeft++
			}
		case "physical":
			s.PhysicalCount++
		}
	}
	s.AccountsWith = len(withSet)
	return s
}

// chalTimeAfter 解析 ISO8601 时间并判断是否晚于 now（解析失败按未过期算）。
func chalTimeAfter(iso string, now time.Time) bool {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, iso); err == nil {
			return t.After(now)
		}
	}
	return true
}

// challengeRewardsOverview 全池奖励汇总：GET /panel/api/challenge/rewards（?force=1 绕过缓存）
func (p *Panel) challengeRewardsOverview(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") != ""
	p.chal.mu.Lock()
	if !force && len(p.chal.rwJSON) > 0 && time.Since(p.chal.rwAt) < challengeCacheTTL {
		body := p.chal.rwJSON
		p.chal.mu.Unlock()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}
	p.chal.mu.Unlock()

	out := p.chalRewardCollect()
	if raw, err := json.Marshal(out); err == nil {
		p.chal.mu.Lock()
		p.chal.rwAt, p.chal.rwJSON = time.Now(), raw
		p.chal.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, out)
}
