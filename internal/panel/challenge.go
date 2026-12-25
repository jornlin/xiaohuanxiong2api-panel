// challenge.go 「21 天打卡挑战」（2026-winter）面板接口。
//
// 全部走社区活动接口 community/v1/* 与 office v3 activity_cases，凭账号 Bearer token。
// 打卡本身也是纯 HTTP（见 upstream.ChallengeCheckin：登记 turn → 带 X-RACCOON-Session-ID/
// Turn-ID 发今日案例 → 轮询 local_turns/status），不需要桌面客户端。
package panel

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

const (
	// challengeCacheTTL 全池打卡概览的缓存时长（逐号查社区接口，N 次请求）。
	challengeCacheTTL = 3 * time.Minute
	// challengeConc 并发查全池的并发度（社区接口按账号走，低并发即可）。
	challengeConc = 4
)

// challengeState 面板「打卡」页的缓存（与 invites 同款：JSON 缓存 + 时间戳）。
type challengeState struct {
	mu   sync.Mutex
	at   time.Time
	json []byte
	// 奖励汇总缓存（独立于概览缓存：逐号查 lottery-records + reward-orders）。
	rwAt   time.Time
	rwJSON []byte
}

// challengeAuth 取某 uid 的活凭证；凭证不在池里返回 404。
func (p *Panel) challengeAuth(w http.ResponseWriter, uid string) (*auth.Auth, bool) {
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

// challengeRow 全池概览里的一行（单号的打卡快照）。
type challengeRow struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname,omitempty"`
	Phone    string `json:"phone,omitempty"`

	Consent     bool                       `json:"consent"`
	TodayStatus string                     `json:"today_status,omitempty"` // checked / today / ""
	TodayDate   string                     `json:"today_date,omitempty"`
	Assets      *upstream.ChallengeAssets  `json:"assets,omitempty"`
	Rewards     []upstream.ChallengeReward `json:"rewards,omitempty"`
	// RewardsAvailable 可领阶段奖励数；RewardsClaimed 已领阶段奖励数。
	RewardsAvailable int `json:"rewards_available"`
	RewardsClaimed   int `json:"rewards_claimed"`
	// 最近一次抽奖记录（最新一条）。
	LastLottery string `json:"last_lottery,omitempty"`
	// 邀请：有效邀请数 / 邀请码
	InviteCode   string `json:"invite_code,omitempty"`
	InviteeCount int64  `json:"invitee_count,omitempty"`

	Error string `json:"error,omitempty"`
}

// bjToday 返回北京时间今天 YYYY-MM-DD。
func bjToday() string {
	return time.Now().In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
}

// todayStatusFromCalendar 从日历取出今日状态：checked / today / "" 。
func todayStatusFromCalendar(cal upstream.CheckinCalendar, today string) string {
	for _, cy := range cal.Cycles {
		for _, d := range cy.Days {
			if d.Date != today {
				continue
			}
			switch d.Status {
			case "checked_auto", "checked_makeup":
				return "checked"
			case "today":
				return "today"
			}
		}
	}
	return ""
}

