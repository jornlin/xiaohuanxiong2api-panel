// Package scheduler 定时任务：token 保活 + 周期余额刷新 + IAM 密码续期 / 自动设密码。
package scheduler

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// Config 调度器依赖。
//
// 时点集合与开关在 New 时定下，之后可以整体热替换（见 ApplySchedule）：面板保存配置时
// 调它，Run 里的等待会被唤醒并按新排程重算下一次时点，不需要重启进程。
type Config struct {
	Pool     *pool.Pool
	Upstream *upstream.Client

	KeepaliveHours []int // token 保活时点，默认 [3]

	KeepaliveEnabled bool // 默认 true

	// BalanceRefreshInterval > 0 时按它周期刷余额（0 = 不启动）。
	BalanceRefreshInterval time.Duration
	// BalancePace 余额刷新的节奏（并发 + 号间间隔）。周期刷新（RunBalanceRefresh）与
	// 面板「刷新积分」（Panel 的串行队列）共用这一份：两条链路打的是同一个接口、同一个出口，
	// 各调各的等于节奏翻倍。
	BalancePace Pace
}

// Pace 余额刷新的节奏。Concurrency 个并发一起跑，每完成一个号再随机等 [GapMin, GapMax]。
//
// 零值 = 串行、不等待；调用方（cmd/server）负责从配置填好默认值。
type Pace struct {
	Concurrency int
	GapMin      time.Duration
	GapMax      time.Duration
}

// Normalize 把非法值兜底成最保守的安全形状（串行、1~2s），免得零值/负值让全池瞬间连打。
func (p Pace) Normalize() Pace {
	if p.Concurrency <= 0 {
		p.Concurrency = 1
	}
	if p.Concurrency > 8 {
		p.Concurrency = 8
	}
	if p.GapMin < 0 {
		p.GapMin = 0
	}
	if p.GapMax < p.GapMin {
		p.GapMax = p.GapMin
	}
	return p
}

// Gap 取下一个号启动前的随机等待；节奏均匀分布在 [GapMin, GapMax]。
// 固定间隔本身就是特征，所以不是取中间值。
func (p Pace) Gap() time.Duration {
	p = p.Normalize()
	if p.GapMax <= p.GapMin {
		return p.GapMin
	}
	return p.GapMin + time.Duration(rand.Int64N(int64(p.GapMax-p.GapMin)+1))
}

// 面板派生的错误。
var (
	ErrNotFound = errors.New("account not found")
	ErrDisabled = errors.New("account disabled")
)

// Scheduler 调度器。
type Scheduler struct {
	cfg Config
	mu  sync.RWMutex
	// wake 排程变更广播：ApplySchedule 关掉旧 chan 并换一个新的，所有等待者同时醒来。
	// 不用「带缓冲的 chan + 非阻塞发」：主循环与余额循环都在等它，
	// 单 token 会被其中一个抢走、另一个白等一轮（实测第二次保存没有重排）。
	wakeMu sync.Mutex
	wakeCh chan struct{}
	// grantLock / refreshLock 单飞锁：面板「领新手礼包」、入池即时领取（ClaimNewcomerNow）、
	// 全池领取（RunNewcomerNow）都可能同时进来。同一账号被两路送进 claim = 秒级二次 claim，
	// 而上游原注释说「秒级内的第二次 claim 会延长限流窗口」——所以同一任务同时只允许一轮。
	grantLock   sync.Mutex
	refreshLock sync.Mutex
	// balanceEpoch 每次「余额刷新设置被改」时 +1：余额循环看到它变了就把本轮计时器归零
	// （4 小时间隔改完还等满 4 小时才生效，是这条任务最容易踩的坑）。
	balanceEpoch atomic.Uint64
}

// New 构建。
func New(cfg Config) *Scheduler {
	if len(cfg.KeepaliveHours) == 0 {
		cfg.KeepaliveHours = []int{3}
	}
	return &Scheduler{cfg: cfg, wakeCh: make(chan struct{})}
}

// wakeup 取当前这一代的广播通道（每轮循环都要重新取，否则换代后等的还是已关闭的旧 chan）。
func (s *Scheduler) wakeup() <-chan struct{} {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	return s.wakeCh
}

