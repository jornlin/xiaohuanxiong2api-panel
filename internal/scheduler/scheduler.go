// Package scheduler 定时任务：每日签到 + token 保活 + 周期余额刷新。
// 签到成功后重新查积分，积分 > 0 的冷却账号自动解冻（只在这一条路径上解冻，见
// RunBalanceRefresh 的说明）。
package scheduler

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/url"
	"slices"
	"sort"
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

	CheckinHours   []int // 每日签到时点，默认 [9]
	KeepaliveHours []int // token 保活时点，默认 [3]

	CheckinEnabled   bool // 默认 true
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

// 面板签到可辨识的账号状态。
var (
	ErrNotFound = errors.New("account not found")
	ErrDisabled = errors.New("account disabled")
)

// Scheduler 调度器。
type Scheduler struct {
	cfg Config
	mu  sync.RWMutex
	// wake 排程变更广播：ApplySchedule 关掉旧 chan 并换一个新的，所有等待者同时醒来。
	// 不用「带缓冲的 chan + 非阻塞发」：主循环、余额循环、补签循环三处都在等它，
	// 单 token 会被其中一个抢走、另两个白等一轮（实测第二次保存没有重排）。
	wakeMu sync.Mutex
	wakeCh chan struct{}
	// checkinLock / refreshLock 单飞锁：整点时点、每小时补签 ticker、面板按钮、启动补跑
	// 都可能同时进来。同一账号被两路送进 claim = 秒级二次 claim，而上游原注释说
	// 「秒级内的第二次 claim 会延长限流窗口」——所以同一任务同时只允许一轮。
	checkinLock sync.Mutex
	refreshLock sync.Mutex
	// balanceEpoch 每次「余额刷新设置被改」时 +1：余额循环看到它变了就把本轮计时器归零
	// （4 小时间隔改完还等满 4 小时才生效，是这条任务最容易踩的坑）。
	balanceEpoch atomic.Uint64
}

// New 构建。
func New(cfg Config) *Scheduler {
	if len(cfg.CheckinHours) == 0 {
		cfg.CheckinHours = []int{9}
	}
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
func (s *Scheduler) ApplySchedule(checkinEnabled bool, checkinHours []int,
	keepaliveEnabled bool, keepaliveHours []int, balanceInterval time.Duration,
	pace Pace, force bool) {
	s.mu.Lock()
	s.cfg.CheckinEnabled = checkinEnabled
	s.cfg.CheckinHours = append([]int(nil), checkinHours...)
	s.cfg.KeepaliveEnabled = keepaliveEnabled
	s.cfg.KeepaliveHours = append([]int(nil), keepaliveHours...)
	intervalChanged := s.cfg.BalanceRefreshInterval != balanceInterval
	s.cfg.BalanceRefreshInterval = balanceInterval
	s.cfg.BalancePace = pace.Normalize()
	// force 只在「用户本次确实改了余额刷新相关设置」时为 true（由 cmd/server 判定），
	// 用来让下一轮计时从现在开始重新算。只是改了签到时点时不 force，否则余额刷新会被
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

// allHours 当前启用的全部触发时点（两个任务都关掉时为空 → 主循环无事可做）。
func (s *Scheduler) allHours() []int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []int
	if s.cfg.CheckinEnabled {
		out = append(out, s.cfg.CheckinHours...)
	}
	if s.cfg.KeepaliveEnabled {
		out = append(out, s.cfg.KeepaliveHours...)
	}
	return out
}

// Status 排程现状：面板显示「下次签到/保活几点」。时点是本地小时，关掉的任务不排。
type Status struct {
	CheckinEnabled     bool   `json:"checkin_enabled"`
	CheckinHours       []int  `json:"checkin_hours"`
	CheckinNext        string `json:"checkin_next,omitempty"` // RFC3339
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
		CheckinEnabled:     s.cfg.CheckinEnabled,
		CheckinHours:       s.cfg.CheckinHours,
		KeepaliveEnabled:   s.cfg.KeepaliveEnabled,
		KeepaliveHours:     s.cfg.KeepaliveHours,
		BalanceIntervalSec: int(s.cfg.BalanceRefreshInterval / time.Second),
	}
	if st.CheckinEnabled {
		if t := nextFire(now, s.cfg.CheckinHours); !t.IsZero() {
			st.CheckinNext = t.Format(time.RFC3339)
		}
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

// Run 主循环，阻塞直到 ctx 取消；余额刷新与补签扫描各起一条循环（周期与整点无关）。
//
// 排程可以热改（ApplySchedule 关旧 wakeCh 换代 → 下面的 <-wake 立刻返回）：收到就丢掉旧计划、
// 按新排程重算下一次时点。wake 每轮都要重新取（wakeup()），否则换代后等的还是已关闭的旧 chan。
// 注意 next 从**上一个计划时点**推进而不是每轮 time.Now()：任务耗时跨过相邻两档时点时，
// 用墙上时间重算会看到「下一档已经过去」直接跳到次日，把中间那档静默吞掉。
func (s *Scheduler) Run(ctx context.Context) {
	go s.runBalanceLoop(ctx)
	go s.runCheckinRetryLoop(ctx)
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
			// 两个任务都关了：没有时点要等，躺到退出或排程被改成有任务为止。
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
				ci, ch := s.cfg.CheckinEnabled, append([]int(nil), s.cfg.CheckinHours...)
				ka, kh := s.cfg.KeepaliveEnabled, append([]int(nil), s.cfg.KeepaliveHours...)
				s.mu.RUnlock()
				// 分开报两个任务：hours 是两者合并后的集合，混在一起看不出哪个任务在几点。
				log.Printf("[schedule] 排程已热更新：签到=%v 时点%v，保活=%v 时点%v，下次触发 %s",
					ci, ch, ka, kh, next.Format("2006-01-02 15:04"))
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
			doCheckin := s.cfg.CheckinEnabled && contains(s.cfg.CheckinHours, h)
			doKeepalive := s.cfg.KeepaliveEnabled && contains(s.cfg.KeepaliveHours, h)
			s.mu.RUnlock()
			if doCheckin {
				s.RunCheckinNow()
			}
			if doKeepalive {
				s.RunRefreshNow()
			}
		}
	}
}