// challengeRowOf 汇总单个账号的打卡快照（多接口并行）。
func (p *Panel) challengeRowOf(uid string) challengeRow {
	row := challengeRow{UID: uid}
	st, _ := p.cfg.Pool.Status(uid)
	row.Nickname = st.Nickname
	row.Phone = st.Phone
	if st.Disabled {
		row.Error = "账号已禁用"
		return row
	}
	if st.Cooling && st.Reason == "risk_lock" {
		row.Error = "风控冷却中"
		return row
	}
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		row.Error = "account not found"
		return row
	}
	today := bjToday()
	row.TodayDate = today
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		if ok, err := p.cfg.Upstream.ChallengeConsent(a); err == nil {
			row.Consent = ok
		} else {
			p.noteAuthFailureMaybe(uid, err)
		}
	}()
	go func() {
		defer wg.Done()
		if cal, err := p.cfg.Upstream.ChallengeCalendar(a); err == nil {
			row.TodayStatus = todayStatusFromCalendar(cal, today)
		} else {
			p.noteAuthFailureMaybe(uid, err)
		}
	}()
	go func() {
		defer wg.Done()
		if as, err := p.cfg.Upstream.ChallengeAssetsOf(a); err == nil {
			row.Assets = &as
		} else {
			p.noteAuthFailureMaybe(uid, err)
		}
	}()
	go func() {
		defer wg.Done()
		if rws, err := p.cfg.Upstream.ChallengeRewards(a); err == nil {
			row.Rewards = rws
			for _, rw := range rws {
				if rw.Claimed {
					row.RewardsClaimed++
				} else if rw.Available && !rw.SoldOut {
					row.RewardsAvailable++
				}
			}
		} else {
			p.noteAuthFailureMaybe(uid, err)
		}
	}()
	wg.Wait()
	// 抽奖记录 / 邀请（轻量，串行补查，失败忽略）
	if recs, _, err := p.cfg.Upstream.ChallengeLotteryRecords(a, 1); err == nil && len(recs) > 0 {
		row.LastLottery = recs[0].PrizeName
	}
	if inv, err := p.cfg.Upstream.ChallengeInvitations(a); err == nil {
		if code, ok := inv["invite_code"].(string); ok {
			row.InviteCode = code
		}
		if ms, ok := inv["my_stats"].(map[string]any); ok {
			if v, ok := ms["total_activated"].(float64); ok {
				row.InviteeCount = int64(v)
			}
		}
	}
	return row
}

// challengeRowsCached 返回全池打卡快照：3 分钟缓存命中就直接复用，否则现查一轮。
// 批量任务用它预筛候选（只跑「今日未打卡」或「有抽奖次数」的号），避免对 100+ 个
// 无次数/已打卡的号白等一轮间隔。
func (p *Panel) challengeRowsCached() []challengeRow {
	p.chal.mu.Lock()
	if len(p.chal.json) > 0 && time.Since(p.chal.at) < challengeCacheTTL {
		raw := p.chal.json
		p.chal.mu.Unlock()
		var cached struct {
			Accounts []challengeRow `json:"accounts"`
		}
		if err := json.Unmarshal(raw, &cached); err == nil && len(cached.Accounts) > 0 {
			return cached.Accounts
		}
	} else {
		p.chal.mu.Unlock()
	}
	return p.challengeRowsBuild()
}

// challengeRowsBuild 逐号现查一遍（并发 challengeConc）。
func (p *Panel) challengeRowsBuild() []challengeRow {
	accounts := p.cfg.Pool.List()
	rows := make([]challengeRow, len(accounts))
	var wg sync.WaitGroup
	sem := make(chan struct{}, challengeConc)
	for i := range accounts {
		uid := accounts[i].UID
		wg.Add(1)
		go func(i int, uid string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			rows[i] = p.challengeRowOf(uid)
		}(i, uid)
	}
	wg.Wait()
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].UID < rows[j].UID })
	return rows
}