// ApplySchedule 热替换排程（面板保存配置后调用），并广播给运行中的循环。
//
// 只换排程段：Pool/Upstream 是进程级依赖，不随配置改。时点落盘前已由 config 层校验
// （0-23、关闭的任务允许时点非法），这里不再二次校验。
func (s *Scheduler) ApplySchedule(keepaliveEnabled bool, keepaliveHours []int,
	balanceInterval time.Duration, pace Pace, force bool) {
	s.mu.Lock()
	s.cfg.KeepaliveEnabled = keepaliveEnabled
	s.cfg.KeepaliveHours = append([]int(nil), keepaliveHours...)
	intervalChanged := s.cfg.BalanceRefreshInterval != balanceInterval
	s.cfg.BalanceRefreshInterval = balanceInterval
	s.cfg.BalancePace = pace.Normalize()
	// force 只在「用户本次确实改了余额刷新相关设置」时为 true（由 cmd/server 判定），
	// 用来让下一轮计时从现在开始重新算。只是改了保活时点时不 force，否则余额刷新会被
	// 无关的保存重置时钟。
	restartBalance := force || intervalChanged
	s.mu.Unlock()
	if restartBalance {
		s.balanceEpoch.Add(1)
	}
	s.wakeMu.Lock()
	close(s.wakeCh)
	s.wakeCh = make(chan struct{})
	s.wakeMu.Unlock()
}

// Pace 返回当前节奏（周期刷新与面板队列共用）。
func (s *Scheduler) Pace() Pace {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.BalancePace.Normalize()
}

// allHours 当前启用的全部触发时点（保活关掉时为空 → 主循环无事可做）。
func (s *Scheduler) allHours() []int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []int
	if s.cfg.KeepaliveEnabled {
		out = append(out, s.cfg.KeepaliveHours...)
	}
	return out
}

// Status 排程现状：面板显示「下次保活几点 / 余额刷新周期」。时点是本地小时，关掉的任务不排。
type Status struct {
	KeepaliveEnabled   bool   `json:"keepalive_enabled"`
	KeepaliveHours     []int  `json:"keepalive_hours"`
	KeepaliveNext      string `json:"keepalive_next,omitempty"`
	BalanceIntervalSec int    `json:"balance_interval_sec,omitempty"`
}

// Status 返回当前排程（只读快照）。上次执行不在服务端留痕（日志里有），这里只报下一次。
func (s *Scheduler) Status() Status {
	now := time.Now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := Status{
		KeepaliveEnabled:   s.cfg.KeepaliveEnabled,
		KeepaliveHours:     s.cfg.KeepaliveHours,
		BalanceIntervalSec: int(s.cfg.BalanceRefreshInterval / time.Second),
	}
	if st.KeepaliveEnabled {
		if t := nextFire(now, s.cfg.KeepaliveHours); !t.IsZero() {
			st.KeepaliveNext = t.Format(time.RFC3339)
		}
	}
	return st
}