// checkinRefreshSkew 签到前预刷新窗口：access token 剩不到这么久就先换一张。
const checkinRefreshSkew = 2 * time.Hour

// dailyGrantStaleAfter 「每日积分已停发」的判定窗口：最近一次 daily_grant 超过
// 这么多天没再出现，就认为上游不再给这个号发每日积分，签到轮次直接 skipped。
//
// 实测 2026-11-19：一批老号的最后一次 daily_grant 停在 11-12，之后每天都没有；
// 老逻辑（有历史就判「复核未通过」）会让它们每轮签到失败并记 5 分钟冷却，
// 面板长期挂着一片「签到冷却」——那不是账号在冷却，是规则没跟上上游。
const dailyGrantStaleAfter = 3 * 24 * time.Hour

// checkinGap / checkinGapJitter 多账号签到之间的间隔（基准 + 0..jitter 抖动）。
// 上游按设备/时段限流，背靠背连签容易吃到 9074「当前参与用户太多」——star620/TraeTools
// 用的是同一手（账号间 3~6s 随机间隔）。三条号也就多花 ~10s，且这是小时级任务。
// 变量而非常量：测试要把它置 0，不然每条用例白等十几秒。
var checkinGap, checkinGapJitter = 3 * time.Second, 3 * time.Second

// checkinPace 两个账号之间该等多久；<=0 表示不等（测试）。
func checkinPace() time.Duration {
	if checkinGap <= 0 {
		return 0
	}
	d := checkinGap
	if checkinGapJitter > 0 {
		d += time.Duration(rand.Int64N(int64(checkinGapJitter)))
	}
	return d
}

// isSessionDead 上游判定的「凭证失效」（401/1001 家族）：签到路径据此换票重试一次。
func isSessionDead(err error) bool {
	var ue *upstream.Error
	return errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead
}

// checkinRetryInterval 补签扫描间隔。
//
// 上游 claim 的 9074（「当前参与用户太多」）此前误判为纯时段性拥塞；2026-10-02 实测：
// 零星设备头会被系统性拒绝（三天 ~150 次全灭），完整客户端伪装头（headers.go ug 族）
// 修复后一次通过。每小时重扫保留作波动保险。
// 变量而非常量只为测试能把它调小。
var checkinRetryInterval = time.Hour

