// Package pool 账号池：内存索引 + 冷却/禁用/在途状态机 + state.json 持久化。
//
// 挑选策略（PickExcluding）：在 healthy 且未达在途上限的账号里**加权随机抽签**——
//   - 权重 = 1.0 基线 + 积分/最高分×10 + 闲置加成（后者封顶 idle_weight_max）；
//   - 快过期优先：若存在"到期时间在 expiring_soon 窗口内"的账号，只在它们之间选；
//   - 防撞号：minPickGap 内刚被选中的号不进抽签池，全被选过则退到 LRU（usedSeq 最小）。
//
// 抽签而不是取最大：取最大是确定性的，积分最高的号会独占全部流量（见 drawLocked 注释）。
//
// 两个入口，差别只在"是否占用在途名额"：PickExcluding 占（对话路径，调用方负责 Release），
// PeekExcluding 不占（只读探询）。
//
// 失败分两类，冷却策略不同（都不叠加：取更长者）：
//   - 罚号失败（429/5xx/传输层）→ 熔断：连败达 breaker_threshold 出池，反复触发指数退避到 max；
//   - 不罚号失败（4xx 参数/404 等）→ 降权：连败达 degrade_threshold 临时出池，时长固定。
package pool

import (
	"encoding/json"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/safefile"
)

// CoolKind 冷却类型。
type CoolKind int

const (
	CoolPlan CoolKind = iota // 1005 plan 权益不足 → 12h 长冷却
	CoolSoft                 // 429/404 → 60s 短冷却（404 不累计 errCount）
	CoolErr                  // 连续错误 → 10m 中冷却
)

func (k CoolKind) String() string {
	switch k {
	case CoolPlan:
		return "plan_limit"
	case CoolSoft:
		return "soft_rate"
	case CoolErr:
		return "error_threshold"
	}
	return "unknown"
}