// challengeOverview 全池打卡概览：GET /panel/api/challenge（?force=1 绕过缓存）。
func (p *Panel) challengeOverview(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") != ""
	p.chal.mu.Lock()
	if !force && len(p.chal.json) > 0 && time.Since(p.chal.at) < challengeCacheTTL {
		body := p.chal.json
		p.chal.mu.Unlock()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}
	p.chal.mu.Unlock()

	accounts := p.cfg.Pool.List()
	rows := make([]challengeRow, len(accounts))
	var wg sync.WaitGroup
	sem := make(chan struct{}, challengeConc)
	for i := range accounts {
		uid := accounts[i].UID
		wg.Add(1)
		go func(i int, uid string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			rows[i] = p.challengeRowOf(uid)
		}(i, uid)
	}
	wg.Wait()
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].UID < rows[j].UID })

	summary := map[string]int64{
		"accounts": 0, "consented": 0, "checked_today": 0, "not_checked_today": 0,
		"draws_total": 0, "nuts_total": 0, "rewards_available": 0, "rewards_claimed": 0,
	}
	for _, rw := range rows {
		if rw.Error != "" {
			continue
		}
		summary["accounts"]++
		if rw.Consent {
			summary["consented"]++
		}
		if rw.TodayStatus == "checked" {
			summary["checked_today"]++
		} else {
			summary["not_checked_today"]++
		}
		if rw.Assets != nil {
			summary["draws_total"] += rw.Assets.DrawCount
			summary["nuts_total"] += rw.Assets.NutBalance
		}
		summary["rewards_available"] += int64(rw.RewardsAvailable)
		summary["rewards_claimed"] += int64(rw.RewardsClaimed)
	}

	resp := map[string]any{
		"ok":       true,
		"activity": upstream.WinterActivityCode,
		"today":    bjToday(),
		"summary":  summary,
		"accounts": rows,
		// public_rewards 公开阶段奖励表（无登录也能查），用于展示档位与奖品。
		"public_rewards": func() []upstream.ChallengeReward {
			if rws, err := p.cfg.Upstream.ChallengePublicRewards(); err == nil {
				return rws
			}
			return []upstream.ChallengeReward{}
		}(),
	}
	if raw, err := json.Marshal(resp); err == nil {
		p.chal.mu.Lock()
		p.chal.at, p.chal.json = time.Now(), raw
		p.chal.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, resp)
}

// accountChallenge 单号详细状态：GET /panel/api/accounts/{uid}/challenge
func (p *Panel) accountChallenge(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a, ok := p.challengeAuth(w, uid)
	if !ok {
		return
	}
	out := map[string]any{"ok": true, "uid": uid}
	if act, err := p.cfg.Upstream.ChallengeActivity(a); err == nil {
		out["activity"] = act
	} else {
		p.noteAuthFailureMaybe(uid, err)
	}
	if consent, err := p.cfg.Upstream.ChallengeConsent(a); err == nil {
		out["consent"] = consent
	} else {
		p.noteAuthFailureMaybe(uid, err)
	}
	if cal, err := p.cfg.Upstream.ChallengeCalendar(a); err == nil {
		out["calendar"] = cal
		out["today_status"] = todayStatusFromCalendar(cal, bjToday())
		out["today_date"] = bjToday()
	} else {
		p.noteAuthFailureMaybe(uid, err)
	}
	if as, err := p.cfg.Upstream.ChallengeAssetsOf(a); err == nil {
		out["assets"] = as
	} else {
		p.noteAuthFailureMaybe(uid, err)
	}
	if rws, err := p.cfg.Upstream.ChallengeRewards(a); err == nil {
		out["rewards"] = rws
	} else {
		p.noteAuthFailureMaybe(uid, err)
	}
	if recs, total, err := p.cfg.Upstream.ChallengeLotteryRecords(a, 20); err == nil {
		out["lottery_records"] = recs
		out["lottery_total"] = total
	} else {
		p.noteAuthFailureMaybe(uid, err)
	}
	if inv, err := p.cfg.Upstream.ChallengeInvitations(a); err == nil {
		out["invitations"] = inv
	} else {
		p.noteAuthFailureMaybe(uid, err)
	}
	if orders, total, err := p.cfg.Upstream.ChallengeRewardOrders(a, 20); err == nil {
		out["reward_orders"] = orders
		out["reward_orders_total"] = total
	} else {
		p.noteAuthFailureMaybe(uid, err)
	}
	if flows, total, err := p.cfg.Upstream.ChallengeNutFlows(a, 20); err == nil {
		out["nut_flows"] = flows
		out["nut_flows_total"] = total
	} else {
		p.noteAuthFailureMaybe(uid, err)
	}
	writeJSON(w, http.StatusOK, out)
}

