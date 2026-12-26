// Package proxy 短效代理 IP 池（与具体供应商解耦：Provider 接口 + 通用管理逻辑）。
//
// 设计目标（独立包，可直接迁移到其它项目）：
//   - Provider：负责「取 IP / 验活 / 余额」的供应商适配（内置快代理私密代理实现）；
//   - Pool：共享并发槽位池。每个 IP 有 ip_capacity_concurrency 个并发槽位，按请求动态
//     分配/释放，不绑定账号；请求失败/风控/单次验活失败不提前释放；到期先实际验活，
//     确认不可用或主动验活连续失败才释放，另外支持人工释放。
package proxy

import (
	"context"
	"time"
)

// ProxyIP 一个代理出口。
type ProxyIP struct {
	// Addr host:port（HTTP/HTTPS 代理）。
	Addr string `json:"addr"`
	// Username/Password 供应商鉴权（可空：IP 白名单模式）。
	Username string `json:"-"`
	Password string `json:"-"`
	// AcquiredAt/ExpiresAt 生命周期（本地时间；ExpiresAt 优先用供应商返回的真实到期时间）。
	AcquiredAt time.Time `json:"acquired_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	// State active | expired | released（生命周期只由 TTL/人工释放结束）
	State string `json:"state"`
	// Healthy 最近一次主动验活结果；只影响分配优先级，不释放 IP。
	Healthy bool `json:"healthy"`
	// InFlight 当前已占用的并发槽位数（<= ip_capacity_concurrency）。
	InFlight int `json:"in_flight"`
	// PeakInFlight 生命周期内峰值槽位占用（面板观察容量用）。
	PeakInFlight int `json:"peak_in_flight,omitempty"`
	// ReleasedAt / ReleaseReason 人工释放的时刻与原因。
	ReleasedAt    time.Time `json:"released_at,omitempty"`
	ReleaseReason string    `json:"release_reason,omitempty"`
	// ExpireSource 剩余有效期来源：provider=getdpsvalidtime / ttl=兜底 TTL / verified=到期验活延长。
	ExpireSource string `json:"expire_source,omitempty"`
	// RecentAccounts 最近使用过该 IP 的账号（仅展示，不是绑定；不参与路由）。
	RecentAccounts []string `json:"recent_accounts,omitempty"`
	// 统计（失败/风控只记数，不摘除）
	Requests   int64 `json:"requests"`
	Success    int64 `json:"success"`
	Fail       int64 `json:"fail"`
	Tokens     int64 `json:"tokens"`
	RiskLocks  int64 `json:"risk_locks"`
	ConsecFail int   `json:"consec_fail"`
	// HealthFailStreak 连续主动验活失败次数（验活成功清零）。
	HealthFailStreak int `json:"health_fail_streak,omitempty"`
	// UnhealthyUntil 请求失败熔断/隔离截止时间（临时不参与分配，不释放；过期后回到候选等待验活）。
	UnhealthyUntil time.Time `json:"unhealthy_until,omitempty"`
	// Isolated 因失败窗口被隔离（仅面板展示与分配判定，不是生命周期结束）。
	Isolated bool `json:"isolated,omitempty"`
	// RecentFailures 最近失败时间戳（滑动窗口统计用，持久化可省略但保留便于面板/调试）。
	RecentFailures []time.Time `json:"-"`
	// RecentTransportFails 最近传输层失败时间戳（连接失败/超时/EOF/Proxy Failed）。
	RecentTransportFails []time.Time `json:"-"`
	LastUsedAt           time.Time   `json:"last_used_at,omitempty"`
	LastCheckAt          time.Time   `json:"last_check_at,omitempty"`
	Source               string      `json:"source,omitempty"`
	// 供应商侧剩余可提取数量（可选，面板展示用）。
	OrderLeft int `json:"order_left,omitempty"`
}

// Lease 一次请求占用的代理出口槽位。Release 幂等；nil/直连租约 Release 为空操作。
type Lease struct {
	Exit     *ProxyExitRef
	released func()
}

// ProxyExitRef 出口地址与鉴权（对外暴露的轻量结构，避免调用方依赖内部细节）。
type ProxyExitRef struct {
	Addr     string
	Username string
	Password string
}

// Release 释放槽位（幂等）。
func (l *Lease) Release() {
	if l != nil && l.released != nil {
		l.released()
	}
}

// BalanceInfo 供应商余额快照（按量付费订单）。
// Remain 剩余去重量，Fetch 剩余提取量；任一耗尽都不能继续提取（不支持时为 -1）。
type BalanceInfo struct {
	Remain int `json:"remain"`
	Fetch  int `json:"fetch"`
}

// Provider 代理供应商适配接口。实现必须并发安全。
type Provider interface {
	// Name 供应商名（kuaidaili / generic ...）。
	Name() string
	// Fetch 拉取 n 个新代理（n>0）。返回的 ProxyIP 至少填 Addr（及 Username/Password）。
	Fetch(ctx context.Context, n int) ([]ProxyIP, error)
	// CheckAlive 批量验活：返回仍可用的 addr 集合。实现可调供应商官方接口，
	// 也可走本地探测；不支持时返回 nil, nil（由 Pool 走本地探测兜底）。
	CheckAlive(ctx context.Context, addrs []string) (alive []string, err error)
	// ValidSeconds 查询指定代理的剩余有效期（秒）；不支持返回 nil, nil。
	ValidSeconds(ctx context.Context, addrs []string) (map[string]int64, error)
	// Balance 剩余可提取 IP 数（按量付费）；不支持返回 -1, nil。
	Balance(ctx context.Context) (int, error)
	// BalanceDetail 完整余额（去重量 + 提取量）；不支持返回 -1 字段。
	BalanceDetail(ctx context.Context) (BalanceInfo, error)
}

// Config 代理池运行参数（热改）。
type Config struct {
	Enabled bool `json:"enabled"`
	// DirectMaxConcurrency 原生直连容量：在飞并发低于该值时不取 IP。
	DirectMaxConcurrency int `json:"direct_max_concurrency"`
	// IPCapacityConcurrency 单个代理 IP 的并发槽位数（同时在飞请求上限；0 回落默认 15）。
	IPCapacityConcurrency int `json:"ip_capacity_concurrency"`
	// MaxIPs 同时在线的最大 IP 数（0 = 不限制，但供应商配额兜底）。
	MaxIPs int `json:"max_ips"`
	// TTLSeconds 单个 IP 预期寿命（未拿到真实到期时间时的兜底）；到期后淘汰，按需再取新 IP。
	TTLSeconds int `json:"ttl_seconds"`
	// CheckIntervalSeconds 主动验活间隔（0 = 关闭主动验活）。
	CheckIntervalSeconds int `json:"check_interval_seconds"`
	// ProbeURL 本地验活探测地址（用真实经代理请求确认出口可用）；空 = 使用内置默认探测地址。
	ProbeURL string `json:"probe_url"`
	// FallbackDirect 代理全失效（无可用 IP）时是否回退原生直连。
	// true（默认）= 保证请求可用；false = 宁可返回 503 也不走本机出口。
	FallbackDirect bool `json:"fallback_direct"`
}

// DefaultConfig 经济模式默认：低峰直连（≤10 并发），超阈值才取 IP，
// 单 IP 15 个并发槽位，最多 8 个 IP，TTL 2h，每 60s 验活。
func DefaultConfig() Config {
	return Config{
		Enabled:               false,
		DirectMaxConcurrency:  10,
		IPCapacityConcurrency: 15,
		MaxIPs:                8,
		TTLSeconds:            7200,
		CheckIntervalSeconds:  60,
		FallbackDirect:        true,
	}
}

// Stats 运行快照（面板展示用）。
type Stats struct {
	Enabled       bool      `json:"enabled"`
	ActiveIPs     int       `json:"active_ips"`
	TotalAcq      int64     `json:"total_acquired"`
	TotalReqs     int64     `json:"total_requests"`
	TotalFail     int64     `json:"total_fail"`
	TotalRisk     int64     `json:"total_risk_locks"`
	TotalReleased int64     `json:"total_released,omitempty"`
	LastAcquireAt time.Time `json:"last_acquire_at,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
	Balance       int       `json:"balance"`       // 剩余去重量，-1 = 未知
	FetchBalance  int       `json:"fetch_balance"` // 剩余提取量，-1 = 未知
	BalanceAt     time.Time `json:"balance_at,omitempty"`
	BalanceError  string    `json:"balance_error,omitempty"`
}