// nextFire 返回 now 之后最近的一个整点触发时间；hours 为本地小时（0-23）。
func nextFire(now time.Time, hours []int) time.Time {
	var earliest time.Time
	for _, h := range hours {
		t := time.Date(now.Year(), now.Month(), now.Day(), h, 0, 0, 0, now.Location())
		if !t.After(now) {
			// 日历日 +1（Date 会归一 DST），不是 +24h：春季跳表那天 +24h 会把时点漂到
			// 隔壁小时（3/7 03:00 EST + 24h = 3/8 04:00 EDT），那一档就被静默跳过。
			t = time.Date(now.Year(), now.Month(), now.Day()+1, h, 0, 0, 0, now.Location())
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	return earliest
}

// shanghaiTZ 固定东八区：上游的「今天」按北京时间算，而进程可能跑在 UTC/别的时区，
// 用 time.Local 会在境外服务器上把「今天」算错一天（每日积分 00:00 发放的边界就在那儿）。
var shanghaiTZ = time.FixedZone("CST", 8*3600)

// sameDayShanghai 两个时刻是否落在同一个北京日期。
func sameDayShanghai(a, b time.Time) bool {
	return a.In(shanghaiTZ).Format("2006-01-02") == b.In(shanghaiTZ).Format("2006-01-02")
}

// Run 主循环，阻塞直到 ctx 取消；余额刷新起一条独立循环（周期与整点无关）。
//
// 排程可以热改（ApplySchedule 关旧 wakeCh 换代 → 下面的 <-wake 立刻返回）：收到就丢掉旧计划、
// 按新排程重算下一次时点。wake 每轮都要重新取（wakeup()），否则换代后等的还是已关闭的旧 chan。
// 注意 next 从**上一个计划时点**推进而不是每轮 time.Now()：任务耗时跨过相邻两档时点时，
// 用墙上时间重算会看到「下一档已经过去」直接跳到次日，把中间那档静默吞掉。
func (s *Scheduler) Run(ctx context.Context) {
	go s.runBalanceLoop(ctx)
	go s.runPasswordRenewLoop(ctx)
	var (
		hours     []int
		next      time.Time
		replanned bool // 刚被 wake 叫醒：排完新时点打一行日志，便于确认热改真的生效
	)
	for {
		wake := s.wakeup()
		if hours == nil {
			hours = s.allHours()
		}
		if len(hours) == 0 {
			// 保活关了：没有时点要等，躺到退出或排程被改成有任务为止。
			select {
			case <-ctx.Done():
				return
			case <-wake:
				hours = nil
				replanned = true
			}
			continue
		}
		if next.IsZero() {
			next = nextFire(time.Now(), hours)
			if replanned {
				s.mu.RLock()
				ka, kh := s.cfg.KeepaliveEnabled, append([]int(nil), s.cfg.KeepaliveHours...)
				s.mu.RUnlock()
				log.Printf("[schedule] 排程已热更新：保活=%v 时点%v，下次触发 %s",
					ka, kh, next.Format("2006-01-02 15:04"))
				replanned = false
			}
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wake:
			// 排程改了：时点集合与开关都可能变，重算（保留「从计划时点推进」的语义
			// 不适用这里——旧计划已作废，按当下重新排）。
			timer.Stop()
			hours = nil
			next = time.Time{}
			replanned = true
		case <-timer.C:
			fired := next
			next = nextFire(fired, hours)
			h := fired.Hour()
			s.mu.RLock()
			doKeepalive := s.cfg.KeepaliveEnabled && contains(s.cfg.KeepaliveHours, h)
			s.mu.RUnlock()
			if doKeepalive {
				s.RunRefreshNow()
			}
		}
	}
}

// runBalanceLoop 周期刷新余额；周期是热项，每轮重读（<=0 = 暂停，等 wake 叫醒）。
func (s *Scheduler) runBalanceLoop(ctx context.Context) {
	for {
		wake := s.wakeup()
		s.mu.RLock()
		interval := s.cfg.BalanceRefreshInterval
		s.mu.RUnlock()
		if interval <= 0 {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}
			continue
		}
		// 记下本轮的 epoch：等待期间用户改了间隔，醒来后不能接着等剩下的那截
		// （把 4 小时改成 10 分钟，却还要等满 4 小时才生效）。
		epoch := s.balanceEpoch.Load()
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-wake:
			t.Stop()
			if s.balanceEpoch.Load() != epoch {
				continue // 回到循环顶部：按新的 interval 重新开计时
			}
		case <-t.C:
			s.runBalanceRefreshCycle()
		}
	}
}

// LockBalanceRefresh / UnlockBalanceRefresh 供面板「刷新积分」队列占住刷新通道。
//
// 面板任务开始前调用，结束时解锁。周期刷新看到锁被占就跳过本轮（下一轮照常），
// 保证任何时刻最多只有一条链路在打余额接口——两条链路各算各的节奏时，
// 上游看到的实际频率是两者之和。
func (s *Scheduler) LockBalanceRefresh()   { s.refreshLock.Lock() }
func (s *Scheduler) UnlockBalanceRefresh() { s.refreshLock.Unlock() }

// TryLockRefresh / UnlockRefresh：面板「全部保活」后台任务用非阻塞方式占同一条刷新通道
// （与周期刷新、定时保活、面板刷新积分互斥）。拿不到就等或提示，不无限阻塞。
func (s *Scheduler) TryLockRefresh() bool { return s.refreshLock.TryLock() }
func (s *Scheduler) UnlockRefresh()       { s.refreshLock.Unlock() }

// runBalanceRefreshCycle 跑一轮周期刷新。与面板「刷新积分」互斥：
// 两边打的是同一个余额接口、同一个出口，同时跑等于把频率翻倍。
// 面板那边正在跑时跳过本轮（下一轮照常），不排队。
func (s *Scheduler) runBalanceRefreshCycle() {
	if !s.refreshLock.TryLock() {
		log.Printf("balance refresh: 面板刷新进行中，跳过这一轮")
		return
	}
	defer s.refreshLock.Unlock()
	s.RunBalanceRefresh()
}