// accountChallengeConsent 同意活动规则：POST /panel/api/accounts/{uid}/challenge/consent
func (p *Panel) accountChallengeConsent(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a, ok := p.challengeAuth(w, uid)
	if !ok {
		return
	}
	accepted, err := p.cfg.Upstream.ChallengeAcceptRules(a)
	if err != nil {
		p.noteAuthFailureMaybe(uid, err)
		writeErr(w, http.StatusBadGateway, publicErr(err))
		return
	}
	p.invalidateChallengeCaches()
	writeJSON(w, http.StatusOK, map[string]any{"ok": accepted, "accepted": accepted})
}

// challengeRequestID 生成抽奖幂等键。
func challengeRequestID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b[:4]) + "-" + hex.EncodeToString(b[4:6]) + "-" +
		hex.EncodeToString(b[6:8]) + "-" + hex.EncodeToString(b[8:10]) + "-" + hex.EncodeToString(b[10:])
}

// accountChallengeDraw 抽奖一次：POST /panel/api/accounts/{uid}/challenge/draw
func (p *Panel) accountChallengeDraw(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a, ok := p.challengeAuth(w, uid)
	if !ok {
		return
	}
	res, err := p.cfg.Upstream.ChallengeDraw(a, challengeRequestID())
	if err != nil {
		p.noteAuthFailureMaybe(uid, err)
		writeErr(w, http.StatusBadGateway, publicErr(err))
		return
	}
	p.invalidateChallengeCaches()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "draw": res})
}

// accountChallengeClaimRewards 领取阶段奖励：POST /panel/api/accounts/{uid}/challenge/claim-rewards
// body {reward_id}（可选；空 = 领取所有已达标可领的档位）。
func (p *Panel) accountChallengeClaimRewards(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a, ok := p.challengeAuth(w, uid)
	if !ok {
		return
	}
	body := struct {
		RewardID int64 `json:"reward_id"`
	}{}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body)
	rewards, err := p.cfg.Upstream.ChallengeRewards(a)
	if err != nil {
		p.noteAuthFailureMaybe(uid, err)
		writeErr(w, http.StatusBadGateway, publicErr(err))
		return
	}
	claimed := []map[string]any{}
	for _, rw := range rewards {
		if body.RewardID != 0 && rw.ID != body.RewardID {
			continue
		}
		if !rw.Available || rw.Claimed || rw.SoldOut {
			continue
		}
		orderID, err := p.cfg.Upstream.ChallengeClaimReward(a, rw.ID)
		if err != nil {
			p.noteAuthFailureMaybe(uid, err)
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": false, "claimed": claimed, "error": publicErr(err),
			})
			return
		}
		claimed = append(claimed, map[string]any{
			"id": rw.ID, "days": rw.Days, "prize_name": rw.PrizeName, "reward_order_id": orderID,
		})
	}
	p.invalidateChallengeCaches()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "claimed": claimed})
}

// accountChallengeCheckin 服务端完成今日打卡：
// POST /panel/api/accounts/{uid}/challenge/checkin
//
// 纯 HTTP：登记 local_turns → 带 X-RACCOON-Session-ID/Turn-ID 发今日案例 prompt 的 chat →
// 轮询 local_turns/status 到 first_success。已打卡直接返回 already_checked。
// 注意：会真实消耗一次模型生成（当日首轮通常免积分，已被当日对话用掉则可能扣积分）。
func (p *Panel) accountChallengeCheckin(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a, ok := p.challengeAuth(w, uid)
	if !ok {
		return
	}
	res, err := p.cfg.Upstream.ChallengeCheckin(a)
	p.invalidateChallengeCaches()
	if err != nil {
		p.noteAuthFailureMaybe(uid, err)
		status := http.StatusBadGateway
		writeJSON(w, status, map[string]any{"ok": false, "result": res, "error": publicErr(err)})
		return
	}
	okStatus := res.Status == "first_success" || res.Status == "already_done" || res.Status == "already_checked"
	writeJSON(w, http.StatusOK, map[string]any{"ok": okStatus, "result": res})
}

