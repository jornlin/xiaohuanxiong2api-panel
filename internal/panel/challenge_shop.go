// challenge_shop.go 「21 天打卡挑战」兑换商店（2026-winter 坚果商店）面板接口。
//
// 设计要点：
//   - 商品表来自 GET /shop/public_items（公开）+ 每号 GET /shop/items（带鉴权，含该号 item_status）。
//     每个账号对每个商品的可兑换状态（available / insufficient_nuts / limit_reached / sold_out）由上游判定，
//     面板不自己累计「已兑换次数」，避免与上游口径漂移。
//   - 兑换 POST /activities/2026-winter/shop/exchanges {item_code, request_id}：幂等键 request_id。
//     兑换真扣坚果、不可撤销，所以：
//     1) 单号兑换前再拉一次该号 /shop/items 校验 item_status == available（防快照过期）；
//     2) 数量受 per_user_limit 与坚果余额双重约束（单号最多 per_user_limit 次）；
//     3) 批量兑换走串行任务（号间 1.5~3 秒随机），连续失败 5 个自动中止（风控/接口异常时止损）。
//   - 结果里带上 reward_order_id，兑换后的奖品会出现在「奖励汇总」页（source_type=shop）。
package panel

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

const (
	// chalShopGapMin/chalShopGapMax 批量兑换号间间隔（兑换是纯 HTTP，<1s）。
	chalShopGapMin = 1500 * time.Millisecond
	chalShopGapMax = 3 * time.Second
	// chalShopMaxQty 单个账号对单个商品最多兑换次数（兜底，实际上限取 item.per_user_limit）。
	chalShopMaxQty = 10
	// chalShopCacheTTL 商店快照缓存时长。
	chalShopCacheTTL = 3 * time.Minute
)

// chalShopRow 一个账号在某商品上的可兑换状态。
type chalShopRow struct {
	UID        string `json:"uid"`
	Nickname   string `json:"nickname,omitempty"`
	Phone      string `json:"phone,omitempty"`
	NutBalance int64  `json:"nut_balance"`
	ItemStatus string `json:"item_status"` // available / insufficient_nuts / limit_reached / sold_out / login_required / ended / ""
	DrawCount  int64  `json:"draw_count,omitempty"`
	Error      string `json:"error,omitempty"`
}

// chalShopItem 商店商品 + 全池状态汇总。
type chalShopItem struct {
	upstream.ShopItem
	// AvailableAccounts 该商品当前「可兑换」的账号数（item_status=available）。
	AvailableAccounts int `json:"available_accounts"`
	// AffectedAccounts 因坚果不足/达上限/售罄/售罄等不可兑换的账号数。
	InsufficientAccounts int `json:"insufficient_accounts"`
	LimitReachedAccounts int `json:"limit_reached_accounts"`
	// Accounts 逐号状态（前端用于选择兑换账号 / 展示哪些号能兑）。
	Accounts []chalShopRow `json:"accounts,omitempty"`
}

// chalShopState 商店快照缓存。
type chalShopState struct {
	mu   sync.Mutex
	at   time.Time
	json []byte
}