// entUsageOf 拉一次额度并写进池子，返回**口径感知**的快照。
//
// 用 UserEntUsageDetail 而不是老接口 UserEntUsage：国际版是**美元**计费、积分恒 0
// （2026-10-15 实测 is_dollar_usage_billing=true、basic_usage_limit=1、basic_usage_amount=0.00059），
// 老接口把国际号的额度一律读成 0，面板就显示成「无额度」——那不是上游的真实状态。
func (s *Scheduler) entUsageOf(uid string, a *auth.Auth) (upstream.EntUsage, error) {
	// 用带到期的口径：面板「到期」列与「积分到期提醒」都读 pool 里的 expire，
	// 而余额接口本身不返回到期时间（见 upstream.UserEntUsageDetailWithExpiry 的说明）。
	u, err := s.cfg.Upstream.UserEntUsageDetailWithExpiry(a)
	if err != nil {
		// 401 凭证失效 / 403 账号被上游禁用：周期刷新也要立即禁用账号。
		s.noteAuthFailure(uid, err)
		return u, err
	}
	// 到期时刻与每日/永久拆分已由 UserEntUsageDetail 一并算好：
	// v1 有 earliestBatchExpiry；v1 403 时走 QuotaBuckets（v2 流水）补两桶与到期。
	// v2 流水也 403（BucketsKnown=false）时保留上一份桶快照，不能拿 0 把拆分抹掉。
	if !u.BucketsKnown {
		if prev, ok := s.cfg.Pool.Status(uid); ok {
			u.Daily, u.DailyToday, u.Monthly, u.Reward, u.Topup = prev.Daily, prev.DailyToday, prev.Monthly, prev.Reward, prev.Topup
			u.DailyTodayKnown = prev.DailyTodayKnown
		}
	}
	s.cfg.Pool.SetBalance(uid, pool.Balance{
		Unit: u.Unit, Remain: u.Remain, Total: u.Total,
		Daily: u.Daily, DailyToday: u.DailyToday,
		Monthly: u.Monthly, Reward: u.Reward, Topup: u.Topup,
		Chargeable: u.Chargeable, ChargeableKnown: u.ChargeableKnown,
		BucketsExact: u.BucketsExact, DailyTodayKnown: u.DailyTodayKnown,
		TopupFrozen: u.TopupFrozen, FrozenTopup: u.FrozenTopup,
		EnterpriseReserved: u.EnterpriseReserved, EnterpriseTopup: u.EnterpriseTopup,
		ExtrasKnown: u.ExtrasKnown,
		OwnerType:   u.OwnerType, OwnerID: u.OwnerID, OwnerMismatch: u.OwnerMismatch,
		UsedUSD: u.UsedUSD, LimitUSD: u.LimitUSD,
	}, u.Expire)
	s.cfg.Pool.SetExpireCredits(uid, u.ExpirePoints)
	// 余额查询顺手带回了 daily_point_claim（每日积分领取状态），落盘保存。
	if serr := a.SaveAtomic(); serr != nil {
		log.Printf("[balance] %s 余额快照落盘失败: %v", uid, serr)
	}
	return u, nil
}

// RunBalanceRefresh 刷新全部账号的积分与到期时间；返回查询失败的账号数。
//
// 只读余额，不刷 token、**不解冻**。"余额 > 0 就解冻"套到周期刷新上会让熔断/降权/
// 计划冷却每 5 分钟被清一次，等于这些机制不存在。
func (s *Scheduler) RunBalanceRefresh() int {
	run := s.RunBalanceRefreshPaced(s.Pace())
	return len(run.Failed)
}

// BalanceRun 一次全池刷新的结果。
type BalanceRun struct {
	Total   int
	OK      int
	Failed  []string // 失败的 uid，按失败先后
	Aborted string   // 非空 = 因连败提前中止（值是原因）
}