// runCheckinRetryLoop 当天补签：每小时扫一遍，没签上的账号在下一个整点还有机会。
//
// 反复扫是安全的：CheckinUID 先查 status，已签的账号直接跳过（幂等），签到域冷却中的账号
// 也会被 byUrgency 跳过——上游拥塞时不会退化成连打。
// 「进程起来先扫一遍」不在这里做：`catchUpCheckin` 已经负责启动补跑，重复调用会对上游连打两次。
// ponytail: 固定 1 小时。要更密/更疏就把它做成配置项。
func (s *Scheduler) runCheckinRetryLoop(ctx context.Context) {
	// 签到这个任务被关掉时也留在这条循环里等（wake 会把它叫醒）：否则面板打开签到后
	// 补签扫描要等到重启才出现。
	for {
		wake := s.wakeup()
		s.mu.RLock()
		on := s.cfg.CheckinEnabled
		s.mu.RUnlock()
		if !on {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}
			continue
		}
		t := time.NewTimer(checkinRetryInterval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-wake:
			t.Stop()
		case <-t.C:
			s.RunCheckinNow()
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
// 与签到的区别：只读余额，不刷 token、**不解冻**。"余额 > 0 就解冻"是签到那一步的语义
// （用户手动签到就是为了解冻），套到周期刷新上会让熔断/降权/计划冷却每 5 分钟被清一次，
// 等于这些机制不存在。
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

// RunCheckinNow 立即对所有账号执行签到 + 积分刷新 + 解冻。
// 冷却中的账号也参与（签到就是为了解冻它们）；禁用的跳过。
//
// 返回逐账号结果（面板据此回报「本次 +N 分 / 已签 / 失败原因」）与失败列表（日志与 HTTP 状态码用）。
func (s *Scheduler) RunCheckinNow() ([]CheckinResult, []error) {
	return s.runCheckinNow(false)
}

// RunCheckinNowManual 面板「全部签到」：用户显式点击，强制重问礼包端点。
// 自动轮次（整点/补签/启动补跑）不重置限频标记——两轮/天各问一次已经足够，
// 桌面 grant 是网关最敏感的端点，重复问会把风控打出来。
func (s *Scheduler) RunCheckinNowManual() ([]CheckinResult, []error) {
	return s.runCheckinNow(true)
}

func (s *Scheduler) runCheckinNow(manual bool) ([]CheckinResult, []error) {
	// 单飞：整点、补签 ticker、面板按钮、启动补跑四路并发时只放一轮进来。
	if !s.checkinLock.TryLock() {
		log.Printf("[checkin] 上一轮还在跑，跳过这一轮")
		return nil, nil
	}
	defer s.checkinLock.Unlock()
	results := []CheckinResult{} // 非 nil：面板拿到的是 [] 而不是 null
	var errs []error
	for i, uid := range s.byUrgency() {
		if i > 0 {
			time.Sleep(checkinPace()) // 第一个不等；最后一个签完也不用再等
		}
		if manual {
			// 面板「全部签到」是用户主动点击：清掉当天限频标记，未领成功的礼包重问一次
			// （已领的号有 Granted 终态，不会重复打上游）。
			if a := s.cfg.Pool.AuthByUID(uid); a != nil {
				a.ResetGrantMarks()
			}
		}
		res, err := s.CheckinUID(uid)
		results = append(results, res)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", uid, err))
		}
	}
	return results, errs
}

// byUrgency 探一轮余额，按最早到期时间升序返回待签 uid；无到期信息的排最后。
// 探失败不剔除账号（仍要去签，失败原因由 CheckinUID 报出来），只是没有紧迫度信息。
// ponytail: 每账号多一次只读探询换准确排序；号多了改成复用上一轮落盘的 expire。
func (s *Scheduler) byUrgency() []string {
	type row struct {
		uid    string
		expire int64
	}
	rows := make([]row, 0)
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		// 签到域冷却中的账号跳过本轮：上游拥塞时反复重试只会更堵。
		if s.cfg.Pool.CheckinCooling(st.UID) {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		// 签到只依赖 access_token（v1.1.0 凭证可能没有 refresh_token——CheckinUID
		// 已放开前置否决，这里同步别再按票筛掉，否则自动签到永远排不进该号）。
		// 所有号都要进签到队列：小浣熊的每日积分发放对所有账号一致（
		// CheckinUID 会按「上游未开」如实跳过，而不是这里直接不排队）。
		//
		// 到期时间直接用池里的持久化快照（st.Expire），**不再逐号探一次余额**：
		// 原来这轮探询 + CheckinStatus + 收尾刷新 = 每号 3 次余额请求，37 个号
		// 一轮就是上百次，正是上游网关对 balance/setting_info 返回 403 的原因。
		rows = append(rows, row{uid: st.UID, expire: st.Expire})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i].expire, rows[j].expire
		if a == 0 {
			return false // 无到期信息排最后
		}
		if b == 0 {
			return true
		}
		return a < b
	})
	uids := make([]string, 0, len(rows))
	for _, r := range rows {
		uids = append(uids, r.uid)
	}
	return uids
}

// CheckinResult 单个账号的签到结果，给面板如实回报用：
// 用户签完得知道「本次拿了多少分」，而不是只看到一句「签到完成」。
type CheckinResult struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname,omitempty"`
	Status   string `json:"status"`            // ok | already | skipped（上游未开）| failed
	Credits  int64  `json:"credits,omitempty"` // 本次到账（仅 ok 非 0，取上游 status 告知的可领额度）
	Reason   string `json:"reason,omitempty"`  // 失败原因原文
	// Grants 是这一轮顺带结算的一次性新手礼包（各 3000 分）。**不计入 Credits**：
	// Credits 是每日签到的口径，礼包混进去会让面板把一次性收入报成当天签到收益。
	Grants []NewcomerGrant `json:"grants,omitempty"`
}

// saveCheckinPoints 把签到复核拿到的积分细分（每日/永久/领取状态）落盘。
// 只在明细已获取时写：签到本身不依赖它，写盘失败只记日志。
func (s *Scheduler) saveCheckinPoints(a *auth.Auth, uid string) {
	if a == nil || a.PointsAt == "" {
		return
	}
	if serr := a.SaveAtomic(); serr != nil {
		log.Printf("checkin points %s: 积分明细落盘失败: %v", uid, serr)
	}
}