// chalShopOverview 返回全池兑换商店快照：商品表 + 每个商品的逐号状态。
func (p *Panel) chalShopOverview(force bool) map[string]any {
	p.chalShop.mu.Lock()
	if !force && len(p.chalShop.json) > 0 && time.Since(p.chalShop.at) < chalShopCacheTTL {
		raw := p.chalShop.json
		p.chalShop.mu.Unlock()
		var cached map[string]any
		if err := json.Unmarshal(raw, &cached); err == nil {
			return cached
		}
	} else {
		p.chalShop.mu.Unlock()
	}

	items, err := p.cfg.Upstream.ChallengeShopPublicItems()
	if err != nil {
		return map[string]any{"ok": false, "error": publicErr(err)}
	}
	// 逐号拉带鉴权的 /shop/items + 坚果余额，并发。
	accounts := p.cfg.Pool.List()
	type one struct {
		uid   string
		nick  string
		phone string
		nuts  int64
		items map[string]upstream.ShopItem
		err   string
	}
	results := make([]one, len(accounts))
	var wg sync.WaitGroup
	sem := make(chan struct{}, challengeConc)
	for i := range accounts {
		st := accounts[i]
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r := one{uid: st.UID, nick: st.Nickname, phone: st.Phone, items: map[string]upstream.ShopItem{}}
			a := p.cfg.Pool.AuthByUID(st.UID)
			if a == nil {
				r.err = "account not found"
				results[i] = r
				return
			}
			if its, e := p.cfg.Upstream.ChallengeShopItems(a); e != nil {
				r.err = publicErr(e)
			} else {
				for _, it := range its {
					r.items[it.ItemCode] = it
				}
			}
			if as, e := p.cfg.Upstream.ChallengeAssetsOf(a); e == nil {
				r.nuts = as.NutBalance
			}
			results[i] = r
		}(i)
	}
	wg.Wait()

	// 聚合：每个商品挂上逐号状态。
	byCode := map[string][]chalShopRow{}
	for _, it := range items {
		byCode[it.ItemCode] = []chalShopRow{}
	}
	nutsByAcct := map[string]int64{}
	for _, r := range results {
		nutsByAcct[r.uid] = r.nuts
		for code, sit := range r.items {
			rows, ok := byCode[code]
			if !ok {
				continue
			}
			byCode[code] = append(rows, chalShopRow{
				UID: r.uid, Nickname: r.nick, Phone: r.phone,
				NutBalance: r.nuts, ItemStatus: sit.ItemStatus, Error: r.err,
			})
		}
	}
	out := make([]chalShopItem, 0, len(items))
	for _, it := range items {
		rows := byCode[it.ItemCode]
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].UID < rows[j].UID })
		item := chalShopItem{ShopItem: it, Accounts: rows}
		for _, r := range rows {
			switch r.ItemStatus {
			case "available":
				item.AvailableAccounts++
			case "insufficient_nuts":
				item.InsufficientAccounts++
			case "limit_reached":
				item.LimitReachedAccounts++
			}
		}
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].ItemCode < out[j].ItemCode
	})
	resp := map[string]any{
		"ok":       true,
		"activity": upstream.WinterActivityCode,
		"today":    bjToday(),
		"items":    out,
		"accounts": len(accounts),
		"nuts_total": func() int64 {
			var n int64
			for _, v := range nutsByAcct {
				n += v
			}
			return n
		}(),
	}
	if raw, err := json.Marshal(resp); err == nil {
		p.chalShop.mu.Lock()
		p.chalShop.at, p.chalShop.json = time.Now(), raw
		p.chalShop.mu.Unlock()
	}
	return resp
}