// RunBalanceRefreshPaced 按给定节奏刷一遍全池，返回统计。
//
// 节奏（并发数 + 号间随机间隔）来自配置，面板的串行队列也用同一个 Pace，
// 两条链路打的是同一个余额接口。默认串行 + 1~2 秒：全池瞬间连发几十个余额请求
// 会被网关按频率拦成 403（实测 52 个号连查后 balance/setting_info 同时 403 一段时间）。
//
// 并发 > 1 时，每**启动**一个号前等一个随机间隔，所以是「平均每 gap 秒发出一个请求」，
// 同时在途的请求数被 Concurrency 卡住——高并发 + 大间隔是「批量发出、慢慢等结果」，
// 不是「一口气全发」。
func (s *Scheduler) RunBalanceRefreshPaced(pace Pace) BalanceRun {
	pace = pace.Normalize()
	type job struct {
		uid string
		a   *auth.Auth
	}
	jobs := make([]job, 0, 64)
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		// 200109 风控锁冷却中的号不做余额探测：任何请求都可能被上游记成异常调用，
		// 静默等冷却结束再恢复。
		if st.Cooling && (st.Reason == "risk_lock" || st.Reason == "model_restricted") {
			continue
		}
		if a := s.cfg.Pool.AuthByUID(st.UID); a != nil {
			jobs = append(jobs, job{uid: st.UID, a: a})
		}
	}

	var (
		mu     sync.Mutex
		streak int
		stop   bool
		result = BalanceRun{Total: len(jobs)}
	)
	// 连败即停：403 连片出现时，再发只会把风控窗口撑长。周期刷新没人看着，
	// 不能像面板按钮那样中止了就等用户处理——这里直接提前收尾，下一轮照常。
	// 阈值与面板队列同一口径（8 × 并发）。
	limit := 8 * pace.Concurrency
	// sem 是「在途名额」：拿不到就在这等着，拿到之后再去等间隔——
	// 这样无论账号多少，同时在途数都不会超过 Concurrency。
	sem := make(chan struct{}, pace.Concurrency)
	var wg sync.WaitGroup
	for i, j := range jobs {
		if i > 0 {
			gap := pace.Gap()
			if gap > 0 {
				time.Sleep(gap)
			}
		}
		mu.Lock()
		stopped := stop
		mu.Unlock()
		if stopped {
			break
		}
		// 名额满就等在这里：等在途请求结束，或本轮被判定中止。
		// 不要在名额满时用「i-- 重试」——那会把 index 改错，账号顺序就乱了。
		sem <- struct{}{}
		mu.Lock()
		stopped = stop
		mu.Unlock()
		if stopped {
			break
		}
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			defer func() { <-sem }()
			_, err := s.entUsageOf(j.uid, j.a)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				result.Failed = append(result.Failed, j.uid)
				streak++
				if streak >= limit {
					stop = true
					result.Aborted = fmt.Sprintf("连续 %d 个账号查询失败（疑似频率风控），提前停止", streak)
				}
				return
			}
			result.OK++
			streak = 0
		}(j)
	}
	wg.Wait()
	if len(result.Failed) > 0 {
		log.Printf("balance refresh: %d/%d 个账号查询失败（并发 %d，间隔 %.1f~%.1fs）%s",
			len(result.Failed), result.Total, pace.Concurrency,
			pace.GapMin.Seconds(), pace.GapMax.Seconds(), result.Aborted)
	}
	return result
}

func contains(hours []int, h int) bool {
	for _, v := range hours {
		if v == h {
			return true
		}
	}
	return false
}

// ErrRoundBusy 说明已经有一轮领取在跑：同一账号被两路同时送进 claim 就是秒级二次请求，
// 会延长上游 9074 的限流窗口（本文件反复强调的那条）。面板据此回 409 让用户稍等。
var ErrRoundBusy = errors.New("上一轮领取还在跑，稍等几秒再试")

// NewcomerGrant 是一笔一次性新手礼包的领取结果（面板如实回报用）。
// 一笔一次失败：Error 非空时 Granted 无意义，且账号上的「已问过」标记没落，
// 下一轮会自己重试。
type NewcomerGrant struct {
	UID     string `json:"uid,omitempty"` // 面板按号回报时填
	Key     string `json:"key"`           // desktop_login | mobile_login
	Granted bool   `json:"granted"`       // false = 上游说这个号早领过了
	Error   string `json:"error,omitempty"`
}

// claimNewcomerGrants 领两笔一次性新手礼包：桌面端 + 移动端，各 3000 分。
//
// 礼包必须独立成一步、不能挂在每日领取的成功路径上——旧流程常年在「already」短路，
// 礼包挂在成功路径上等于一辈子领不到（实测某号只有注册礼包 + 桌面端到账，移动端那
// 3000 从没被试过）。用账号上的「已问过」标记压住重复请求。
//
// skipDesktop 表示本轮已经打过桌面端那条端点（login/points/grant）：同一轮里再打一次就是秒级重复请求，
// 与「9074 风控时不要连着打」的口径冲突，所以跳过；下一轮标记若还没落就自然重试。
//
// force=true 先抹掉标记再问，给面板的手动领取用（显式点击不该被进程内标记拦下），
// 此时 skipDesktop 一并忽略。
func (s *Scheduler) claimNewcomerGrants(a *auth.Auth, force, skipDesktop bool) []NewcomerGrant {
	if force {
		a.ResetGrantMarks()
	}
	var out []NewcomerGrant
	if !a.DesktopGrantDone() && !(skipDesktop && !force) {
		granted, err := s.cfg.Upstream.ClaimDesktopGrant(a)
		switch {
		case err != nil:
			log.Printf("desktop-grant %s: %v", a.UID, err)
			s.noteAuthFailure(a.UID, err)
			out = append(out, NewcomerGrant{Key: "desktop_login", Error: err.Error()})
		default:
			a.MarkDesktopGrantDone(granted)
			// 落盘：否则重启后同一天还会对所有号再打一轮（风控来源）。
			if serr := a.SaveAtomic(); serr != nil {
				log.Printf("desktop-grant %s: 问询标记落盘失败: %v", a.UID, serr)
			}
			log.Printf("desktop-grant %s: granted=%v", a.UID, granted)
			out = append(out, NewcomerGrant{Key: "desktop_login", Granted: granted})
		}
	}
	if !a.MobileGrantDone() {
		granted, err := s.cfg.Upstream.ClaimMobileGrant(a)
		switch {
		case err != nil:
			log.Printf("mobile-grant %s: %v", a.UID, err)
			s.noteAuthFailure(a.UID, err)
			out = append(out, NewcomerGrant{Key: "mobile_login", Error: err.Error()})
		default:
			a.MarkMobileGrantDone(granted)
			if serr := a.SaveAtomic(); serr != nil {
				log.Printf("mobile-grant %s: 问询标记落盘失败: %v", a.UID, serr)
			}
			log.Printf("mobile-grant %s: granted=%v", a.UID, granted)
			out = append(out, NewcomerGrant{Key: "mobile_login", Granted: granted})
		}
	}
	return out
}