// CheckinUID 签到并按剩余积分解冻单个账号。禁用返回 ErrDisabled。
// 返回的 CheckinResult 说明这次到底发生了什么（含本次拿到的积分），错误路径同样带结果。
func (s *Scheduler) CheckinUID(uid string) (CheckinResult, error) {
	res := CheckinResult{UID: uid}
	st, ok := s.cfg.Pool.Status(uid)
	if !ok {
		return res, ErrNotFound
	}
	res.Nickname = st.Nickname
	if st.Disabled {
		return res, ErrDisabled
	}
	a := s.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return res, ErrNotFound
	}
	// 没有 refresh_token 不再一票否决：v1.1.0 的 box-agent 凭证只有 access_token
	// （实测 auth.json 不再落 refresh），签到/查询本身用 access_token 就够。
	// 预刷新逻辑自己会跳过未到期票；真到期又无票时，RefreshTokenIfNeeded 报错、
	// 后面 status 调用如实暴露「请重新登录」，不在这里提前拦。
	// 每日 300 分是「首次 web 会话 setting_info」惰性入账（2026-11-20 实测，流水
	// client_type=web、grant_at=当天 00:00）；CheckinStatus 以流水里当天有无
	// daily_grant 为准。桌面会话的 setting_info 会被网关 403，见 EnsureWebSession。
	// 签到前把 access token 换新的：9 点签到离上一次保活（凌晨 3 点）有段距离，拿一张
	// 已过期的票只会白跑一轮（照 wild-work：2h 内到期就先刷）。刷失败不在这里报错——真有
	// 问题会让下面的 status 调用如实暴露，那条错误信息比「刷新失败」更贴题。
	// 但**真刷了就得落盘**：上游此时已轮换 refreshToken，盘上留旧票的话，进程在下次成功
	// 刷新前重启 → 该号被判 session 失效并自动禁用（要人工重登）。
	if refreshed, err := s.cfg.Upstream.RefreshTokenIfNeeded(a, checkinRefreshSkew); err != nil {
		log.Printf("checkin refresh %s: %v", uid, err)
	} else if refreshed {
		if serr := a.SaveAtomic(); serr != nil {
			log.Printf("checkin refresh %s: 新票落盘失败: %v", uid, serr)
		}
	}
	checkinStarted := time.Now()
	cst, serr := s.cfg.Upstream.CheckinStatus(a)
	checkedIn, reward, enable := cst.CheckedIn, cst.Credits, cst.Enable
	// 收尾落池用的余额：默认复用签到前的状态查询，复核拿到更新的快照时覆盖。
	finalCredits, finalKnown := cst.Credits, cst.CreditsKnown
	// 每日 300 分是「首次 web 会话 setting_info」惰性入账的（见 EnsureWebSession）。
	// 未签到时先触发一次，再重查流水；这是签到能否真正到账的关键一步。
	var triggeredPoints int64
	// 今日 daily_grant 是刚刚（10 分钟内）才入账的 → 这就是本次签到触发的，
	// 面板应按「+300」回报，而不是冷冰冰的「已签」。
	// 只认「本次调用开始之后」入账的：避免同一笔 300 分在 10 分钟内被
	// 多次手动点击重复报成 +300，也避免把用户浏览器触发的入账算到面板头上。
	// created_at 是服务器时间，留 2s 时钟容差。
	if serr == nil && checkedIn && cst.TodayPoints > 0 && !cst.TodayGrantAt.IsZero() &&
		cst.TodayGrantAt.After(checkinStarted.Add(-2*time.Second)) &&
		time.Since(cst.TodayGrantAt) < 10*time.Minute {
		triggeredPoints = cst.TodayPoints
	}
	if serr == nil && !checkedIn && enable {
		refreshed, _, gerr := s.cfg.Upstream.EnsureWebSession(a)
		// refresh_token 一旦轮换就必须落盘——即使后面的 setting_info 重试失败。
		if refreshed {
			if serr := a.SaveAtomic(); serr != nil {
				log.Printf("checkin web session %s: 新票落盘失败: %v", uid, serr)
			}
		}
		if gerr != nil {
			log.Printf("checkin web session %s: %v", uid, gerr)
		} else if cst2, err2 := s.cfg.Upstream.CheckinStatus(a); err2 == nil {
			cst = cst2
			checkedIn, reward, enable = cst.CheckedIn, cst.Credits, cst.Enable
			finalCredits, finalKnown = cst.Credits, cst.CreditsKnown
			// 复核成功才按流水里的真实入账额回报；popup 里可能混着 3000 分礼包，
			// 不能用它当「本次签到收益」。
			if cst.TodayGrantAt.After(checkinStarted.Add(-2 * time.Second)) {
				triggeredPoints = cst.TodayPoints
			}
			log.Printf("checkin %s: web setting_info 触发每日积分（今日已入账 %d）", uid, cst.TodayPoints)
		}
	}
	// token 被别处轮换/提前吊销 → status 报 session 失效：换一张新票再查一次，别把
	// 「票过期」记成签到失败（这条只重试一次，重试前必须真的换到了新票）。
	if isSessionDead(serr) {
		if rerr := s.cfg.Upstream.RefreshToken(a); rerr != nil {
			log.Printf("checkin token refresh %s: %v", uid, rerr)
		} else {
			// RefreshToken 一定轮换了票，同样必须落盘（理由同上）。
			if serr := a.SaveAtomic(); serr != nil {
				log.Printf("checkin token refresh %s: 新票落盘失败: %v", uid, serr)
			}
			if cst, serr = s.cfg.Upstream.CheckinStatus(a); serr == nil {
				checkedIn, reward, enable = cst.CheckedIn, cst.Credits, cst.Enable
				log.Printf("checkin status %s: status ok after token refresh", uid)
			}
		}
	}
	var checkinErr error
	var desktopGrant *NewcomerGrant
	// desktopTried：本轮 default 分支已经打过桌面端那条端点（每日领取与礼包同一条）。
	// 打了就不再在同一轮里补打一次——秒级重复请求正是上游风控盯的东西。
	desktopTried := false
	switch {
	case serr != nil:
		checkinErr = serr
		log.Printf("checkin status %s: %v", uid, serr)
	case cst.GrantErr != nil:
		// 流水接口不可用（v1 已废弃返回 403 / 网络抖动）：签到状态**未知**。
		// 不要判失败、不要记冷却——接口问题不该变成全池的「签到失败 + 冷却」循环
		// （2026-11-19 实测：13/15 个号因此每轮失败并反复冷却）。
		res.Status = "skipped"
		res.Reason = "签到状态查询失败（积分流水接口不可用）：" + cst.GrantErr.Error()
		log.Printf("checkin %s: skipped（流水查询失败：%v）", uid, cst.GrantErr)
	case checkedIn:
		res.Status = "already"
		log.Printf("checkin %s: already checked in", uid)
	case !enable:
		// 上游把签到关了这个账号（enable=false）：什么都没做，如实报出来。
		res.Status = "skipped"
		log.Printf("checkin %s: upstream disabled (enable=false)", uid)
	default:
		// 从未发过每日积分还要再分两种：当天新注册的号是 pending（上游 00:00 的批次
		// 今天还没轮到它），不是「未开通」。只在 ever=false 时查一次注册时间，老号
		// 不需要多打这一枪。
		//
		// 注意：**不要**因为「最近 N 天没发」就跳过领取。上游支持补发，而真正的触发
		// 动作是 web 会话 setting_info（见上面的 EnsureWebSession）；判定「停发」只能
		// 放在触发/领取之后，提前跳过等于把本来能补发的号直接放弃。
		if !cst.EverGranted {
			if created, ok := s.cfg.Upstream.UserCreatedAt(a); ok && sameDayShanghai(created, time.Now()) {
				res.Status = "pending"
				res.Reason = "上游今日尚未发放每日积分（" + created.In(shanghaiTZ).Format("2006-01-02 15:04") +
					" 注册的新号，首批在次日 00:00 发放）"
				log.Printf("checkin %s: pending（%s 注册的新号，等次日 00:00 首批每日积分）",
					uid, created.In(shanghaiTZ).Format("2006-01-02 15:04"))
			} else {
				res.Status = "skipped"
				res.Reason = "上游未给该账号开通每日积分（发放流水里没有 daily_grant），无需签到"
				log.Printf("checkin %s: skipped（从未有过 daily_grant）", uid)
			}
			break
		}
		var claimErr error
		// 桌面端那笔礼包就是被这次"每日登录领取"顺带领掉的：把结果留好，
		// 否则面板只会看到移动端那笔，看着像漏领。
		// granted=true 且 popup.source=daily 时，上游就是把当天/欠发的每日积分补上了。
		//
		// 每个号每天最多问一次：这个端点是网关风控最敏感的一条（一天几十上百次
		// 重复请求会换来 X-TT-System-Error: 3 的 403）。日期标记落盘，重启也不会重问。
		if !a.DesktopGrantDone() {
			desktopGrant, claimErr = s.claimWithRetry(a)
			desktopTried = true
			if claimErr == nil {
				a.MarkDesktopGrantDone(desktopGrant != nil && desktopGrant.Granted)
				if serr := a.SaveAtomic(); serr != nil {
					log.Printf("checkin claim %s: 问询标记落盘失败: %v", uid, serr)
				}
			}
			if claimErr == nil && desktopGrant != nil {
				log.Printf("checkin claim %s: granted=%v", uid, desktopGrant.Granted)
			}
		}
		switch {
		case claimErr == nil:
			// 交给下面的复核判定
		case errors.Is(claimErr, upstream.ErrCheckinAlready):
			// 9095「今日已签到」**不能**当「本账号已签」：上游这条信息是**设备维度**的，
			// 同一台设备可能已经替另一个账号签过（Trae2api-cn 原注释：只有 status 能定论）。
			// 只能以 status 复核定论（设备 ID 固定后不再“换指纹”，见 pool.EnsureDeviceIDFor）。
			log.Printf("checkin %s: claim 9095（上游设备维度已签）→ 以 status 复核", uid)
		default:
			checkinErr = claimErr
			log.Printf("checkin claim %s: %v", uid, claimErr)
			// 9074「当前参与用户太多」是设备维度限流。设备 ID 每号固定、不轮换，
			// 这里不立刻重试——秒级内第二次 claim 会延长限流窗口，交给补签扫描。
			_ = upstream.IsCheckinRateLimited(claimErr)
		}
		// 复核（claim 成功与 9095 两条路径都要走）：只有 status 说 checked_in 才算签上。
		// claim 回 code 0 不等于真签上（上游偶发只回执不落账）；9095 更是设备维度信息。
		if checkinErr == nil {
			vst, verr := s.cfg.Upstream.CheckinStatus(a)
			if verr != nil {
				checkinErr = fmt.Errorf("签到复核失败：%w", verr)
				log.Printf("checkin verify %s: %v", uid, verr)
			} else if vst.GrantErr != nil {
				// 复核同样依赖流水：查不到就别判失败（接口问题不是账号问题）。
				res.Status = "skipped"
				res.Reason = "签到复核跳过：积分流水接口不可用（" + vst.GrantErr.Error() + "）"
				log.Printf("checkin verify %s: skipped（流水查询失败：%v）", uid, vst.GrantErr)
			} else if !vst.CheckedIn {
				// 当天新注册的号：每日积分发放是上游 00:00 的定时任务，今天这批根本还没发，
				// bills 里不会有 daily_grant。这不是签到失败（claim 该拿的登录奖励已拿到），
				// 报 failed 还会给它记一次 5 分钟签到冷却、把面板刷成一脸错。
				if created, ok := s.cfg.Upstream.UserCreatedAt(a); ok && sameDayShanghai(created, time.Now()) {
					res.Status = "pending"
					res.Reason = "上游今日尚未发放每日积分（" + created.In(shanghaiTZ).Format("2006-01-02 15:04") +
						" 注册的新号，首批在次日 00:00 发放）"
					log.Printf("checkin %s: pending（%s 注册的新号，等次日 00:00 首批每日积分）",
						uid, created.In(shanghaiTZ).Format("2006-01-02 15:04"))
				} else if !vst.LastGrant.IsZero() && time.Since(vst.LastGrant) > dailyGrantStaleAfter {
					// 已经尝试过 grant（见上面的 default 分支），上游仍没补发：如实报
					// 「近期未发放」，但不记失败/冷却——这已经不是客户端能改变的状态。
					res.Status = "skipped"
					res.Reason = fmt.Sprintf("已尝试领取，但上游近期未再发放每日积分（最近一次 %s，已 %d 天）",
						vst.LastGrant.In(shanghaiTZ).Format("2006-01-02"), int(time.Since(vst.LastGrant).Hours()/24))
					log.Printf("checkin verify %s: skipped（已尝试领取，上游仍未发放；最近一次 %s）",
						uid, vst.LastGrant.In(shanghaiTZ).Format("2006-01-02"))
				} else {
					checkinErr = &upstream.BusinessError{Message: "签到复核未通过：上游仍报未签到"}
					log.Printf("checkin verify %s: status still checked_in=false", uid)
				}
			} else {
				res.Status, res.Credits = "ok", reward
				log.Printf("checkin %s: ok +%d", uid, reward)
			}
			// 复核拿到的最新余额覆盖签到前的快照（免掉收尾那次额外余额请求）。
			if verr == nil && vst.CreditsKnown {
				finalCredits, finalKnown = vst.Credits, true
			}
		}
	}
	// 本次由 setting_info 触发的每日积分：按真实入账额报 ok（不是「already」——
	// 对用户来说这就是「签到成功 +300」）。
	if checkinErr == nil && triggeredPoints > 0 {
		res.Status, res.Credits, res.Reason = "ok", triggeredPoints, ""
	}
	// 一次性新手礼包（桌面端/移动端各 3000 分）在这里无条件补一次：
	// 每日分是 setting_info 触发入账的（不是桌面端 grant），claim 分支可能没走；
	// 礼包不能跟着签到结果一起被跳过（见 claimNewcomerGrants）。
	grants := s.claimNewcomerGrants(a, false, desktopTried)
	if desktopGrant != nil {
		grants = append([]NewcomerGrant{*desktopGrant}, grants...)
	}
	if len(grants) > 0 {
		res.Grants = grants
	}
	if res.Status == "" {
		res.Status = "failed"
	}
	if checkinErr != nil {
		res.Reason = checkinErr.Error()
	}
	// 余额快照优先复用本次 CheckinStatus 的结果，**不再额外打一次余额接口**：
	// 签到轮次原来每号要查三次余额（排序探询、状态查询、收尾刷新），37 个号一轮
	// 上百次——正是上游网关对 balance/setting_info 返回 X-TT-System-Error:3 的原因。
	if finalKnown {
		prev := pool.Status{}
		if st, ok := s.cfg.Pool.Status(uid); ok {
			prev = st
		}
		// 余额桶沿用上一份拆分快照：本次 CheckinStatus 只拿到总额（setting_info 口径），
		// 不能把 daily/reward 等桶写成 0，否则「每日优先」会立刻失效。
		s.cfg.Pool.SetBalance(uid, pool.Balance{
			// 这里只有「可用」总额，没有额度上限；Total 留 0，
			// 否则前端又会画出「47528/47528」这种假分母。
			Unit: "credit", Remain: finalCredits, Total: 0,
			// 本次签到没有重新观测「今日发放额」：Known 置 false，交给池子按
			// daily_today_date 决定保留（同一天）还是清空（跨过午夜），
			// 避免把昨天的数当今天盖上日期。
			Daily: prev.Daily, DailyTodayKnown: false,
			Monthly: prev.Monthly, Reward: prev.Reward, Topup: prev.Topup,
			// 本次只刷新了总额：可扣费口径与冻结/归属标记沿用上一份，
			// 不把「未知」写成 0（否则会把冻结的充值积分重新当成可用）。
			// 可扣费额度沿用上一份，但不能直接写成 finalCredits：prev 可能是
			// available=10000 / chargeable=3000（7000 锁定），签到只刷新了 available，
			// 直接把 10000 当可扣费会把锁定额也放出来。取两者较小值。
			Chargeable:      chargeableAfterCheckin(prev.Chargeable, finalCredits),
			ChargeableKnown: prev.ChargeableKnown,
			BucketsExact:    prev.BucketsExact,
			TopupFrozen:     prev.TopupFrozen, EnterpriseReserved: prev.EnterpriseReserved,
			EnterpriseTopup: prev.EnterpriseTopup,
			OwnerType:       prev.OwnerType, OwnerID: prev.OwnerID, OwnerMismatch: prev.OwnerMismatch,
		}, prev.Expire)
		if checkinErr == nil {
			// 「签到解冻」只在成功路径上做：失败路径也调它，等于一次失败签到
			// 顺手把 12h 计划冷却冲掉。
			s.cfg.Pool.ReenableIfCredits(uid, finalCredits)
			s.cfg.Pool.ClearCheckinCooldown(uid)
			s.saveCheckinPoints(a, uid)
			return res, nil
		}
	} else if checkinErr == nil {
		// 两个余额接口都受限：跳过快照，签到结果照常返回，不刷 403 噪音。
		s.cfg.Pool.ClearCheckinCooldown(uid)
		s.saveCheckinPoints(a, uid)
		return res, nil
	}
	// 签到失败：记一次签到域冷却，避免下一轮对拥塞的上游反复重试
	// （9074「当前参与用户太多」是上游拥塞，重试只会更堵）。
	// 只挡签到轮次，不进网关选号——对话额度跟签到接口拥塞无关。
	if d, ok := checkinCooldown(checkinErr); ok {
		s.cfg.Pool.CooldownCheckin(uid, d, checkinErr.Error())
	}
	return res, checkinErr
}