// Status 单个账号对外暴露的状态（脱敏，不含 token）。
type Status struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname,omitempty"`
	// Realm 账号地区（cn / intl）：国际版账号只能做国际版模型。
	Realm   string `json:"realm,omitempty"`
	Credits int64  `json:"credits"`
	// CreditsKnown 是否真的拿到过余额快照。上游余额接口 403 期间新号的 credits
	// 会一直是 0——不区分「未知」与「真的是 0」，界面就会把 9000 分显示成 0。
	CreditsKnown bool `json:"credits_known"`
	// 积分桶：Daily=每日赠送/限时剩余，DailyToday=今天发放的每日积分（已用 = max(0,today-daily)），
	// Monthly/Reward/Topup=永久。0 代表「这一桶没有」或「还没拿到拆分快照」。
	Daily      int64 `json:"daily,omitempty"`
	DailyToday int64 `json:"daily_today,omitempty"`
	Monthly    int64 `json:"monthly,omitempty"`
	Reward     int64 `json:"reward,omitempty"`
	Topup      int64 `json:"topup,omitempty"`
	// Chargeable = 上游 total_chargeable_points（实际可扣费额度）。available 可能含
	// 冻结/企业保留部分；ChargeableKnown=false 时界面与选号回落到 Credits。
	Chargeable      int64 `json:"chargeable,omitempty"`
	ChargeableKnown bool  `json:"chargeable_known,omitempty"`
	// BucketsExact 四桶是否来自 v1 balance 的权威拆分（回退路径是流水推算/合并）。
	// 不加 omitempty：前端用 `=== false` 判断「拆分是估算的」，false 必须显式出现。
	BucketsExact bool `json:"buckets_exact"`
	// DailyTodayKnown 今日发放额是否已观测（v1 balance 不含该字段，需要流水）。
	DailyTodayKnown bool `json:"daily_today_known,omitempty"`
	// TopupFrozen/EnterpriseReserved 为 true 时对应积分不可当可花费余额。
	TopupFrozen        bool  `json:"topup_frozen,omitempty"`
	FrozenTopup        int64 `json:"frozen_topup,omitempty"`
	EnterpriseReserved bool  `json:"enterprise_reserved,omitempty"`
	EnterpriseTopup    int64 `json:"enterprise_topup,omitempty"`
	// OwnerType/OwnerID 上游余额归属；OwnerMismatch 表示与本地 uid 不一致（疑似串号）。
	OwnerType     string `json:"owner_type,omitempty"`
	OwnerID       string `json:"owner_id,omitempty"`
	OwnerMismatch bool   `json:"owner_mismatch,omitempty"`
	// Phone / NationCode 账号绑定手机号（授权码入池的号没有 loginid，只能从
	// /auth/v1/user_info 补全；面板靠它认出「随机昵称 + 7 位 uid」是谁）。
	Phone      string `json:"phone,omitempty"`
	NationCode string `json:"nation_code,omitempty"`
	// InvitedBy 注册时绑定的邀请码（空 = 未绑定；注册后不可补绑）。
	InvitedBy string `json:"invited_by,omitempty"`
	// CreditsTotal 上游给的积分总额（各包 credits_limit 之和），只作分母：
	// 「积分」列显示 剩余/总额。0 表示还没查到过，界面只显示剩余。
	CreditsTotal int64 `json:"credits_total,omitempty"`
	Expire       int64 `json:"expire,omitempty"` // 最早到期时间（Unix 秒），0 表示无到期信息
	// ExpireCredits 上面那个时刻**会作废**的积分额（只算每日批次；奖励/充值不会过期）。
	// 面板「该日到期」用它而不是用可用总额，否则会把不会过期的分也算成快没了。
	ExpireCredits int64     `json:"expire_credits,omitempty"`
	Cooling       bool      `json:"cooling"`
	Until         time.Time `json:"until,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	Disabled      bool      `json:"disabled"`
	// DeviceUntrusted 上游 trusted_device=suspicious（device_session_mismatch）：仅提示。
	// 实测不影响 LLM 请求（2026-12-27：15 个 suspicious 账号中 8 个正常 200），不跳过选号。
	DeviceUntrusted bool `json:"device_untrusted,omitempty"`
	// RiskStreak 连续 200109 风控锁命中档位（递增冷却第几档，0 = 无）。
	RiskStreak int `json:"risk_streak,omitempty"`
	// RestrictedStreak 连续 200114 模型服务受限命中次数（达到阈值自动禁用）。
	RestrictedStreak int `json:"restricted_streak,omitempty"`
	// Preferred 手动把该号标成「优先消耗」：始终优先于每日积分/快过期/权重策略被选中，
	// 用于尽快把指定账号的积分花完。持久化在 state.json；优先级最高（禁/冷却/在途满仍然跳过），
	// 且压过会话粘性（见 handler.acquireAccount）。
	Preferred bool `json:"preferred,omitempty"`
	ErrCount  int  `json:"err_count,omitempty"`     // 熔断连败计数
	Degraded  int  `json:"degrade_count,omitempty"` // 降权连败计数
	InFlight  int  `json:"in_flight,omitempty"`     // 当前在途请求数

	// 额度口径：上游两份计费体系字段不同名也不可换算（见 upstream.entUsagePack）。
	//   CreditUnit="credit"（国内，默认）：看 Credits/CreditsTotal
	//   CreditUnit="usd"（国际按量计费）：看 UsedUSD/LimitUSD —— Credits 恒 0
	// 不填 CreditUnit 时前端按 credit 处理，老数据零回归。
	CreditUnit string  `json:"credit_unit,omitempty"`
	UsedUSD    float64 `json:"used_usd,omitempty"`
	LimitUSD   float64 `json:"limit_usd,omitempty"`
}

type entry struct {
	a       *auth.Auth
	credits int64
	// creditsKnown 余额快照是否真的拿到过（见 Status.CreditsKnown）。
	creditsKnown bool
	// 积分桶（v1 balance）：daily=每日赠送/限时；monthly/reward/topup=永久。
	// balance 403 期间这些值来自最后一次成功快照，0 不代表真的没有。
	daily, dailyToday, monthly, reward, topup int64
	// 可扣费余额与新口径标记（见 Status 同名字段）。
	chargeable      int64
	chargeableKnown bool
	bucketsExact    bool
	dailyTodayKnown bool
	// dailyTodayDate 今日发放额对应的日期（本地时区，2026-01-02）。v1 balance 不含该
	// 字段：跨过午夜后的第一份「未知」快照要把昨天的数清掉，否则面板会一直显示
	// 昨天的「今日已发」。
	dailyTodayDate     string
	topupFrozen        bool
	frozenTopup        int64
	enterpriseReserved bool
	enterpriseTopup    int64
	ownerType          string
	ownerID            string
	ownerMismatch      bool
	// creditsTotal 是上游总额（分母），只由 SetBalance 写。
	creditsTotal int64
	expire       int64
	// expireCredits = expire 那一刻会作废的积分额（只算每日批次，见 SetExpireCredits）。
	expireCredits int64
	// 额度口径（见 Status.CreditUnit）：unit 为 upstream.UnitUSD 时用美元那两个字段，
	// credits 恒 0。三个字段同属「余额快照」，只由 SetBalance 一起写。
	unit      string
	usedUSD   float64
	limitUSD  float64
	disabled  bool
	preferred bool // 手动「优先消耗」标记（见 Status.Preferred）
	reason    string
	until     time.Time
	errCount  int // 熔断计数（连败达阈出池）
	// degradeCount 降权计数（不罚号失败）；breakerStreak 熔断已触发次数，用于指数退避。
	degradeCount     int
	breakerStreak    int
	softStreak       int // 软限流退避档位（429/404）
	riskStreak       int // 200109 风控锁退避档位（3h→6h→12h）
	restrictedStreak int // 200114 模型服务受限连续命中次数（第 2 次自动禁用）
	// deviceUntrusted 上游 trusted_device.device_bind_state=suspicious：仅作面板提示。
	// 实测（2026-12-27）suspicious 账号不带 device-id 请求 LLM 可正常 200，
	// 失败的是账号自身 200109/200114 状态，不是设备标记 → 不跳过选号。
	deviceUntrusted bool
	// sessionDeadFails 连续 session 失效计数（持久化：重启不该给故障号免费重试）。
	// 上游偶发 401 不代表号真死，连续 sessionDeadThreshold 次才禁用，见 NoteSessionDead。
	sessionDeadFails int
	// tokAvail/tokLast 是单账号 token 令牌桶（内存态）：200109 风控锁与单号
	// 吞吐强相关（实测被锁号峰值 token/分钟显著高于未锁号）。桶允许透支：
	// 一次大请求把桶打穿后，该号要等回填到 >0 才重新参选，等于自动退场。
	tokAvail float64
	tokLast  time.Time
	// 上游首字节延迟 EWMA（毫秒，内存态：重启即重新采样）。只用于新会话选号时
	// 轻微避开持续慢的账号；会话粘性命中时不参与选号。
	ttfbEWMA float64
	ttfbN    int
	// 在途请求数（不持久化：重启即在途归零，没有需要恢复的在途请求）。
	inFlight int
	// lastUsed 上次被选中时间，用于闲置补偿（不持久化：重启后视为全部闲置）。
	lastUsed time.Time
	// usedSeq 上次被选中时的池内单调序号（不持久化）。LRU 兜底用它而非墙钟：
	// 同毫秒内连续选号时 lastUsed 完全相同，墙钟比较退化成恒取第一个候选。
	usedSeq uint64
}

// Limits 池的运行期参数（面板热改，见 ApplyLimits）。
type Limits struct {
	MaxInFlight        int
	BreakerThreshold   int
	BreakerCooldown    time.Duration
	BreakerCooldownMax time.Duration
	DegradeThreshold   int
	DegradeCooldown    time.Duration
	DegradeCooldownMax time.Duration
	IdleWeightPerHour  float64
	IdleWeightMax      float64
	ExpiringSoon       time.Duration
	PlanCooldown       time.Duration // 1005 硬冷却
	SoftCooldown       time.Duration // 429/404 软冷却基数
	SoftCooldownMax    time.Duration // 软冷却指数退避封顶
	// PreferDaily 优先花每日赠送/限时积分（Daily>尾巴阈值时权重加成），
	// 没有每日额度时再按原权重选号。DailyTailPoints 是尾巴保护：
	// 每日只剩一点点时不再优先，避免为了几十分把号钉死。
	PreferDaily     bool
	DailyTailPoints int64
	// TokensPerMin 单账号每分钟 token 预算（0 = 关闭）。只影响选号（不罚号、
	// 不冷却）：超预算的号暂时不参选，全池都超预算时软回退照常放行。
	TokensPerMin int64
}

// DefaultLimits 未配置时的兜底（零值 Limits 也能安全工作）。
func DefaultLimits() Limits {
	return Limits{
		MaxInFlight:        3,
		BreakerThreshold:   3,
		BreakerCooldown:    10 * time.Minute,
		BreakerCooldownMax: 2 * time.Hour,
		DegradeThreshold:   5,
		DegradeCooldown:    10 * time.Minute,
		DegradeCooldownMax: 2 * time.Hour,
		IdleWeightPerHour:  0.5,
		IdleWeightMax:      5,
		ExpiringSoon:       168 * time.Hour,
		PlanCooldown:       12 * time.Hour,
		SoftCooldown:       60 * time.Second,
		SoftCooldownMax:    2 * time.Hour,
		TokensPerMin:       150000,
	}
}

func (e *entry) healthy(now time.Time) bool {
	if e.disabled {
		return false
	}
	if !e.until.IsZero() && now.Before(e.until) {
		return false
	}
	return true
}

// stateAccount 单账号的持久化快照。
//
// 以前这段是**三处**抄写的匿名 struct（stateFile 里一次、saveLocked 里两次），
// 加字段必然漏一处；收成具名类型后只有这一份定义。
type stateAccount struct {
	Credits int64 `json:"credits"`
	// CreditsKnown 用指针：老 state 文件没有这个键（nil）时按 credits!=0 推断，
	// 不能把老号的非零余额一律当成「未知」。
	CreditsKnown *bool `json:"credits_known,omitempty"`
	CreditsTotal int64 `json:"credits_total,omitempty"`
	Expire       int64 `json:"expire,omitempty"`
	// ExpireCredits 到期那批的积分额（见 Status.ExpireCredits）。要持久化：
	// 重启后只恢复 expire 而没有金额，卡片就只能拿总额凑，又变成假数。
	ExpireCredits   int64     `json:"expire_credits,omitempty"`
	Disabled        bool      `json:"disabled"`
	DeviceUntrusted bool      `json:"device_untrusted,omitempty"`
	Preferred       bool      `json:"preferred,omitempty"`
	Reason          string    `json:"reason,omitempty"`
	Until           time.Time `json:"until,omitempty"`
	// 连败/退避档位要持久化：重启丢掉退避档位等于每次重启都给故障号一次免费重试。
	Breaker    int `json:"breaker_streak,omitempty"`
	Soft       int `json:"soft_streak,omitempty"`
	Risk       int `json:"risk_streak,omitempty"`
	Restricted int `json:"restricted_streak,omitempty"`
	Degrade    int `json:"degrade_count,omitempty"`
	SessDead   int `json:"session_dead_fails,omitempty"`
	// 额度口径与美元余额也要持久化：国际版额度是美元，重启后凭 0 积分什么都恢复不出来，
	// 面板会退回「无额度」。omitempty 让国内号（unit=credit）写出来的文件与以前一致。
	Unit     string  `json:"credit_unit,omitempty"`
	UsedUSD  float64 `json:"used_usd,omitempty"`
	LimitUSD float64 `json:"limit_usd,omitempty"`
	// 积分桶也要持久化：v1 balance 403 时重启后只能靠这份快照继续执行「每日优先」，
	// 否则每次重启策略都静默失效。
	Daily      int64 `json:"daily,omitempty"`
	DailyToday int64 `json:"daily_today,omitempty"`
	Monthly    int64 `json:"monthly,omitempty"`
	Reward     int64 `json:"reward,omitempty"`
	Topup      int64 `json:"topup,omitempty"`
	// 新口径字段也要持久化：重启后 Chargeable/冻结/归属标记丢失会让选号与面板
	// 回落到旧假设（把冻结的充值积分当可用）。
	Chargeable         int64  `json:"chargeable,omitempty"`
	ChargeableKnown    bool   `json:"chargeable_known,omitempty"`
	BucketsExact       bool   `json:"buckets_exact,omitempty"`
	DailyTodayKnown    bool   `json:"daily_today_known,omitempty"`
	DailyTodayDate     string `json:"daily_today_date,omitempty"`
	TopupFrozen        bool   `json:"topup_frozen,omitempty"`
	FrozenTopup        int64  `json:"frozen_topup,omitempty"`
	EnterpriseReserved bool   `json:"enterprise_reserved,omitempty"`
	EnterpriseTopup    int64  `json:"enterprise_topup,omitempty"`
	OwnerType          string `json:"owner_type,omitempty"`
	OwnerID            string `json:"owner_id,omitempty"`
	OwnerMismatch      bool   `json:"owner_mismatch,omitempty"`
}

// stateFile 持久化格式。
type stateFile struct {
	Accounts map[string]stateAccount `json:"accounts"`
}

// Pool 账号池。
type Pool struct {
	mu      sync.RWMutex
	byUID   map[string]*entry
	stateFp string
	lim     Limits
	// pickSeq 选中序号自增计数器（持锁内自增），为 entry.usedSeq 提供严格全序。
	pickSeq uint64
	// randInt64N 抽签随机源（nil = math/rand/v2）。见 SetRandInt64N。
	randInt64N func(int64) int64
}

// SetRandInt64N 注入抽签随机源：返回 0 即「权重最高者中签」（改造前的取最大语义），
// 供需要确定性选号结果的测试使用（跨包测试用得上）。传 nil 还原默认随机源。
// EnsureDeviceIDFor 返回账号的小浣熊专属设备标识；未分配则生成并落盘。
//
// **只分配、不轮换**：上游按设备绑定活跃会话（一个设备 ID 只能挂一个账号），
// 换设备 ID 等于新设备登录——既有会话会失效、且可能触发风控（实测 2026-12-13）。
// 返回 (id, exists, changed, err)；changed=true 表示本次新生成。
func (p *Pool) EnsureDeviceIDFor(uid string) (id string, exists bool, changed bool, err error) {
	a := p.AuthByUID(uid)
	if a == nil {
		return "", false, false, nil
	}
	dev, ch, err := a.EnsureDeviceID()
	if err != nil {
		return "", true, false, err
	}
	if ch {
		if err := a.SaveAtomic(); err != nil {
			return dev, true, true, err
		}
	}
	return dev, true, ch, nil
}

func (p *Pool) SetRandInt64N(f func(int64) int64) {
	p.mu.Lock()
	p.randInt64N = f
	p.mu.Unlock()
}

// New 构建池；stateFp 非空时尝试加载旧状态。
func New(stateFp string) *Pool {
	p := &Pool{byUID: map[string]*entry{}, stateFp: stateFp, lim: DefaultLimits()}
	if stateFp != "" {
		p.load()
	}
	return p
}

// ApplyLimits 热改池参数（面板保存配置时调用）。零值字段保持原值，
// 只有显式配置才覆盖，避免"未填"被读成"关掉"。
func (p *Pool) ApplyLimits(l Limits) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cur := p.lim
	if l.MaxInFlight >= 0 {
		cur.MaxInFlight = l.MaxInFlight
	}
	if l.BreakerThreshold > 0 {
		cur.BreakerThreshold = l.BreakerThreshold
	}
	if l.BreakerCooldown > 0 {
		cur.BreakerCooldown = l.BreakerCooldown
	}
	if l.BreakerCooldownMax > 0 {
		cur.BreakerCooldownMax = l.BreakerCooldownMax
	}
	if l.DegradeThreshold > 0 {
		cur.DegradeThreshold = l.DegradeThreshold
	}
	if l.DegradeCooldown > 0 {
		cur.DegradeCooldown = l.DegradeCooldown
	}
	if l.DegradeCooldownMax > 0 {
		cur.DegradeCooldownMax = l.DegradeCooldownMax
	}
	if l.IdleWeightPerHour > 0 {
		cur.IdleWeightPerHour = l.IdleWeightPerHour
	}
	if l.IdleWeightMax > 0 {
		cur.IdleWeightMax = l.IdleWeightMax
	}
	// ExpiringSoon 用 >= 0：配置层把空串解析成 0，注释写明「0 = 禁用分桶」，而 Default()
	// 保证「键缺席」是 168h——所以到这里 0 只可能来自显式禁用。跟着 > 0 走会让「清空该键」
	// 悄悄退回 168h（面板说保存成功、行为一点没变）。调用点只有 limitsOf（启动 + 面板保存）。
	if l.ExpiringSoon >= 0 {
		cur.ExpiringSoon = l.ExpiringSoon
	}
	if l.PlanCooldown > 0 {
		cur.PlanCooldown = l.PlanCooldown
	}
	if l.SoftCooldown > 0 {
		cur.SoftCooldown = l.SoftCooldown
	}
	if l.SoftCooldownMax > 0 {
		cur.SoftCooldownMax = l.SoftCooldownMax
	}
	if l.TokensPerMin >= 0 {
		cur.TokensPerMin = l.TokensPerMin
	}
	// PreferDaily 是 bool，零值「未设置」与显式 false 无法区分；调用点只有 limitsOf
	// （启动 + 面板保存）一处，整结构体来自配置，直接覆盖即可。以前漏了这两行，
	// 面板「优先消耗每日/限时积分」开关永远写不进内存。
	cur.PreferDaily = l.PreferDaily
	if l.DailyTailPoints >= 0 {
		cur.DailyTailPoints = l.DailyTailPoints
	}
	p.lim = cur
}

// Limits 当前池参数快照（面板/日志用）。
func (p *Pool) Limits() Limits {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.lim
}

// Add 加入账号；已存在则保留原状态、更新凭证。
func (p *Pool) Add(a *auth.Auth) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[a.UID]; ok {
		e.a = a // 保留 credits/cooling 状态
		return
	}
	p.byUID[a.UID] = &entry{a: a}
}

// SyncToDir 用最新扫描结果对齐池：新账号加入、消失的账号剔除（状态保留）。
func (p *Pool) SyncToDir(auths []*auth.Auth) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[string]bool{}
	for _, a := range auths {
		seen[a.UID] = true
		if e, ok := p.byUID[a.UID]; ok {
			e.a = a
		} else {
			p.byUID[a.UID] = &entry{a: a}
		}
	}
	for uid := range p.byUID {
		if !seen[uid] {
			delete(p.byUID, uid)
		}
	}
}

// Pick 返回 healthy 中积分最高的账号；无可用返回 nil。
func (p *Pool) Pick() *auth.Auth {
	return p.PickExcluding(nil)
}

// PickExcluding 同上，但跳过 tried 中的 uid（请求级轮换）。
//
// **会占用在途名额**：这是对话路径的入口，选中即占（调用方必须 Release，否则名额泄漏
// 会把账号慢慢挤出池）。只读探询（取模型列表、状态展示）请用 PeekExcluding。
func (p *Pool) PickExcluding(tried map[string]bool) *auth.Auth {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.pickLocked(tried, "")
	if e == nil {
		return nil
	}
	e.inFlight++
	p.markPickedLocked(e)
	return e.a
}

// markPickedLocked 记一次选中（调用方持写锁）：时间戳 + 单调序号。
// 两条都要有：lastUsed 供 minPickGap 与闲置加成，usedSeq 供同毫秒下的 LRU 兜底排序。
func (p *Pool) markPickedLocked(e *entry) {
	e.lastUsed = time.Now()
	p.pickSeq++
	e.usedSeq = p.pickSeq
}

// Peek / PeekExcluding 与 Pick 同策略，但**不占在途名额**：给只读探询用。
// 探询要是也占名额，几次取模型列表就能把账号占到不可用。
func (p *Pool) Peek() *auth.Auth { return p.PeekExcluding(nil) }

// PickRealmExcluding 只在指定地区的账号里挑（占用在途名额，语义同 PickExcluding）。
// realm 空 = 不限，等同 PickExcluding。
func (p *Pool) PickRealmExcluding(realm string, tried map[string]bool) *auth.Auth {
	if realm == "" {
		return p.PickExcluding(tried)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.pickLocked(tried, realm)
	if e == nil {
		return nil
	}
	e.inFlight++
	p.markPickedLocked(e)
	return e.a
}

// PickPreferredExcluding 在「优先消耗」组里挑号（占用在途名额）。
//
// 只有优先组里存在 healthy 且未达在途上限、且不在 tried 里的账号时才返回 ok=true；
// 否则 ok=false，调用方继续走普通策略（PickRealmExcluding）。它让「优先消耗」
// 能压过会话粘性与所有加权策略：优先号全不可用时才自然回落到大池。
func (p *Pool) PickPreferredExcluding(realm string, tried map[string]bool) (*auth.Auth, func(), bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var cands []*entry
	for uid, e := range p.byUID {
		if !e.preferred {
			continue
		}
		if tried != nil && tried[uid] {
			continue
		}
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if !e.healthy(now) {
			continue
		}
		if p.lim.MaxInFlight > 0 && e.inFlight >= p.lim.MaxInFlight {
			continue
		}
		if p.lim.TokensPerMin > 0 && p.tokAvailAt(e, now) <= 0 {
			continue
		}
		cands = append(cands, e)
	}
	if len(cands) == 0 {
		return nil, nil, false
	}
	e := p.drawLocked(cands, now)
	e.inFlight++
	p.markPickedLocked(e)
	uid := e.a.UID
	return e.a, func() { p.Release(uid) }, true
}

func (p *Pool) PeekExcluding(tried map[string]bool) *auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e := p.pickLocked(tried, ""); e != nil {
		return e.a
	}
	return nil
}

// tokAvailAt 返回账号当前 token 桶余量（纯函数，可在 RLock 下调用，不写回）。
func (p *Pool) tokAvailAt(e *entry, now time.Time) float64 {
	capacity := float64(p.lim.TokensPerMin)
	if capacity <= 0 {
		return 1
	}
	if e.tokLast.IsZero() {
		return capacity // 新号/首次使用从满桶开始
	}
	avail := e.tokAvail + now.Sub(e.tokLast).Seconds()*capacity/60
	if avail > capacity {
		avail = capacity
	}
	return avail
}

// tokAvailLocked 回填 token 桶并写回（调用方持写锁）。
func (p *Pool) tokAvailLocked(e *entry, now time.Time) float64 {
	capacity := float64(p.lim.TokensPerMin)
	if capacity <= 0 {
		return 1
	}
	if e.tokLast.IsZero() {
		e.tokAvail, e.tokLast = capacity, now
		return capacity
	}
	avail := p.tokAvailAt(e, now)
	e.tokAvail, e.tokLast = avail, now
	return avail
}

// ChargeTokens 记一次上游实际消耗的 token（按 total_tokens 计），用于单账号
// 吞吐预算。桶允许透支，回填按分钟线性进行。
func (p *Pool) ChargeTokens(uid string, tokens int64) {
	if tokens <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lim.TokensPerMin <= 0 {
		return
	}
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	avail := p.tokAvailLocked(e, time.Now())
	e.tokAvail = avail - float64(tokens)
}

// pickLocked 选号策略本体（调用方持锁）：healthy + 未达在途上限 → 快过期优先 → 权重加权随机。
// pickLocked 选号。realm 非空时只在该地区的账号里挑：国际版模型国内号做不了、
// 国内版模型国际号做不了，混着挑等于随机把请求打到一个必然 4001 的号上。
func (p *Pool) pickLocked(tried map[string]bool, realm string) *entry {
	now := time.Now()
	var cands []*entry
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if !e.healthy(now) {
			continue
		}
		if p.lim.MaxInFlight > 0 && e.inFlight >= p.lim.MaxInFlight {
			continue
		}
		cands = append(cands, e)
	}
	if len(cands) == 0 {
		return nil
	}

	// 单账号吞吐预算：超过每分钟 token 预算的号暂时不参选，把流量摊到别的号。
	// 全池都超预算时软回退（保留全部候选）——预算只压热度，不中断服务。
	if p.lim.TokensPerMin > 0 {
		within := make([]*entry, 0, len(cands))
		for _, e := range cands {
			if p.tokAvailAt(e, now) > 0 {
				within = append(within, e)
			}
		}
		if len(within) > 0 {
			cands = within
		}
	}

	// 手动「优先消耗」组：优先级最高——高于每日积分、快过期、闲置/积分权重。
	// 只把候选集缩到优先组里，组内仍走同样的加权随机 + 防撞号；不再把其它号混进来
	// 「分摊」流量，否则优先号永远吃不满、积分消耗不完。组内没有可用号（冷却/禁用/
	// 在途满/被 tried 排除）时才自然回落到下面的大池策略。
	if pref := preferredOnly(cands); len(pref) > 0 {
		return p.drawLocked(pref, now)
	}

	// 快过期优先：窗口内到期的积分先花掉，避免过期作废。credits 为 0 的号没有可花的
	// 积分，不算候选（否则会把空号排到前面）。
	if p.lim.ExpiringSoon > 0 {
		var expiring []*entry
		for _, e := range cands {
			if e.spendableCredits() > 0 && e.expire > 0 && time.Unix(e.expire, 0).Sub(now) <= p.lim.ExpiringSoon {
				expiring = append(expiring, e)
			}
		}
		if len(expiring) > 0 {
			cands = expiring
		}
	}
	return p.drawLocked(cands, now)
}

// preferredOnly 过滤出带「优先消耗」标记的候选；没有则返回 nil（调用方回落到原策略）。
func preferredOnly(cands []*entry) []*entry {
	var out []*entry
	for _, e := range cands {
		if e.preferred {
			out = append(out, e)
		}
	}
	return out
}

// minPickGap 防并发撞号窗口：同一账号在该窗口内不重复被选中（除非候选全部刚被用过）。
// 没有它，同一瞬间涌入的并发请求会各自独立抽签、全部落到权重最高的那个号上——
// 面板上就表现为「只调用一个账号」。持锁串行进入使每个进入者都把 lastUsed 置为 now，
// 于是第 2..N 个进入者看到前面那个号距今 0 < minPickGap，被自然挤向其它号。
var minPickGap = 100 * time.Millisecond

// drawLocked 在候选集内加权随机抽签（调用方持锁）。
//
// 为什么不是「取权重最大」（原实现）：权重最大是确定性的，只要有一个号的积分最高，
// 其它号**永远**不会被选中（实测 4417/4600 两个号，4600 那个吃掉全部流量）；
// 国际版免费号 credits 恒 0，在乘性权重下权重恒 0，更是永久饿死。
// 加权随机把「积分高的号分到更多流量」变成概率而非独占。
func (p *Pool) drawLocked(cands []*entry, now time.Time) *entry {
	var maxCredits, maxDaily int64
	for _, e := range cands {
		if c := e.spendableCredits(); c > maxCredits {
			maxCredits = c
		}
		if d := e.daily; d > maxDaily {
			maxDaily = d
		}
	}
	type weighted struct {
		e *entry
		w float64
	}
	ws := make([]weighted, 0, len(cands))
	for _, e := range cands {
		ws = append(ws, weighted{e: e, w: p.weight(e, maxCredits, maxDaily, now)})
	}
	// 权重降序 + uid 兜底：抽签按前缀和取，顺序决定「r=0 时谁中签」，
	// 排序使注入定值随机源的测试得到确定的 argmax 语义（见 pickRandInt64N）。
	sort.SliceStable(ws, func(i, j int) bool {
		if ws[i].w != ws[j].w {
			return ws[i].w > ws[j].w
		}
		return ws[i].e.a.UID < ws[j].e.a.UID
	})

	// 防撞号：优先在「距上次选中超过 minPickGap」的号里抽。
	eligible := make([]weighted, 0, len(ws))
	for _, c := range ws {
		if now.Sub(c.e.lastUsed) >= minPickGap {
			eligible = append(eligible, c)
		}
	}
	// 全部刚被用过 → LRU 兜底：取 usedSeq 最小（最久未被选中）的那个。
	// 用单调序号而非墙钟比较：同毫秒内连续选号时 lastUsed 完全相同，墙钟比较会恒取 ws[0]。
	if len(eligible) == 0 {
		oldest := ws[0].e
		for _, c := range ws[1:] {
			if c.e.usedSeq < oldest.usedSeq {
				oldest = c.e
			}
		}
		return oldest
	}

	const scale = 1_000_000 // 定点放大，整数抽签
	weights := make([]int64, len(eligible))
	var total int64
	for i, c := range eligible {
		weights[i] = int64(c.w * scale)
		total += weights[i]
	}
	rnd := rand.Int64N
	if p.randInt64N != nil {
		rnd = p.randInt64N
	}
	if total <= 0 {
		return eligible[rnd(int64(len(eligible)))].e
	}
	r := rnd(total)
	var acc int64
	for i, c := range eligible {
		acc += weights[i]
		if r < acc {
			return c.e
		}
	}
	return eligible[len(eligible)-1].e
}

// NoteLatency 记录一次成功出站的上游首字节延迟（毫秒），维护账号 EWMA。
// 内存态、不落盘：延迟随上游负载变化，重启后重新采样即可。
func (p *Pool) NoteLatency(uid string, ms int64) {
	if ms <= 0 {
		return
	}
	if ms > 60000 {
		ms = 60000
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	if e.ttfbN == 0 {
		e.ttfbEWMA = float64(ms)
	} else {
		e.ttfbEWMA = e.ttfbEWMA*0.8 + float64(ms)*0.2
	}
	if e.ttfbN < 1<<30 {
		e.ttfbN++
	}
}

// spendableCredits 选号时的「可花积分」口径。
//
// 优先用上游 total_chargeable_points（实际会扣费的部分）；字段缺失才回落到账面
// available_points。美元号返回 0：它走 limit-used 分支，积分口径不适用。
func (e *entry) spendableCredits() int64 {
	if e.unit == "usd" {
		return 0
	}
	if e.chargeableKnown {
		return e.chargeable
	}
	// 可扣费额度未知时，至少把「已知被冻结的充值积分」从账面余额里扣掉，
	// 否则 v1 不可用期间会把冻结积分重新当成可花费。
	c := e.credits
	if e.frozenTopup > 0 {
		c -= e.frozenTopup
		if c < 0 {
			c = 0
		}
	}
	return c
}

// weight 选号权重（照 workbuddy2api-panel 的 weightOf 形状：**加性**，基线 1.0）。
//
//	1.0        基线——任何 healthy 号都有非零权重。乘性权重（旧实现 credits×(1+闲置%)）
//	           在 credits=0 时恒为 0：国际版免费号没有积分，会被永久饿死。
//	积分/最高分×10  按比例偏好积分多的号；用比例而非绝对值（积分是几百到几千的量级，
//	           绝对值会被量级淹没），除以最高分使积分项落在 [0,10]。
//	闲置加成    久未使用的号抬权，封顶 idle_weight_max；从未用过（含刚重启）给满分——
//	           随机抽签下不存在「重启打乱固定顺序」的问题。
//
// 权重只影响抽中概率，不影响正确性：真正没额度的号会在 1005 时被硬冷却踢出候选。
func (p *Pool) weight(e *entry, maxCredits, maxDaily int64, now time.Time) float64 {
	w := 1.0
	// 每日赠送/限时积分优先：按 daily 占候选池内最大 daily 的比例加权（0~25），
	// 每日分越多的号越先被选中；用完（≤尾巴阈值）后自然回落，不会为了几十分把号
	// 钉死。拆分来自 v1 balance；拿不到快照时 daily=0，等同于关闭该策略。
	if p.lim.PreferDaily && e.unit != "usd" && e.daily > p.lim.DailyTailPoints && maxDaily > 0 {
		w += float64(e.daily) / float64(maxDaily) * 25
	}
	switch {
	case e.unit == "usd" && e.limitUSD > 0:
		// 美元号（国际版 Free plan 等）：按**剩余额度占比**给分。
		//
		// 为什么不能沿用积分那条「占池内最大积分的比例」：单位不可换算，把美元数丢进
		// 积分口径的比较里没有任何意义。而选号本来就在同 realm 内进行（见 pickLocked 的
		// realm 过滤），同组内单位必然一致，所以各自口径按自己的占比归一 = 等价且诚实。
		remain := e.limitUSD - e.usedUSD
		if remain < 0 {
			remain = 0
		}
		w += remain / e.limitUSD * 10
	case maxCredits > 0:
		w += float64(e.spendableCredits()) / float64(maxCredits) * 10
	}
	// 延迟项：8s 为中性，快账号小幅加权、持续慢的账号降权，范围 [-0.5,+1]。
	// 幅度刻意压得比积分项（0~10）小：缓存粘性/积分仍是主因素，延迟只做微调。
	// 会话粘性命中时不走这里；它只影响新会话/解绑后的重新选号。
	if e.ttfbN >= 3 {
		lat := (8000 - e.ttfbEWMA) / 8000
		if lat > 1 {
			lat = 1
		}
		if lat < -0.5 {
			lat = -0.5
		}
		w += lat
	}
	if p.lim.IdleWeightPerHour <= 0 {
		return w
	}
	if e.lastUsed.IsZero() {
		return w + p.lim.IdleWeightMax
	}
	bonus := now.Sub(e.lastUsed).Hours() * p.lim.IdleWeightPerHour
	if bonus > p.lim.IdleWeightMax {
		bonus = p.lim.IdleWeightMax
	}
	if bonus < 0 {
		bonus = 0 // lastUsed 在未来（时钟回拨）时钳 0
	}
	return w + bonus
}

// Acquire 显式占用在途名额（不经 PickExcluding 的场景，如手工指定账号）；
// 超出上限返回 false。
func (p *Pool) Acquire(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	if p.lim.MaxInFlight > 0 && e.inFlight >= p.lim.MaxInFlight {
		return false
	}
	e.inFlight++
	return true
}

// HasHealthy 报告该地区是否存在未禁用、未冷却的账号（不考虑在途/已尝试）。
//
// 只用于区分「池子空了」和「只是被占满」：两者都让 Pick 返回 nil，但前者应
// 立即 503，后者值得短暂等一下空出来的名额。
func (p *Pool) HasHealthy(realm string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	for _, e := range p.byUID {
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if e.healthy(now) {
			return true
		}
	}
	return false
}

// AcquireIfHealthy 指定账号可用（healthy 且未达在途上限）时占用一个在途名额并返回凭证；
// 否则返回 false（调用方换号）。会话粘性用它把"粘住的号"钉住。
func (p *Pool) AcquireIfHealthy(uid string) (*auth.Auth, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	e, ok := p.byUID[uid]
	if !ok || !e.healthy(now) {
		return nil, false
	}
	if p.lim.MaxInFlight > 0 && e.inFlight >= p.lim.MaxInFlight {
		return nil, false
	}
	// 吞吐预算超支的号不再接新请求（含会话粘性与同号排队重发）：让调用方换号，
	// 避免重会话把单个号打到风控线。
	if p.lim.TokensPerMin > 0 && p.tokAvailAt(e, now) <= 0 {
		return nil, false
	}
	e.inFlight++
	p.markPickedLocked(e)
	return e.a, true
}

// Release 释放一次在途名额（幂等：不会减到负数）。
func (p *Pool) Release(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok && e.inFlight > 0 {
		e.inFlight--
	}
}

// Balance 一个账号的额度快照（两种口径二选一，单位见 Unit）。
//
// 为什么不合成一个数：国内是积分、国际是美元，上游两套字段不同名（credits_limit vs
// basic_usage_limit）且**不可换算**。硬折算会造出一个两边都不准的数字。
type Balance struct {
	Unit   string // "credit"（默认）| "usd"
	Remain int64  // 积分口径
	Total  int64
	// 积分桶（国内口径）：Daily=每日赠送/限时，其余=永久（月会员/奖励/充值）。
	// v1 balance 是唯一提供拆分的地方；setting_info 只给总额时这些字段保持旧值。
	Daily, DailyToday, Monthly, Reward, Topup int64
	// Chargeable 上游实际可扣费额度；ChargeableKnown=false 时视为未知、回落 Remain。
	Chargeable      int64
	ChargeableKnown bool
	// 口径标记：四桶是否权威拆分、今日发放额是否已观测。
	BucketsExact    bool
	DailyTodayKnown bool
	// 冻结/企业保留标记：为 true 时对应桶不计入可花费余额。
	TopupFrozen        bool
	FrozenTopup        int64
	EnterpriseReserved bool
	EnterpriseTopup    int64
	// ExtrasKnown=false 表示本次快照没有权威的冻结/企业/归属字段（setting_info
	// 回退路径），SetBalance 会保留上一次 v1 快照的对应值而不是清空。
	ExtrasKnown bool
	// 余额归属（串号检测）。
	OwnerType     string
	OwnerID       string
	OwnerMismatch bool
	// 美元口径（Unit="usd"）。Free plan 实测 used=0.00059，必须留小数。
	UsedUSD  float64
	LimitUSD float64
}

// SetBalance 写一个账号的额度快照。
//
// unit 为空按 credit 处理：走老逻辑不会把国际号写成 usd。
func (p *Pool) SetBalance(uid string, b Balance, expire int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	unit := b.Unit
	if unit == "" {
		unit = "credit"
	}
	wasMismatch := e.ownerMismatch
	e.unit, e.usedUSD, e.limitUSD = unit, b.UsedUSD, b.LimitUSD
	if unit == "usd" {
		// 美元号：credits 留 0（没有积分这回事），余额看 usedUSD/limitUSD。
		// 不把美元塞进 credits —— 那会让「积分」列显示一个不是积分的数。
		e.credits, e.creditsTotal = 0, 0
		e.daily, e.dailyToday, e.monthly, e.reward, e.topup = 0, 0, 0, 0, 0
		e.chargeable, e.chargeableKnown = 0, false
		e.dailyTodayKnown, e.dailyTodayDate = false, ""
		e.topupFrozen, e.frozenTopup = false, 0
		e.enterpriseReserved, e.enterpriseTopup = false, 0
		e.ownerType, e.ownerID, e.ownerMismatch = "", "", false
	} else {
		e.credits, e.creditsTotal = b.Remain, b.Total
		e.daily, e.monthly, e.reward, e.topup = b.Daily, b.Monthly, b.Reward, b.Topup
		// DailyToday 只在「确实观测到」时覆盖：v1 balance 不含今日发放额，
		// 但它返回时会把之前由流水算出的值清零，面板「今日已用」就会凭空回 0。
		// 同一天内保留旧值；跨过午夜后的第一份未知快照才清空。
		// 用东八区日期而不是容器本地时区：上游每日积分按 CST 00:00 发放，
		// 面板/选号也必须以同一个「今天」为准。
		today := time.Now().In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
		switch {
		case b.DailyTodayKnown:
			e.dailyToday, e.dailyTodayKnown, e.dailyTodayDate = b.DailyToday, true, today
		case e.dailyTodayKnown && e.dailyTodayDate == today:
			// 保留今天已经算出来的值。
		default:
			e.dailyToday, e.dailyTodayKnown, e.dailyTodayDate = 0, false, ""
		}
		e.chargeable, e.chargeableKnown = b.Chargeable, b.ChargeableKnown
		e.bucketsExact = b.BucketsExact
		// 冻结/企业/归属只有 v1 balance 才有。setting_info 回退快照没带这些字段时
		// 保留上一次权威快照，不能拿空值把「充值冻结」清掉（否则冻结积分又变成可花）。
		if b.ExtrasKnown {
			e.topupFrozen, e.frozenTopup = b.TopupFrozen, b.FrozenTopup
			e.enterpriseReserved, e.enterpriseTopup = b.EnterpriseReserved, b.EnterpriseTopup
			e.ownerType, e.ownerID, e.ownerMismatch = b.OwnerType, b.OwnerID, b.OwnerMismatch
			if b.OwnerMismatch && !wasMismatch {
				// 只在「正常 → 串号」的跳变时记一条，避免每 5 分钟刷新刷屏。
				log.Printf("[pool] uid=%s 余额归属校验失败：owner_id=%s（owner_type=%s）与账号不一致，疑似凭证串号",
					uid, b.OwnerID, b.OwnerType)
			}
		}
		e.usedUSD, e.limitUSD = 0, 0
	}
	e.expire = expire
	e.creditsKnown = true
	p.saveLocked()
}

// SetExpireCredits 写「那个到期时刻会作废多少分」。
//
// 与 SetBalance 分开是因为它来自流水而不是余额接口：余额只需要一次请求，而算这个要拉
// 一次积分流水——廉价路径不该被迫多打一次上游。
func (p *Pool) SetExpireCredits(uid string, credits int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.expireCredits = credits
		p.saveLocked()
	}
}

// Cooldown 冷却账号至 now+d（通用入口：显式冷却走它）。
func (p *Pool) Cooldown(uid string, kind CoolKind, d time.Duration, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cooldownLocked(uid, d, reason)
}

// cooldownLocked 调用方须持 p.mu（时长可能取自 p.lim，必须在锁内求值）。
func (p *Pool) cooldownLocked(uid string, d time.Duration, reason string) {
	if e, ok := p.byUID[uid]; ok {
		e.setCooldownLocked(time.Now().Add(d), reason)
		e.errCount = 0
	}
	p.saveLocked()
}

// setCooldownLocked 网关冷却只延长、不缩短（模块头承诺的「不叠加：取更长者」，也是
// Cooldown 的做法）。四种失败路径都走它：并发请求下 12h 的 plan 硬冷却曾被随后
// 一次 60s 软冷却改写成 60s，号提前回池被再选中 → 重复打 1005/429，面板原因也被改写。
// 提前解除冷却只有显式路径（ClearCooldown / 面板按钮）。
func (e *entry) setCooldownLocked(until time.Time, reason string) {
	if until.After(e.until) {
		e.until, e.reason = until, reason
	}
}

// Disable 永久禁用（session 失效），需人工重登后手工恢复或文件替换。
func (p *Pool) Disable(uid, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.disabled = true
		e.reason = reason
	}
	p.saveLocked()
}

// sessionDeadThreshold 固定为 1：401 凭证失效是明确终态，任何路径（对话请求、刷新
// token、批量刷新积分/其他批量接口）遇到都立即禁用账号，不再等连续多次。
// 若账号有保存密码，调度器密码续期/面板密码登录成功会把账号重新启用（见 Enable）。
const sessionDeadThreshold = 1

// SessionDeadThreshold 暴露失效即禁用的阈值（日志与文档引用）。
func SessionDeadThreshold() int { return sessionDeadThreshold }

// NoteSessionDead 记一次 session 失效（401 凭证失效）：凭证已不可用，立即禁用账号。
// 返回 true 表示本次触发了禁用（调用方据此打日志）。
func (p *Pool) NoteSessionDead(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	e.sessionDeadFails++
	if e.disabled {
		p.saveLocked()
		return false // 已禁用：不重复写原因/日志
	}
	e.disabled = true
	e.reason = "session dead"
	p.saveLocked()
	return true
}

// ClearSessionDead 清零连续失效计数（刷新/调用成功即调用）。
// 计数本来为 0 时不写状态文件，避免热路径每请求落盘。
func (p *Pool) ClearSessionDead(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok || e.sessionDeadFails == 0 {
		return
	}
	e.sessionDeadFails = 0
	p.saveLocked()
}

// SetDeviceUntrusted 记录上游会话设备状态是否 suspicious（仅面板提示，不影响选号）。
func (p *Pool) SetDeviceUntrusted(uid string, untrusted bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok && e.deviceUntrusted != untrusted {
		e.deviceUntrusted = untrusted
		p.saveLocked()
	}
}

// Enable 重新启用被禁用的账号：清禁用标记、连续失效计数与冷却，让它下一轮就能被选中。
// 没有它，被误判禁用的号只能「移除 + 重登」（Add 对已知 uid 保留旧状态，不会自己解禁）。
func (p *Pool) Enable(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	e.disabled = false
	e.reason = ""
	e.until = time.Time{}
	e.errCount = 0
	e.degradeCount = 0
	e.breakerStreak = 0
	e.softStreak = 0
	e.riskStreak = 0
	e.restrictedStreak = 0
	e.sessionDeadFails = 0
	p.saveLocked()
	return true
}

// SetPreferred 设置/取消「优先消耗」标记（持久化到 state.json）。
// 优先组内的选择仍走加权随机/防撞号，只是候选集被缩到优先组——有优先号可用时
// 其余账号一个请求都不会被打到，直到优先组全部不可用（禁用/冷却/在途满/被 tried 排除）。
func (p *Pool) SetPreferred(uid string, on bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	e.preferred = on
	p.saveLocked()
	return true
}

// PreferredUIDs 返回所有被标成「优先消耗」的 uid（按 uid 排序，稳定输出）。
func (p *Pool) PreferredUIDs() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, 2)
	for uid, e := range p.byUID {
		if e.preferred {
			out = append(out, uid)
		}
	}
	sort.Strings(out)
	return out
}

// ClearCooldown 解除冷却。禁用账号保持原状。
func (p *Pool) ClearCooldown(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok || e.disabled {
		return false
	}
	e.until = time.Time{}
	e.reason = ""
	e.errCount = 0
	e.degradeCount = 0
	e.breakerStreak = 0
	e.softStreak = 0
	e.riskStreak = 0
	e.restrictedStreak = 0
	p.saveLocked()
	return true
}

// Remove 从池中删除账号。文件由调用方删除。
func (p *Pool) Remove(uid string) (*auth.Auth, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return nil, false
	}
	delete(p.byUID, uid)
	p.saveLocked()
	return e.a, true
}

// NoteError 记一次"罚号失败"（429/5xx/传输层）：连败达 breaker_threshold 触发熔断，
// 出池时长按触发次数指数退避（base × 2^(n-1)），封顶 breaker_cooldown_max。
//
// 为什么退避：反复撞同一个号的上游故障会让它刚出池就再被打穿，倍增加长才有静默期。
func (p *Pool) NoteError(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	e.errCount++
	if e.errCount < p.lim.BreakerThreshold {
		p.saveLocked()
		return
	}
	e.errCount = 0
	e.breakerStreak++
	d := p.lim.BreakerCooldown << (e.breakerStreak - 1)
	if d <= 0 || d > p.lim.BreakerCooldownMax {
		d = p.lim.BreakerCooldownMax
	}
	e.setCooldownLocked(time.Now().Add(d), fmt.Sprintf("breaker x%d", e.breakerStreak))
	p.saveLocked()
}

// NoteDegrade 记一次"不罚号失败"（4xx 参数/超时以外的客户端侧问题）：连败达
// degrade_threshold 临时出池，时长固定（不指数退避、也不叠加），超 degrade_cooldown_max 才钳制。
func (p *Pool) NoteDegrade(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	e.degradeCount++
	if e.degradeCount < p.lim.DegradeThreshold {
		p.saveLocked()
		return
	}
	e.degradeCount = 0
	d := p.lim.DegradeCooldown
	if d > p.lim.DegradeCooldownMax {
		d = p.lim.DegradeCooldownMax
	}
	e.setCooldownLocked(time.Now().Add(d), "degraded")
	p.saveLocked()
}

// CooldownSoft 软限流冷却（429/404）：基数软冷却 × 2^(n-1)，封顶 soft_cooldown_max。
// 连续被限流的号需要比单次更长的静默期，否则只是把 429 摊薄。
func (p *Pool) CooldownSoft(uid, reason string, retryAfter time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return
	}
	// 同一冷却窗口内的重复 429 只记一次退避：一个请求的多个并发在途、或同一限流窗口
	// 里连续失败，几十毫秒内能打进来好几次；每次都 +1 是指数翻倍，一次窗口就能把号
	// 罚到 soft_rate_max（2h）——用户看到的就是「动不动冷却」。
	if time.Now().Before(e.until) && e.reason == reason {
		return
	}
	e.softStreak++
	d := p.lim.SoftCooldown << (e.softStreak - 1)
	if retryAfter > d {
		// 上游明确给了 retryAfterSeconds 时以它为准：猜得比上游久会白白缩池，
		// 猜得比它短只会再吃一次 429（并继续指数退避）。
		d = retryAfter
	}
	if d <= 0 || d > p.lim.SoftCooldownMax {
		d = p.lim.SoftCooldownMax
	}
	e.setCooldownLocked(time.Now().Add(d), reason)
	e.errCount = 0
	p.saveLocked()
}

// 200109 风控锁的递增冷却阶梯。
//
// 实测（2026-12-25/26 请求归档）：修复出站指纹后，200109 锁定到恢复的间隔中位约
// 2.5h、p90 约 2.7h、最长约 7.4h。旧阶梯从 1m 起步，在锁定期内反复探测会持续命中
// 200109 并把档位推到 12h（状态里 83 个号到第 9 档），同时重试本身还会加重风控。
// 因此第一档直接给 3h（覆盖多数号），仍锁定再 6h（累计 9h，覆盖最长观察值），
// 第三次起 12h 封顶；期间成功一次即清零。
var riskCooldownLadder = []time.Duration{
	3 * time.Hour,  // 第 1 次
	6 * time.Hour,  // 第 2 次
	12 * time.Hour, // 第 3 次及以后（封顶）
}

// 200114「当前请求无权访问模型服务」是账号级模型服务限制：实测 49 个命中账号在
// 两天归档里 0 个自行恢复，属于近似终态。首次给 6h 冷却；冷却到期后再次命中
// （连续第 2 次）直接自动禁用，避免每个周期都拿它去撞一次 403。
const (
	modelRestrictedCooldown     = 6 * time.Hour
	modelRestrictedDisableAfter = 2
)

func riskCooldownFor(streak int) time.Duration {
	if streak < 1 {
		streak = 1
	}
	if streak > len(riskCooldownLadder) {
		streak = len(riskCooldownLadder)
	}
	return riskCooldownLadder[streak-1]
}

// RiskCooldownSteps 暴露递增冷却阶梯（面板文案/日志/测试引用）。
func RiskCooldownSteps() []time.Duration {
	out := make([]time.Duration, len(riskCooldownLadder))
	copy(out, riskCooldownLadder)
	return out
}

// CooldownRisk 记录一次 200109 风控锁：按连续命中次数取递增冷却时长，
// 不与其他冷却叠加（取更长者）。同一冷却窗口内并发/重复命中不升档。
func (p *Pool) CooldownRisk(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		p.cooldownRiskLocked(e, false)
	}
}

// cooldownRiskLocked force=true 用于主动测活：即使当前仍在冷却窗口内也按新命中升档。
func (p *Pool) cooldownRiskLocked(e *entry, force bool) {
	// 同一风控窗口内的并发/重复命中不叠加退避档位：一个请求换号重试或并发在途
	// 可能在几秒内对同一个号报多次 200109，每次都 +1 会瞬间推到最高档。
	if !force && time.Now().Before(e.until) && e.reason == "risk_lock" {
		return
	}
	e.riskStreak++
	if e.riskStreak > len(riskCooldownLadder) {
		e.riskStreak = len(riskCooldownLadder)
	}
	d := riskCooldownFor(e.riskStreak)
	e.setCooldownLocked(time.Now().Add(d), "risk_lock")
	e.errCount = 0
	p.saveLocked()
}

// CooldownModelRestricted 记录一次 200114 模型服务受限：首次冷却 6h；连续第 2 次
// 自动禁用（返回 true），避免持续拿终态账号撞 403。
func (p *Pool) CooldownModelRestricted(uid string) (disabled bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	return p.cooldownModelRestrictedLocked(e, false)
}

func (p *Pool) cooldownModelRestrictedLocked(e *entry, force bool) (disabled bool) {
	if !force && time.Now().Before(e.until) && e.reason == "model_restricted" {
		return e.disabled
	}
	e.restrictedStreak++
	if e.restrictedStreak >= modelRestrictedDisableAfter {
		e.disabled = true
		e.until = time.Time{}
		e.reason = "200114 无权访问模型服务（自动禁用）"
		e.riskStreak = 0
		e.errCount = 0
		log.Printf("[pool] %s 连续 %d 次 200114 模型服务受限，自动禁用", e.a.UID, e.restrictedStreak)
		p.saveLocked()
		return true
	}
	e.setCooldownLocked(time.Now().Add(modelRestrictedCooldown), "model_restricted")
	e.riskStreak = 0
	e.errCount = 0
	p.saveLocked()
	return false
}

// ApplyProbeResult 根据一次主动测活的结果更新账号状态。
// kind: ok | risk_lock | model_restricted | disabled | session_dead | other。
// 返回是否触发禁用（用于调用方日志/汇报）。
//
// 注意：冷却期内主动测活仍失败时不额外升档（保持原冷却），避免用户点一次「测活」
// 就把账号又推高一档；冷却到期后的正常请求/测活失败才按阶梯升档。
func (p *Pool) ApplyProbeResult(uid, kind string) (disabled bool) {
	switch kind {
	case "ok":
		p.ClearCooldown(uid)
	case "risk_lock":
		p.mu.Lock()
		if e, ok := p.byUID[uid]; ok {
			if time.Now().Before(e.until) && e.reason == "risk_lock" {
				// 仍在冷却窗口内：保持原冷却，不额外升档。
			} else {
				p.cooldownRiskLocked(e, false)
			}
		}
		p.mu.Unlock()
	case "model_restricted":
		p.mu.Lock()
		if e, ok := p.byUID[uid]; ok {
			if time.Now().Before(e.until) && e.reason == "model_restricted" {
				// 仍在冷却窗口内：保持原冷却。
			} else {
				disabled = p.cooldownModelRestrictedLocked(e, false)
			}
		}
		p.mu.Unlock()
	case "disabled":
		p.Disable(uid, "platform account unavailable")
		return true
	case "session_dead":
		return p.NoteSessionDead(uid)
	}
	return disabled
}

// CooldownPlan 1005 权益不足的硬冷却（plan_credit，固定时长不叠加）。
//
// 时长在**锁内**取：原写法 p.Cooldown(uid, CoolPlan, p.lim.PlanCooldown, …) 的实参在进锁前
// 求值，与 ApplyLimits 的整结构体写入（面板热改配置）构成数据竞争（-race 实测报警）。
func (p *Pool) CooldownPlan(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cooldownLocked(uid, p.lim.PlanCooldown, "plan 权益不足")
}

// NoteSuccess 成功请求重置连败计数与退避档位（成功即认为账号恢复正常）。
func (p *Pool) NoteSuccess(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		// breakerStreak/softStreak/degradeCount 持久化在 state.json（errCount 只在内存）：
		// 清了持久字段就必须落盘，否则崩在下次落盘前会带着虚高退避档位回来（下次一次 429
		// 跳到高档位）。成功是热路径，所以只在真清了持久字段时才写一次。
		persisted := e.degradeCount != 0 || e.breakerStreak != 0 || e.softStreak != 0 || e.restrictedStreak != 0
		e.errCount, e.degradeCount, e.breakerStreak, e.softStreak = 0, 0, 0, 0
		// 风控锁冷却期内并发在途的另一次成功不能把 riskStreak 清零（否则下次命中
		// 永远从最低档开始）；只有冷却已过期的正常成功才清档位。
		if e.riskStreak != 0 && (e.until.IsZero() || !time.Now().Before(e.until)) {
			e.riskStreak = 0
			persisted = true
		}
		if e.restrictedStreak != 0 && (e.until.IsZero() || !time.Now().Before(e.until)) {
			e.restrictedStreak = 0
			persisted = true
		}
		if persisted {
			p.saveLocked()
		}
	}
}

// Status 查询单账号状态。
func (p *Pool) Status(uid string) (Status, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return Status{}, false
	}
	return p.statusOf(uid, e), true
}

// AuthByUID 返回账号的完整凭证（给调度器/运维接口用）。
func (p *Pool) AuthByUID(uid string) *auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.byUID[uid]; ok {
		return e.a
	}
	return nil
}

// List 返回所有账号状态（按 UID 排序，稳定输出）。
func (p *Pool) List() []Status {
	p.mu.RLock()
	defer p.mu.RUnlock()
	uids := make([]string, 0, len(p.byUID))
	for uid := range p.byUID {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	out := make([]Status, 0, len(uids))
	for _, uid := range uids {
		out = append(out, p.statusOf(uid, p.byUID[uid]))
	}
	return out
}

func (p *Pool) statusOf(uid string, e *entry) Status {
	now := time.Now()
	phone, nation, invited := "", "", ""
	if e.a != nil {
		phone, nation = e.a.PhoneValue()
		invited = e.a.InvitedByValue()
	}
	return Status{
		UID:                uid,
		Nickname:           e.a.Nickname,
		Realm:              e.a.Realm(),
		Credits:            e.credits,
		CreditsKnown:       e.creditsKnown,
		Daily:              e.daily,
		DailyToday:         e.dailyToday,
		Monthly:            e.monthly,
		Reward:             e.reward,
		Topup:              e.topup,
		Chargeable:         e.chargeable,
		ChargeableKnown:    e.chargeableKnown,
		BucketsExact:       e.bucketsExact,
		DailyTodayKnown:    e.dailyTodayKnown,
		TopupFrozen:        e.topupFrozen,
		FrozenTopup:        e.frozenTopup,
		EnterpriseReserved: e.enterpriseReserved,
		EnterpriseTopup:    e.enterpriseTopup,
		OwnerType:          e.ownerType,
		OwnerID:            e.ownerID,
		OwnerMismatch:      e.ownerMismatch,
		Phone:              phone,
		NationCode:         nation,
		InvitedBy:          invited,
		CreditsTotal:       e.creditsTotal,
		Expire:             e.expire,
		ExpireCredits:      e.expireCredits,
		CreditUnit:         e.unit,
		UsedUSD:            e.usedUSD,
		LimitUSD:           e.limitUSD,
		Cooling:            !e.until.IsZero() && now.Before(e.until),
		Until:              e.until,
		Reason:             e.reason,
		Disabled:           e.disabled,
		DeviceUntrusted:    e.deviceUntrusted,
		RiskStreak:         e.riskStreak,
		RestrictedStreak:   e.restrictedStreak,
		Preferred:          e.preferred,
		ErrCount:           e.errCount,
		Degraded:           e.degradeCount,
		InFlight:           e.inFlight,
	}
}

// ---------------------------------------------------------------------------
// 持久化
// ---------------------------------------------------------------------------

func (p *Pool) load() {
	raw, err := os.ReadFile(p.stateFp)
	if err != nil {
		return
	}
	var sf stateFile
	if err := json.Unmarshal(raw, &sf); err != nil {
		// 静默从零点开始 = 禁用/冷却/积分全丢，还看不出发生过什么。
		// 备份现场再重建：上一次保存留下的好文件不会被下一次保存盖掉。
		bak := p.stateFp + ".corrupt"
		if rerr := os.Rename(p.stateFp, bak); rerr != nil {
			log.Printf("[pool] state %s 解析失败且备份失败(%v)，本轮按空状态启动: %v", p.stateFp, rerr, err)
			return
		}
		log.Printf("[pool] state %s 解析失败（%v），已备份为 %s 并按空状态启动（禁用/冷却/积分需重新累积）", p.stateFp, err, bak)
		return
	}
	for uid, s := range sf.Accounts {
		creditsKnown := s.Credits != 0
		if s.CreditsKnown != nil {
			creditsKnown = *s.CreditsKnown
		}
		// 旧版风控冷却首次命中就是固定 6h（且可能 12h），升级到递增阶梯后把存量
		// risk_lock 截止时刻钳到当前档位上限，避免旧状态继续把整池锁到数小时后。
		until, riskStreak := s.Until, s.Risk
		if s.Reason == "risk_lock" {
			// 旧版短阶梯（1m 起步）在锁定期内反复探测，把大量账号推到第 9 档（12h）；
			// 新阶梯只有 3 档，存量超档的一律回到首档（3h），避免继续被旧状态锁 10h+。
			if riskStreak < 1 || riskStreak > len(riskCooldownLadder) {
				riskStreak = 1
			}
			if target := time.Now().Add(riskCooldownFor(riskStreak)); until.After(target) {
				until = target
			}
		}
		p.byUID[uid] = &entry{
			a:                  &auth.Auth{Data: auth.Data{UID: uid}}, // placeholder，Add 时会换成完整凭证
			credits:            s.Credits,
			creditsKnown:       creditsKnown,
			creditsTotal:       s.CreditsTotal,
			expire:             s.Expire,
			expireCredits:      s.ExpireCredits,
			disabled:           s.Disabled,
			deviceUntrusted:    s.DeviceUntrusted,
			preferred:          s.Preferred,
			reason:             s.Reason,
			until:              until,
			breakerStreak:      s.Breaker,
			softStreak:         s.Soft,
			riskStreak:         riskStreak,
			restrictedStreak:   s.Restricted,
			degradeCount:       s.Degrade,
			sessionDeadFails:   s.SessDead,
			unit:               s.Unit,
			usedUSD:            s.UsedUSD,
			limitUSD:           s.LimitUSD,
			daily:              s.Daily,
			dailyToday:         s.DailyToday,
			monthly:            s.Monthly,
			reward:             s.Reward,
			topup:              s.Topup,
			chargeable:         s.Chargeable,
			chargeableKnown:    s.ChargeableKnown,
			bucketsExact:       s.BucketsExact,
			dailyTodayKnown:    s.DailyTodayKnown,
			dailyTodayDate:     s.DailyTodayDate,
			topupFrozen:        s.TopupFrozen,
			frozenTopup:        s.FrozenTopup,
			enterpriseReserved: s.EnterpriseReserved,
			enterpriseTopup:    s.EnterpriseTopup,
			ownerType:          s.OwnerType,
			ownerID:            s.OwnerID,
			ownerMismatch:      s.OwnerMismatch,
		}
	}
}

func (p *Pool) saveLocked() {
	if p.stateFp == "" {
		return
	}
	sf := stateFile{Accounts: map[string]stateAccount{}}
	for uid, e := range p.byUID {
		creditsKnown := e.creditsKnown
		sf.Accounts[uid] = stateAccount{
			Credits:            e.credits,
			CreditsKnown:       &creditsKnown,
			CreditsTotal:       e.creditsTotal,
			Expire:             e.expire,
			ExpireCredits:      e.expireCredits,
			Disabled:           e.disabled,
			DeviceUntrusted:    e.deviceUntrusted,
			Preferred:          e.preferred,
			Reason:             e.reason,
			Until:              e.until,
			Breaker:            e.breakerStreak,
			Soft:               e.softStreak,
			Risk:               e.riskStreak,
			Restricted:         e.restrictedStreak,
			Degrade:            e.degradeCount,
			SessDead:           e.sessionDeadFails,
			Unit:               e.unit,
			UsedUSD:            e.usedUSD,
			LimitUSD:           e.limitUSD,
			Daily:              e.daily,
			DailyToday:         e.dailyToday,
			Monthly:            e.monthly,
			Reward:             e.reward,
			Topup:              e.topup,
			Chargeable:         e.chargeable,
			ChargeableKnown:    e.chargeableKnown,
			BucketsExact:       e.bucketsExact,
			DailyTodayKnown:    e.dailyTodayKnown,
			DailyTodayDate:     e.dailyTodayDate,
			TopupFrozen:        e.topupFrozen,
			FrozenTopup:        e.frozenTopup,
			EnterpriseReserved: e.enterpriseReserved,
			EnterpriseTopup:    e.enterpriseTopup,
			OwnerType:          e.ownerType,
			OwnerID:            e.ownerID,
			OwnerMismatch:      e.ownerMismatch,
		}
	}
	raw, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return
	}
	if dir := filepath.Dir(p.stateFp); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	// safefile.Write：临时文件 fsync 后才 rename，掉电不会留下长度对、内容全零的状态盘。
	if err := safefile.Write(p.stateFp, raw, 0o600); err != nil {
		log.Printf("[pool] 状态落盘失败（冷却/禁用标记可能在重启后丢失）: %v", err)
	}
}