// ClaimNewcomerNow 领单个账号的一次性新手礼包（面板按钮，强制问上游）。
// 与全池领取共用单飞锁：上一轮领取还在跑时就别挤进去，返回 ErrRoundBusy 让面板提示稍等。
func (s *Scheduler) ClaimNewcomerNow(uid string) ([]NewcomerGrant, error) {
	if !s.grantLock.TryLock() {
		return nil, ErrRoundBusy
	}
	defer s.grantLock.Unlock()
	st, ok := s.cfg.Pool.Status(uid)
	if !ok {
		return nil, ErrNotFound
	}
	if st.Disabled {
		return nil, ErrDisabled
	}
	a := s.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return nil, ErrNotFound
	}
	grants := s.claimNewcomerGrants(a, true, false)
	for i := range grants {
		grants[i].UID = uid
	}
	return grants, nil
}

// RunNewcomerNow 对全池领一遍一次性新手礼包（面板按钮）。禁用的跳过。
//
// 与单号领取共用单飞锁 + 号间 3~6s 随机间隔：全池一次点下去就是 2×N 个请求
// 连打同一批上游端点，那正是 9074 的成因。
func (s *Scheduler) RunNewcomerNow() ([]NewcomerGrant, error) {
	if !s.grantLock.TryLock() {
		return nil, ErrRoundBusy
	}
	defer s.grantLock.Unlock()
	out := []NewcomerGrant{}
	first := true
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		if !first {
			time.Sleep(3*time.Second + time.Duration(rand.Int64N(int64(3*time.Second)+1)))
		}
		first = false
		for _, g := range s.claimNewcomerGrants(a, true, false) {
			g.UID = st.UID
			out = append(out, g)
		}
	}
	return out, nil
}

// passwordRenewSkew 密码续期窗口：token 剩余不足这么久（或已过期）就用保存的密码重新登录换新票。
const passwordRenewSkew = 7 * 24 * time.Hour

// runPasswordRenewLoop 每小时扫一次：有保存密码、且 token 快到期/已过期的账号用密码登录续期；
// 同时给还没有保存密码、token 仍有效的账号自动初始化密码（设随机密码 → 立即密码登录换新票）。
// IAM token 30 天固定有效期、无 refresh（旧 refresh 对 IAM 是空操作），这是唯一的自动续期路径。
func (s *Scheduler) runPasswordRenewLoop(ctx context.Context) {
	// 启动后先扫一遍（有快到期/已过期的号立即续期，没密码的号补设），之后每小时一次。
	s.RunPasswordRenew()
	s.RunAutoPasswordInit()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.RunPasswordRenew()
			s.RunAutoPasswordInit()
		}
	}
}