// checkinCooldown 按签到失败类型决定冷却时长。
// 业务失败（HTTP 200 + 非 0 业务码）不会因重试而改变，短冷却只为不再连打上游；
// plan 权益不足要等很久，给长冷却。
func checkinCooldown(err error) (time.Duration, bool) {
	var be *upstream.BusinessError
	if errors.As(err, &be) {
		if be.Code == 1005 {
			return 12 * time.Hour, true
		}
		return 5 * time.Minute, true
	}
	var ue *upstream.Error
	if errors.As(err, &ue) && ue.Kind == upstream.ErrSoftRate {
		return time.Minute, true
	}
	return 0, false
}

// claimWithRetry 只在网络层失败时重试一次。
// 业务失败与 HTTP 错误不会因重试而改变，重试只会成倍增加上游请求、触发风控。
//
// 这里只负责「每日登录领取」这一件事（9095 换指纹、9074 限流的判定都靠它的返回值）。
// 一次性新手礼包不在这里领：同一轮里再领一次就是秒级重复请求，正是本文件反复强调要避免的
// （见下面 claimNewcomerGrants 的说明）。打过的痕迹只记「端点给了答复」这一种，
// 网络层失败留给下一轮——否则一次抖动会把礼包永久判成已结算。
// 返回桌面端那笔礼包的领取结果（nil = 端点没给出答复，交给后面的统一礼包步骤再试）。
func (s *Scheduler) claimWithRetry(a *auth.Auth) (*NewcomerGrant, error) {
	granted, err := s.cfg.Upstream.CheckinClaim(a)
	if err == nil {
		a.MarkDesktopGrantDone(granted)
		return &NewcomerGrant{Key: "desktop_login", Granted: granted}, nil
	}
	if !isNetworkError(err) {
		return nil, err
	}
	time.Sleep(time.Second)
	granted, err = s.cfg.Upstream.CheckinClaim(a)
	if err != nil {
		return nil, err
	}
	a.MarkDesktopGrantDone(granted)
	return &NewcomerGrant{Key: "desktop_login", Granted: granted}, nil
}