// shopItemSnapshot 从商店快照取商品表（含逐号状态）。缓存命中时 JSON 反序列化成 []any，
// 必须重新反序列化成 []chalShopItem 才能按 item_status 预筛，避免把不可兑换的号送进队列。
func (p *Panel) shopItemSnapshot() []chalShopItem {
	snap := p.chalShopOverview(false)
	raw, ok := snap["items"].([]any)
	if !ok {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out []chalShopItem
	if err := json.Unmarshal(b, &out); err != nil {
		return nil
	}
	return out
}

// challengeShopOverview 兑换商店快照：GET /panel/api/challenge/shop（?force=1 绕过缓存）
func (p *Panel) challengeShopOverview(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") != ""
	writeJSON(w, http.StatusOK, p.chalShopOverview(force))
}

// chalShopExchangeOne 单号兑换：先校验 item_status，再调兑换接口。
// 返回 (ok, 摘要, reward_order_id)。requestID 由调用方生成（幂等键）。
func (p *Panel) chalShopExchangeOne(a *auth.Auth, itemCode, requestID string) (bool, string, int64) {
	// 1) 现拉该号商品状态（防快照过期；也补齐 per_user_limit/price）。
	items, err := p.cfg.Upstream.ChallengeShopItems(a)
	if err != nil {
		return false, "查询商品状态失败：" + publicErr(err), 0
	}
	var sit *upstream.ShopItem
	for i := range items {
		if items[i].ItemCode == itemCode {
			sit = &items[i]
			break
		}
	}
	if sit == nil {
		return false, "商品不存在：" + itemCode, 0
	}
	switch sit.ItemStatus {
	case "available":
	case "insufficient_nuts":
		return false, "坚果不足（需 " + itoa64(sit.NutPrice) + "）", 0
	case "limit_reached":
		return false, "已达兑换上限（每号限 " + itoa64(sit.PerUserLimit) + " 次）", 0
	case "sold_out":
		return false, "商品已售罄", 0
	case "login_required":
		return false, "登录态无效", 0
	case "ended":
		return false, "兑换已结束", 0
	default:
		return false, "当前不可兑换（" + sit.ItemStatus + "）", 0
	}
	// 2) 兑换（request_id 幂等）
	res, err := p.cfg.Upstream.ChallengeShopExchange(a, itemCode, requestID)
	if err != nil {
		return false, chalShopErrText(err), 0
	}
	return true, "兑换成功（订单 " + itoa64(res.RewardOrderID) + "）", res.RewardOrderID
}

// chalShopErrText 把兑换错误码翻成中文（上游 biz_code 语义见 upstream/challenge_shop.go）。
func chalShopErrText(err error) string {
	if be, ok := err.(*upstream.BusinessError); ok {
		switch {
		case strings.Contains(be.Message, "shop_nut_not_enough"):
			return "坚果不足"
		case strings.Contains(be.Message, "shop_item_limit_reached"):
			return "已达兑换上限"
		case strings.Contains(be.Message, "shop_item_sold_out"):
			return "商品已售罄"
		case strings.Contains(be.Message, "shop_item_offline"):
			return "商品已下架"
		case strings.Contains(be.Message, "shop_exchange_ended"):
			return "兑换已结束"
		case strings.Contains(be.Message, "shop_redeem_code_pending"):
			return "兑换成功，兑换码发放中"
		}
	}
	return "兑换失败：" + publicErr(err)
}

func itoa64(n int64) string {
	return fmt.Sprintf("%d", n)
}

// accountChallengeShopExchange 单号兑换：POST /panel/api/accounts/{uid}/challenge/shop/exchange
// body {item_code}（可选 quantity：连续兑换次数，默认 1，受 per_user_limit 限制）
func (p *Panel) accountChallengeShopExchange(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a, ok := p.challengeAuth(w, uid)
	if !ok {
		return
	}
	body := struct {
		ItemCode string `json:"item_code"`
		Quantity int    `json:"quantity"`
	}{}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body)
	if body.ItemCode == "" {
		writeErr(w, http.StatusBadRequest, "缺少 item_code")
		return
	}
	if body.Quantity <= 0 {
		body.Quantity = 1
	}
	if body.Quantity > chalShopMaxQty {
		body.Quantity = chalShopMaxQty
	}
	out := map[string]any{"ok": false, "uid": uid, "item_code": body.ItemCode, "exchanged": 0, "orders": []int64{}}
	for i := 0; i < body.Quantity; i++ {
		orderID := int64(0)
		okN, msg, oid := p.chalShopExchangeOne(a, body.ItemCode, challengeRequestID())
		if !okN {
			out["error"] = msg
			if i == 0 {
				writeJSON(w, http.StatusOK, out)
				return
			}
			break
		}
		orderID = oid
		out["exchanged"] = i + 1
		out["orders"] = append(out["orders"].([]int64), orderID)
		out["last_message"] = msg
	}
	out["ok"] = true
	p.chal.mu.Lock()
	p.chal.at, p.chal.json = time.Time{}, nil
	p.chal.rwAt, p.chal.rwJSON = time.Time{}, nil
	p.chal.mu.Unlock()
	p.chalShop.mu.Lock()
	p.chalShop.at, p.chalShop.json = time.Time{}, nil
	p.chalShop.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// ── 批量兑换任务（复用 chalTask 串行队列）──────────────────────────────

// ChallengeShopTaskStart 启动批量兑换：对候选账号逐号兑换同一商品（每号数量 quantity）。
// 候选默认取「当前 item_status=available」的账号（商店快照）；也可显式传入 uids。
func (p *Panel) ChallengeShopTaskStart(itemCode string, quantity int, uids []string) chalJob {
	if quantity <= 0 {
		quantity = 1
	}
	if quantity > chalShopMaxQty {
		quantity = chalShopMaxQty
	}
	t := &p.chalTask
	t.mu.Lock()
	if t.running || t.busy {
		s := t.st
		t.mu.Unlock()
		return s
	}
	t.mu.Unlock()

	// 候选账号：显式 uids 优先；否则取商店快照里 item_status=available 的号。
	candidates := map[string]bool{}
	for _, u := range uids {
		candidates[u] = true
	}
	useExplicit := len(uids) > 0
	shopItems := p.shopItemSnapshot()
	skipped := 0
	chosen := make([]string, 0, 16)
	for _, st := range p.cfg.Pool.List() {
		if st.Disabled || p.cfg.Pool.AuthByUID(st.UID) == nil {
			skipped++
			continue
		}
		if useExplicit {
			if !candidates[st.UID] {
				skipped++
				continue
			}
			chosen = append(chosen, st.UID)
			continue
		}
		// 全池按快照筛选：该商品 item_status=available 才纳入。
		status := ""
		for _, sit := range shopItems {
			if sit.ItemCode != itemCode {
				continue
			}
			for _, rw := range sit.Accounts {
				if rw.UID == st.UID {
					status = rw.ItemStatus
				}
			}
			break
		}
		if status != "available" {
			skipped++
			continue
		}
		chosen = append(chosen, st.UID)
	}
	sort.Strings(chosen)

	t.mu.Lock()
	if t.running || t.busy {
		s := t.st
		t.mu.Unlock()
		return s
	}
	t.running = true
	t.busy = true
	t.stop = make(chan struct{})
	t.st = chalJob{
		Running: true, Action: "shop:" + itemCode, Total: len(chosen), Skipped: skipped,
		StartedAt: time.Now(), GapMinSec: chalShopGapMin.Seconds(), GapMaxSec: chalShopGapMax.Seconds(),
	}
	out := t.st
	t.mu.Unlock()
	go p.runChallengeShopTask(itemCode, quantity, chosen)
	return out
}

// runChallengeShopTask 串行兑换：每个号 quantity 次（受 per_user_limit 与坚果约束）。
func (p *Panel) runChallengeShopTask(itemCode string, quantity int, uids []string) {
	t := &p.chalTask
	stop := p.chalStopCh()
	defer func() {
		t.mu.Lock()
		t.running = false
		t.busy = false
		t.st.Running = false
		t.st.Current = ""
		t.st.CurrentAt = time.Time{}
		if t.st.EndedAt.IsZero() {
			t.st.EndedAt = time.Now()
		}
		s := t.st
		t.mu.Unlock()
		p.chalShop.mu.Lock()
		p.chalShop.at, p.chalShop.json = time.Time{}, nil
		p.chalShop.mu.Unlock()
		p.chal.mu.Lock()
		p.chal.at, p.chal.json = time.Time{}, nil
		p.chal.rwAt, p.chal.rwJSON = time.Time{}, nil
		p.chal.mu.Unlock()
		log.Printf("[challenge] 批量兑换 %s 完成：共 %d 个（成功 %d / 跳过 %d / 失败 %d）%s",
			itemCode, s.Total, s.OK, s.Skipped, s.Failed, s.Aborted)
	}()
	streak := 0
	for i, uid := range uids {
		if i > 0 && !p.chalSleep(chalGap("shop"), stop) {
			return
		}
		select {
		case <-stop:
			return
		default:
		}
		label := uid
		if st, _ := p.cfg.Pool.Status(uid); st.Nickname != "" {
			label = st.Nickname + " · " + uid
		}
		t.mu.Lock()
		t.st.Current = label
		t.st.CurrentAt = time.Now()
		t.mu.Unlock()

		a := p.cfg.Pool.AuthByUID(uid)
		okN, skipN, failedN := 0, 0, 0
		lastMsg := ""
		if a == nil {
			skipN = 1
			lastMsg = "凭证不可用，跳过"
		} else {
			for q := 0; q < quantity; q++ {
				okOne, msg, _ := p.chalShopExchangeOne(a, itemCode, challengeRequestID())
				lastMsg = msg
				if okOne {
					okN++
					continue
				}
				// 不可兑换类（坚果不足/达上限/售罄）算跳过；网络/风控类算失败。
				if isRateLimited(msg) || strings.Contains(msg, "失败") {
					failedN++
				} else {
					skipN = 1
				}
				break
			}
			if okN == 0 && skipN == 0 && failedN == 0 {
				skipN = 1
			}
		}

		t.mu.Lock()
		t.st.Done++
		t.st.OK += okN
		t.st.Skipped += skipN
		t.st.Failed += failedN
		t.st.Last = label + "：" + lastMsg
		if failedN > 0 {
			streak++
			t.st.Error = label + "：" + lastMsg
			if streak >= chalAbortStreak {
				t.st.Aborted = "连续 " + itoa(streak) + " 个账号失败（疑似触发上游风控），已提前停止"
				stop = closedChan()
			}
		} else {
			streak = 0
		}
		t.mu.Unlock()

		if stop != nil {
			select {
			case <-stop:
				return
			default:
			}
		}
	}
}

// challengeShopTaskStart 批量兑换：POST /panel/api/challenge/shop/task/start
// body {item_code, quantity, uids?}
func (p *Panel) challengeShopTaskStart(w http.ResponseWriter, r *http.Request) {
	body := struct {
		ItemCode string   `json:"item_code"`
		Quantity int      `json:"quantity"`
		UIDs     []string `json:"uids"`
	}{}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body)
	if body.ItemCode == "" {
		writeErr(w, http.StatusBadRequest, "缺少 item_code")
		return
	}
	job := p.ChallengeShopTaskStart(body.ItemCode, body.Quantity, body.UIDs)
	p.chalShop.mu.Lock()
	p.chalShop.at, p.chalShop.json = time.Time{}, nil
	p.chalShop.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}