// RunAutoPasswordInit 扫全池：给**还没有保存密码**且 token 仍有效（未过期）的账号自动初始化
// 密码 —— 与面板单号「设密码续期」同一条协议：随机密码 → PUT password/set → 马上密码登录
// 换新票 → 写回 auths/{uid}.json 的 password 字段（0600）。
//
// 为什么放在调度器而不是只在入池处：入池自动设密码可能因网络抖动/当时的礼包锁失败，
// 或老账号本来就没设过；每小时扫一遍兜底，直到每个号都有保存密码。串行 + 号间 150ms，
// 避免同时在途打 IAM 域（上游对高频请求会 403/429）。
//
// 返回 (新设密码数, 跳过数, 失败数)。
func (s *Scheduler) RunAutoPasswordInit() (set, skipped, failed int) {
	if s.cfg.Pool == nil || s.cfg.Upstream == nil {
		return 0, 0, 0
	}
	now := time.Now().UnixMilli()
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			skipped++
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			skipped++
			continue
		}
		if a.PasswordValue() != "" {
			skipped++
			continue
		}
		phone, nation := a.PhoneValue()
		if strings.TrimSpace(phone) == "" {
			skipped++
			continue
		}
		if exp := a.ExpiresAtValue(); exp > 0 && exp < now {
			skipped++
			continue
		}
		pw, err := randomPasswordForInit()
		if err != nil {
			failed++
			continue
		}
		if err := s.cfg.Upstream.SetPassword(a, pw); err != nil {
			if errors.Is(err, upstream.ErrPasswordAlreadySet) {
				// 上游已有密码但本地没保存：只能等人工「填写密码」，不算失败。
				// 记一次日志即可（面板密码列已显示「未设置」提示需人工填）。
				log.Printf("[auto-pass] uid=%s 上游已设过密码，无法自动重设（需人工「填写密码」）", st.UID)
				skipped++
				continue
			}
			if errors.Is(err, upstream.ErrPasswordInvalid) {
				// 极端：上游把设密码的 401 错判成密码无效；按失败处理但不算风控。
				failed++
				log.Printf("[auto-pass] 设密码被拒 uid=%s: %v", st.UID, err)
				continue
			}
			s.noteAuthFailure(st.UID, err)
			failed++
			log.Printf("[auto-pass] 设密码失败 uid=%s: %v", st.UID, err)
			time.Sleep(400 * time.Millisecond) // 轻退避，不连环打
			continue
		}
		// 设密码后旧 token 立刻失效，必须马上密码登录换新票并保存密码。
		fresh, err := s.cfg.Upstream.LoginWithPassword(nation, phone, pw)
		if err != nil {
			failed++
			log.Printf("[auto-pass] 设密码后密码登录失败 uid=%s（密码=%s）: %v", st.UID, pw, err)
			continue
		}
		if !a.SameAccount(fresh) {
			failed++
			log.Printf("[auto-pass] 密码登录返回了不同账号 uid=%s", st.UID)
			continue
		}
		a.SetTokens(fresh.JWT(), fresh.JWT(), fresh.ExpiresAtValue())
		a.SetPasswordValue(pw)
		if err := a.SaveAtomic(); err != nil {
			failed++
			log.Printf("[auto-pass] 密码落盘失败 uid=%s: %v", st.UID, err)
			continue
		}
		s.cfg.Pool.ClearSessionDead(st.UID)
		if cur, ok := s.cfg.Pool.Status(st.UID); ok && cur.Disabled {
			s.cfg.Pool.Enable(st.UID)
		}
		set++
		log.Printf("[auto-pass] 新号自动设密码并续期 uid=%s 到期=%s", st.UID,
			time.Unix(a.ExpiresAtValue()/1000, 0).Format("2006-01-02 15:04"))
		time.Sleep(150 * time.Millisecond)
	}
	if set > 0 || failed > 0 {
		log.Printf("[auto-pass] 本轮自动设密码：新设 %d，跳过 %d，失败 %d", set, skipped, failed)
	}
	return set, skipped, failed
}

// randomPasswordForInit 生成满足上游密码策略的随机密码（8-32 位、含大小写/数字/符号）。
// 与 panel.genPassword 同格式（Xhx-<8hex>-Aa9）：长度 16，大小写数字齐全。
func randomPasswordForInit() (string, error) {
	var b [4]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		return "", err
	}
	return "Xhx-" + hex.EncodeToString(b[:]) + "-Aa9", nil
}