// ErrRoundBusy 说明已经有一轮签到/领取在跑：同一账号被两路同时送进 claim 就是秒级二次请求，
// 会延长上游 9074 的限流窗口（本文件反复强调的那条）。面板据此回 409 让用户稍等。
var ErrRoundBusy = errors.New("上一轮签到/领取还在跑，稍等几秒再试")

// NewcomerGrant 是一笔一次性新手礼包的领取结果（面板如实回报用）。
// 一笔一次失败：Error 非空时 Granted 无意义，且账号上的「已问过」标记没落，
// 下一轮签到会自己重试。
type NewcomerGrant struct {
	UID     string `json:"uid,omitempty"` // 面板按号回报时填
	Key     string `json:"key"`           // desktop_login | mobile_login
	Granted bool   `json:"granted"`       // false = 上游说这个号早领过了
	Error   string `json:"error,omitempty"`
}

// claimNewcomerGrants 领两笔一次性新手礼包：桌面端 + 移动端，各 3000 分。
//
// 必须独立成一步、且不依赖签到结果：每日 300 分是上游 00:00 自动入账的，
// CheckinStatus 几乎总是 checked_in=true，签到流程走「already」短路、根本到不了
// claim 分支——礼包挂在 claim 成功路径上等于一辈子领不到（uid 1000001 实测：
// 只有注册礼包 + 桌面端到账，移动端那 3000 从没被试过）。所以每轮签到都无条件
// 试一次，用账号上的「已问过」标记压住重复请求。
//
// skipDesktop 表示本轮已经打过桌面端那条端点（每日领取与它是同一条
// login/points/grant，见 claimWithRetry）：同一轮里再打一次就是秒级重复请求，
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
// 与签到轮共用单飞锁：正在跑一轮签到时就别挤进去，返回 ErrRoundBusy 让面板提示稍等。
func (s *Scheduler) ClaimNewcomerNow(uid string) ([]NewcomerGrant, error) {
	if !s.checkinLock.TryLock() {
		return nil, ErrRoundBusy
	}
	defer s.checkinLock.Unlock()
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
// 与签到轮共用单飞锁 + 账号之间留 checkinPace 的节奏：全池一次点下去就是 2×N 个请求
// 连打同一批上游端点，那正是 9074 的成因（RunCheckinNow 一直在这么做，这里照抄）。
func (s *Scheduler) RunNewcomerNow() ([]NewcomerGrant, error) {
	if !s.checkinLock.TryLock() {
		return nil, ErrRoundBusy
	}
	defer s.checkinLock.Unlock()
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
			time.Sleep(checkinPace())
		}
		first = false
		for _, g := range s.claimNewcomerGrants(a, true, false) {
			g.UID = st.UID
			out = append(out, g)
		}
	}
	return out, nil
}