// accountChallengeMakeup 补卡：POST /panel/api/accounts/{uid}/challenge/makeup body {target_date}
func (p *Panel) accountChallengeMakeup(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a, ok := p.challengeAuth(w, uid)
	if !ok {
		return
	}
	body := struct {
		TargetDate string `json:"target_date"`
	}{}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil || body.TargetDate == "" {
		writeErr(w, http.StatusBadRequest, "bad json: need target_date")
		return
	}
	result, err := p.cfg.Upstream.ChallengeMakeup(a, body.TargetDate)
	if err != nil {
		p.noteAuthFailureMaybe(uid, err)
		writeErr(w, http.StatusBadGateway, publicErr(err))
		return
	}
	p.invalidateChallengeCaches()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result})
}

// accountChallengeRecords 抽奖记录 + 奖励单 + 坚果流水：
// GET /panel/api/accounts/{uid}/challenge/records
func (p *Panel) accountChallengeRecords(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	a, ok := p.challengeAuth(w, uid)
	if !ok {
		return
	}
	out := map[string]any{"ok": true, "uid": uid}
	if recs, total, err := p.cfg.Upstream.ChallengeLotteryRecords(a, 50); err == nil {
		out["lottery_records"] = recs
		out["lottery_total"] = total
	} else {
		p.noteAuthFailureMaybe(uid, err)
	}
	if orders, total, err := p.cfg.Upstream.ChallengeRewardOrders(a, 50); err == nil {
		out["reward_orders"] = orders
		out["reward_orders_total"] = total
	} else {
		p.noteAuthFailureMaybe(uid, err)
	}
	if flows, total, err := p.cfg.Upstream.ChallengeNutFlows(a, 50); err == nil {
		out["nut_flows"] = flows
		out["nut_flows_total"] = total
	} else {
		p.noteAuthFailureMaybe(uid, err)
	}
	writeJSON(w, http.StatusOK, out)
}

// ── 批量任务（打卡 / 抽奖）────────────────────────────────────────────

// challengeTaskStart 启动批量任务：POST /panel/api/challenge/task/start
// body {action:"checkin"|"draw"|"claim", mode:"auto"|"all"|"retry"}
// mode 仅对打卡生效（默认 auto：有可自动重试的失败号就只重试，否则全量扫描；
// all=全量扫描今日未打卡；retry=只重试失败号）。抽奖/领奖永远全量。
func (p *Panel) challengeTaskStart(w http.ResponseWriter, r *http.Request) {
	body := struct {
		Action string `json:"action"`
		Mode   string `json:"mode"`
	}{}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body)
	action := body.Action
	if action != "checkin" && action != "draw" && action != "claim" {
		writeErr(w, http.StatusBadRequest, "action 必须是 checkin、draw 或 claim")
		return
	}
	if body.Mode != "" && body.Mode != "auto" && body.Mode != "all" && body.Mode != "retry" {
		writeErr(w, http.StatusBadRequest, "mode 必须是 auto、all 或 retry")
		return
	}
	job := p.ChallengeTaskStartMode(action, body.Mode)
	p.invalidateChallengeCaches()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}

// challengeTaskStatus 批量任务进度：GET /panel/api/challenge/task/status
func (p *Panel) challengeTaskStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": p.ChallengeTaskStatus()})
}

// challengeTaskStop 中止批量任务：POST /panel/api/challenge/task/stop
func (p *Panel) challengeTaskStop(w http.ResponseWriter, r *http.Request) {
	job := p.ChallengeTaskStop()
	p.invalidateChallengeCaches()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}