// RunPasswordRenew 扫全池：有保存密码且 token 剩余 < passwordRenewSkew 的账号，密码登录换新票。
// 返回 (续期成功数, 失败数)。
func (s *Scheduler) RunPasswordRenew() (int, int) {
	if s.cfg.Pool == nil || s.cfg.Upstream == nil {
		return 0, 0
	}
	now := time.Now().UnixMilli()
	renewed, failed := 0, 0
	for _, st := range s.cfg.Pool.List() {
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		pw := a.PasswordValue()
		// 改密成功但换票失败的中间态：上游新密码在 PasswordPending，旧 token 已被吊销，
		// 必须用 pending 登录恢复（不等到期也立刻修）。
		if pend := a.PasswordPendingValue(); pend != "" {
			pw = pend
		}
		if pw == "" {
			continue
		}
		if exp := a.ExpiresAtValue(); exp > 0 && exp > now+passwordRenewSkew.Milliseconds() && a.PasswordPendingValue() == "" {
			continue
		}
		phone, nation := a.PhoneValue()
		if strings.TrimSpace(phone) == "" {
			continue
		}
		fresh, err := s.cfg.Upstream.LoginWithPassword(nation, phone, pw)
		if err != nil {
			failed++
			log.Printf("[renew] 密码续期失败 uid=%s: %v", st.UID, err)
			continue
		}
		if !a.SameAccount(fresh) {
			failed++
			log.Printf("[renew] 密码续期返回了不同账号 uid=%s", st.UID)
			continue
		}
		a.SetTokens(fresh.JWT(), fresh.JWT(), fresh.ExpiresAtValue())
		if pend := a.PasswordPendingValue(); pend != "" {
			a.SetPasswordValue(pend)
		}
		a.ClearPasswordPending()
		a.ClearPasswordMismatch()
		if err := a.SaveAtomic(); err != nil {
			failed++
			log.Printf("[renew] 密码续期落盘失败 uid=%s: %v", st.UID, err)
			continue
		}
		s.cfg.Pool.ClearSessionDead(st.UID)
		if cur, ok := s.cfg.Pool.Status(st.UID); ok && cur.Disabled {
			s.cfg.Pool.Enable(st.UID)
		}
		renewed++
		log.Printf("[renew] 密码续期成功 uid=%s 到期=%s", st.UID, time.Unix(a.ExpiresAtValue()/1000, 0).Format("2006-01-02 15:04"))
	}
	return renewed, failed
}

// noteAuthFailure 账号级鉴权失败的统一处置（周期任务共用）：
//   - ErrSessionDead（401 凭证失效）→ 立即禁用本地账号；
//   - ErrAccountDisabled（403 platform account unavailable，账号被上游禁用）→ 立即禁用。
func (s *Scheduler) noteAuthFailure(uid string, err error) {
	var ue *upstream.Error
	if !errors.As(err, &ue) {
		return
	}
	switch ue.Kind {
	case upstream.ErrSessionDead:
		if s.cfg.Pool.NoteSessionDead(uid) {
			log.Printf("refresh %s: session 失效（401 凭证失效）— 禁用", uid)
		}
	case upstream.ErrAccountDisabled:
		s.cfg.Pool.Disable(uid, "platform account unavailable")
		log.Printf("%s: 上游已禁用账号（platform account unavailable）— 禁用", uid)
	case upstream.ErrRiskLock:
		s.cfg.Pool.CooldownRisk(uid)
		log.Printf("%s: 200109 账号级风控锁 — 长冷却", uid)
	case upstream.ErrAccountRestricted:
		if s.cfg.Pool.CooldownModelRestricted(uid) {
			log.Printf("%s: 200114 连续受限 — 已自动禁用", uid)
		} else {
			log.Printf("%s: 200114 无权访问模型服务 — 冷却 6h", uid)
		}
	}
}

// RunRefreshNow 立即对所有账号刷新 token（保活：不看剩余有效期，每天无条件刷一遍）。
//
// 为什么不按 RefreshSkew 只刷快过期的：access token 活 14 天，按「过期前 24h」刷等于
// refresh token 链十天半个月没人碰；上游一旦让它过期就只能重登（掉线）。
// session 失效（401 凭证失效）见到即禁用；成功续期/密码登录会重新启用。
func (s *Scheduler) RunRefreshNow() {
	// 单飞：保活不该被两路同时跑（同一账号两次 ExchangeToken 会互相轮换掉票）。
	if !s.refreshLock.TryLock() {
		log.Printf("[keepalive] 上一轮还在跑，跳过这一轮")
		return
	}
	defer s.refreshLock.Unlock()
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		if st.Cooling && (st.Reason == "risk_lock" || st.Reason == "model_restricted") {
			continue // 风控/模型受限冷却中不打扰上游
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.RefreshTokenValue() == "" {
			continue
		}
		if err := s.cfg.Upstream.RefreshToken(a); err != nil {
			log.Printf("refresh %s: %v", st.UID, err)
			s.noteAuthFailure(st.UID, err)
			continue
		}
		s.cfg.Pool.ClearSessionDead(st.UID)
		if err := a.SaveAtomic(); err != nil {
			log.Printf("refresh %s save: %v", st.UID, err)
		}
	}
}