// RunCheckinOne 单号签到（面板行内「签到」）：同样要先拿到单飞锁，
// 免得和整点那一轮把同一个账号同时送进 claim。
func (s *Scheduler) RunCheckinOne(uid string) (CheckinResult, error) {
	if !s.checkinLock.TryLock() {
		return CheckinResult{UID: uid}, ErrRoundBusy
	}
	defer s.checkinLock.Unlock()
	// 手动签到的语义是「现在就领」：把当天限频标记清掉，未领成功的礼包立刻重问。
	// 已领成功的号有 Granted 终态，不受影响，不会重复打上游。
	if a := s.cfg.Pool.AuthByUID(uid); a != nil {
		a.ResetGrantMarks()
	}
	return s.CheckinUID(uid)
}

// isNetworkError 判断是否传输层失败：http.Client 会把传输错误包成 *url.Error，
// 而 HTTP 4xx/5xx 与业务失败走的是 *upstream.Error / *upstream.BusinessError。
func isNetworkError(err error) bool {
	var uerr *url.Error
	return errors.As(err, &uerr)
}

// CatchUp 启动补跑：已过当天最早的签到时点就补签一次。
// 排程定在 9 点而进程 10 点才起来是常态，不补跑等于当天整天不签。
//
// 不记台账：CheckinUID 先探上游状态，已签到不会重复 claim，
// 代价是进程当天反复重启时会多几次只读探询。
func (s *Scheduler) CatchUp() {
	s.mu.RLock()
	enabled := s.cfg.CheckinEnabled
	hours := append([]int(nil), s.cfg.CheckinHours...)
	s.mu.RUnlock()
	if !enabled || len(hours) == 0 {
		return
	}
	earliest := slices.Min(hours)
	if h := time.Now().Hour(); h < earliest {
		return
	}
	log.Printf("checkin catch-up: 已过 %d 点签到小时，补跑一轮", earliest)
	if _, errs := s.RunCheckinNow(); len(errs) != 0 {
		log.Printf("checkin catch-up: %d 个账号失败", len(errs))
	}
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
		if fresh.UID != "" && a.UID != "" && fresh.UID != a.UID {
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
		if pw == "" {
			continue
		}
		if exp := a.ExpiresAtValue(); exp > 0 && exp > now+passwordRenewSkew.Milliseconds() {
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
		if fresh.UID != "" && a.UID != "" && fresh.UID != a.UID {
			failed++
			log.Printf("[renew] 密码续期返回了不同账号 uid=%s", st.UID)
			continue
		}
		a.SetTokens(fresh.JWT(), fresh.JWT(), fresh.ExpiresAtValue())
		if err := a.SaveAtomic(); err != nil {
			failed++
			log.Printf("[renew] 密码续期落盘失败 uid=%s: %v", st.UID, err)
			continue
		}
		s.cfg.Pool.ClearSessionDead(st.UID)
		renewed++
		log.Printf("[renew] 密码续期成功 uid=%s 到期=%s", st.UID, time.Unix(a.ExpiresAtValue()/1000, 0).Format("2006-01-02 15:04"))
	}
	return renewed, failed
}

// RunRefreshNow 立即对所有账号刷新 token（保活：不看剩余有效期，每天无条件刷一遍）。
//
// 为什么不按 RefreshSkew 只刷快过期的：access token 活 14 天，按「过期前 24h」刷等于
// refresh token 链十天半个月没人碰；上游一旦让它过期就只能重登（掉线）。
// session 失效不立刻杀号：连续 SessionDeadThreshold 次才禁用，成功即清零。
func (s *Scheduler) RunRefreshNow() {
	// 单飞：与签到同理，保活不该被两路同时跑（同一账号两次 ExchangeToken 会互相轮换掉票）。
	if !s.refreshLock.TryLock() {
		log.Printf("[keepalive] 上一轮还在跑，跳过这一轮")
		return
	}
	defer s.refreshLock.Unlock()
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.RefreshTokenValue() == "" {
			continue
		}
		if err := s.cfg.Upstream.RefreshToken(a); err != nil {
			log.Printf("refresh %s: %v", st.UID, err)
			var ue *upstream.Error
			if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
				if s.cfg.Pool.NoteSessionDead(st.UID) {
					log.Printf("refresh %s: 连续 %d 次 session 失效 — 禁用", st.UID, pool.SessionDeadThreshold())
				}
			}
			continue
		}
		s.cfg.Pool.ClearSessionDead(st.UID)
		if err := a.SaveAtomic(); err != nil {
			log.Printf("refresh %s save: %v", st.UID, err)
		}
	}
}

// chargeableAfterCheckin 签到路径没有重新查可扣费额度，只能沿用上一份；
// 同时用本次刷新到的 available 做上限，避免把锁定积分放出来。
func chargeableAfterCheckin(prevChargeable, available int64) int64 {
	c := prevChargeable
	if c > available {
		c = available
	}
	if c < 0 {
		c = 0
	}
	return c
}
