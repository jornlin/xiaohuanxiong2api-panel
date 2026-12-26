package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Pool 短效代理池管理器（Provider 无关）：共享并发槽位池。
//
// 生命周期：
//   - 每个 IP 有 IPCapacityConcurrency 个并发槽位，按请求动态 Acquire/Release，
//     不绑定账号；不同账号共享同一 IP 的槽位；
//   - IP 生命周期：请求失败、200109/200114 等账号级风控、单次验活失败都不提前释放；
//     到期先实际验活，仍可用则延长，确认不可用才 expired；主动验活连续失败/人工释放
//     才 released；
//   - 主动验活更新 Healthy 标记：分配时健康 IP 优先；连续 2 次验活失败才视为
//     IP 确实不可用并自动释放（请求失败不释放）；
//   - 按需弹性：并发超过原生直连容量的差额才换算成需要的 IP 数（只按并发判定），
//     请求无槽位/跨阈值时异步扩容，后台每 10s 兜底复查；
//   - 软亲和：上次该账号使用的 IP 仍活跃且有空槽时优先选它（不保留槽位、不绑定）。
type Pool struct {
	cfg      Config
	provider Provider
	stateFp  string
	logPath  string

	mu     sync.Mutex
	ips    []*ProxyIP // active + expired/released 最近记录（保留用于面板/统计）
	byAddr map[string]*ProxyIP
	stats  Stats

	// 流量采样：在飞并发计数 + 近 60s token 环形窗口。
	loadMu       sync.Mutex
	inflight     int
	recentTokens []tokSample

	stopCh chan struct{}
	doneCh chan struct{}
	now    func() time.Time
	// lastCheck 主动验活上次执行时刻（实例级，避免多实例共享全局节流）。
	lastCheck time.Time
	// ensureMu 串行化扩容拉取，避免 tick 与请求热路径同时触发重复取 IP。
	ensureMu sync.Mutex
	// ensureThrottle/lastEnsure 热路径扩容触发节流。
	ensureThrottle sync.Mutex
	lastEnsure     time.Time
	// lastIP 软亲和：uid -> 上次成功选用的 IP 地址（仅优先，不是绑定）。
	lastIP map[string]string
	// directInflight 当前直连槽位占用（受 DirectMaxConcurrency 约束）。
	directInflight int
	// slotCond 在槽位释放时唤醒等待中的 Acquire。
	slotCond *sync.Cond
	// lastValidRefresh 上次批量刷新剩余有效期的时间（每 5 分钟一次）。
	lastValidRefresh time.Time
	// probeMu 串行化请求失败触发的定向验活，避免多个请求同时探测同一 IP。
	probeMu sync.Mutex
	// lastProbe map addr -> 上次请求失败触发验活时间（1 分钟内不重复探测）。
	lastProbe map[string]time.Time
}

type tokSample struct {
	at     time.Time
	tokens int64
}

// DefaultProbeURL 默认探测地址：经代理请求小浣熊模型目录，验证代理出口实际连通性。
const DefaultProbeURL = "https://xiaohuanxiong.com/api/web/llm/v2/model_catalog"

const (
	// autoReleaseHealthFailThreshold 连续主动验活失败次数达到该值后自动释放。
	// 请求失败（可能是账号/上游问题）不触发释放；只有主动验活（自测）连续失败
	// 才视为 IP 真的不可用。
	autoReleaseHealthFailThreshold = 2

	// failureWindow 请求失败熔断统计窗口：窗口内传输层失败达到阈值时临时隔离该 IP。
	// 隔离不等于释放：IP 仍在生命周期内，隔离到期后自动重新参与候选并由真实探测确认。
	failureWindow = 2 * time.Minute
	// transportFailIsolateThreshold 窗口内传输层失败次数达到该阈值立即隔离。
	transportFailIsolateThreshold = 2
	// failureRateMinSamples 窗口内样本数达到该值才按失败率判定（避免少量请求误伤）。
	failureRateMinSamples = 6
	// failureRateIsolateThreshold 窗口失败率达到该值隔离（0.3 = 30%）。
	failureRateIsolateThreshold = 0.3
	// isolateDuration 请求失败熔断隔离时长。
	isolateDuration = 2 * time.Minute
	// maxConsecutiveCurFailures 同一 IP 连续经代理请求失败达到该值也隔离（覆盖高失败率但非传输错误的情况）。
	maxConsecutiveCurFailures = 3
)

// NewPool 构造代理池。stateFp 为空则只在内存（不持久化）；logPath 非空时写 JSONL 生命周期日志。
func NewPool(cfg Config, provider Provider, stateFp, logPath string) *Pool {
	p := &Pool{
		cfg: cfg, provider: provider, stateFp: stateFp, logPath: logPath,
		byAddr: map[string]*ProxyIP{},
		stopCh: make(chan struct{}), doneCh: make(chan struct{}),
		now:       time.Now,
		lastIP:    map[string]string{},
		lastProbe: map[string]time.Time{},
	}
	p.slotCond = sync.NewCond(&p.mu)
	p.stats.Balance = -1
	p.stats.FetchBalance = -1
	p.load()
	go p.loop()
	return p
}

// Close 停止后台循环并落盘。
func (p *Pool) Close() {
	select {
	case <-p.stopCh:
	default:
		close(p.stopCh)
	}
	<-p.doneCh
	p.save()
}

// ApplyConfig 热改配置（Enabled / 阈值 / TTL 等）。
func (p *Pool) ApplyConfig(cfg Config) {
	wasEnabled := p.Config().Enabled
	p.mu.Lock()
	p.cfg = cfg
	p.mu.Unlock()
	// 刚启用时立即拉一次余额，面板打开即可看到订单余量。
	if cfg.Enabled && !wasEnabled && p.provider != nil {
		go p.refreshBalance()
	}
}

// LogPath 生命周期日志文件路径（空 = 未启用）。
func (p *Pool) LogPath() string { return p.logPath }

// Config 返回当前配置快照。
func (p *Pool) Config() Config {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg
}

func (p *Pool) loop() {
	defer close(p.doneCh)
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-tick.C:
			p.tick()
		}
	}
}

func (p *Pool) tick() {
	cfg := p.Config()
	if !cfg.Enabled || p.provider == nil {
		return
	}
	p.refreshActiveValidTimes()
	p.reapExpired()
	p.releaseExpiredIsolation()
	p.ensureCapacity()
	// 主动验活：按 CheckInterval 节流。
	if cfg.CheckIntervalSeconds > 0 && p.shouldCheck() {
		p.checkAlive()
	}

	// 余额刷新（低频：约每分钟一次；面板也可手动点「刷新余额」立即拉取）。
	if p.now().Unix()%100 < 10 {
		p.refreshBalance()
	}
	p.save()
}

func (p *Pool) shouldCheck() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	cfg := p.cfg
	if cfg.CheckIntervalSeconds <= 0 || len(p.ips) == 0 {
		return false
	}
	now := p.now()
	if !p.lastCheck.IsZero() && now.Sub(p.lastCheck) < time.Duration(cfg.CheckIntervalSeconds)*time.Second {
		return false
	}
	p.lastCheck = now
	return true
}

// ---- 流量采样与需求计算 ----

// BeginRequest 记一次请求开始（用于并发统计）。
func (p *Pool) BeginRequest() {
	if p == nil {
		return
	}
	p.loadMu.Lock()
	p.inflight++
	inflight := p.inflight
	p.loadMu.Unlock()
	// 请求热路径：并发跨过直连阈值时异步触发扩容，不必等下一轮 10s tick。
	// ensureCapacity 内部有互斥与额度判断，重复触发无副作用；用轻量节流避免每请求都起 goroutine。
	if inflight > p.directThreshold() && p.tryEnsure() {
		go p.ensureCapacity()
	}
}

// directThreshold 返回触发扩容的并发阈值（读配置副本）。
func (p *Pool) directThreshold() int {
	cfg := p.Config()
	if !cfg.Enabled {
		return 1 << 30
	}
	return cfg.DirectMaxConcurrency
}

// tryEnsure 对热路径扩容做 1 秒节流，返回是否允许本次触发。
func (p *Pool) tryEnsure() bool {
	p.ensureThrottle.Lock()
	defer p.ensureThrottle.Unlock()
	now := time.Now()
	if !p.lastEnsure.IsZero() && now.Sub(p.lastEnsure) < time.Second {
		return false
	}
	p.lastEnsure = now
	return true
}

// EndRequest 记一次请求结束 + 实际 token（用于吞吐统计）。
func (p *Pool) EndRequest(tokens int64) {
	if p == nil {
		return
	}
	now := p.now()
	p.loadMu.Lock()
	if p.inflight > 0 {
		p.inflight--
	}
	if tokens > 0 {
		p.recentTokens = append(p.recentTokens, tokSample{at: now, tokens: tokens})
		// 裁剪 60s 之前的样本，避免无限增长。
		cut := now.Add(-60 * time.Second)
		i := 0
		for i < len(p.recentTokens) && p.recentTokens[i].at.Before(cut) {
			i++
		}
		if i > 0 {
			p.recentTokens = append([]tokSample(nil), p.recentTokens[i:]...)
		}
	}
	p.loadMu.Unlock()
}

// SnapshotLoad 返回当前在飞并发与近 60s token 吞吐。
func (p *Pool) SnapshotLoad() (concurrency int, tokensPerMin int64) {
	now := p.now()
	cut := now.Add(-60 * time.Second)
	p.loadMu.Lock()
	defer p.loadMu.Unlock()
	var tok int64
	for _, s := range p.recentTokens {
		if s.at.After(cut) {
			tok += s.tokens
		}
	}
	return p.inflight, tok
}

// neededIPs 计算当前需要的代理 IP 数（扣除原生直连容量）。
func (p *Pool) neededIPs() int {
	cfg := p.Config()
	if !cfg.Enabled {
		return 0
	}
	conc, _ := p.SnapshotLoad()
	ipConc := cfg.IPCapacityConcurrency
	if ipConc <= 0 {
		ipConc = 15
	}
	need := 0
	if cfg.DirectMaxConcurrency >= 0 && conc > cfg.DirectMaxConcurrency {
		over := conc - cfg.DirectMaxConcurrency
		need = (over + ipConc - 1) / ipConc
	}
	if need < 0 {
		need = 0
	}
	if cfg.MaxIPs > 0 && need > cfg.MaxIPs {
		need = cfg.MaxIPs
	}
	return need
}

// ipCapacity 返回单 IP 并发槽位数（<=0 回落 15）。
func (p *Pool) ipCapacity(cfg Config) int {
	if cfg.IPCapacityConcurrency > 0 {
		return cfg.IPCapacityConcurrency
	}
	return 15
}

func (p *Pool) activeCountLocked() int {
	n := 0
	for _, ip := range p.ips {
		if ip.State == "active" && p.now().Before(ip.ExpiresAt) {
			n++
		}
	}
	return n
}

// usableCountLocked 统计当前可分配流量的活跃 IP：未隔离、健康、未到期（调用方持锁）。
func (p *Pool) usableCountLocked() int {
	now := p.now()
	n := 0
	for _, ip := range p.ips {
		if ip.State != "active" || !now.Before(ip.ExpiresAt) {
			continue
		}
		if ip.Isolated && !ip.UnhealthyUntil.IsZero() && now.Before(ip.UnhealthyUntil) {
			continue
		}
		if !ip.Healthy {
			continue
		}
		n++
	}
	return n
}

func (p *Pool) ensureCapacity() {
	cfg := p.Config()
	if p.provider == nil || !cfg.Enabled {
		return
	}
	p.ensureMu.Lock()
	defer p.ensureMu.Unlock()
	need := p.neededIPs()
	p.mu.Lock()
	have := p.activeCountLocked()
	usable := p.usableCountLocked()
	p.mu.Unlock()
	// 扩容判定按「可用 IP」（活跃且未隔离/健康）计算：隔离/不健康 IP 虽然仍占生命周期，
	// 但不能承接流量，需要及时补充备用 IP，避免隔离窗口内全量回退直连或打坏 IP。
	if need <= usable {
		return
	}
	want := need - usable
	if cfg.MaxIPs > 0 && have+want > cfg.MaxIPs {
		want = cfg.MaxIPs - have
	}
	if want <= 0 {
		return
	}
	// 并发拉取会触发供应商 -51 限频；这里串行小批量取（一次 want 个）。
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	list, err := p.provider.Fetch(ctx, want)
	if err != nil {
		p.mu.Lock()
		p.stats.LastError = err.Error()
		p.mu.Unlock()
		log.Printf("[proxy] 获取代理失败: %v", err)
		return
	}
	now := p.now()
	p.mu.Lock()
	for i := range list {
		ip := list[i]
		ip.State = "active"
		ip.Healthy = true
		ip.InFlight = 0
		ip.Isolated = false
		ip.UnhealthyUntil = time.Time{}
		ip.HealthFailStreak = 0
		ip.RecentFailures = nil
		ip.ConsecFail = 0
		if ip.ExpireSource == "" {
			ip.ExpireSource = "ttl"
		}
		ip.AcquiredAt = now
		if ip.ExpiresAt.IsZero() || !ip.ExpiresAt.After(now) {
			ttl := cfg.TTLSeconds
			if ttl <= 0 {
				ttl = 7200
			}
			ip.ExpiresAt = now.Add(time.Duration(ttl) * time.Second)
			ip.ExpireSource = "ttl"
		}
		cp := ip
		p.ips = append(p.ips, &cp)
		p.byAddr[cp.Addr] = &cp
		p.stats.TotalAcq++
		p.logEventLocked("acquire", &cp)
	}
	p.stats.LastAcquireAt = now
	p.stats.LastError = ""
	p.trimHistoryLocked()
	p.mu.Unlock()
	// 用供应商的真实剩余有效期修正 ExpiresAt（异步，避免阻塞）。
	go p.refreshValidTimes(list)
	log.Printf("[proxy] 获取 %d 个代理（需要 %d，已有 %d）: %s", len(list), need, have, summarizeAddrs(list))
}

func (p *Pool) refreshValidTimes(list []ProxyIP) {
	if p.provider == nil || len(list) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	addrs := make([]string, 0, len(list))
	for _, ip := range list {
		addrs = append(addrs, ip.Addr)
	}
	m, err := p.provider.ValidSeconds(ctx, addrs)
	if err != nil || len(m) == 0 {
		return
	}
	now := p.now()
	p.mu.Lock()
	for addr, sec := range m {
		if ip, ok := p.byAddr[addr]; ok && sec > 0 {
			ip.ExpiresAt = now.Add(time.Duration(sec) * time.Second)
			ip.ExpireSource = "provider"
		}
	}
	p.mu.Unlock()
}

// refreshActiveValidTimes 定期刷新活跃 IP 的剩余有效期（每 5 分钟一次，避免只靠首次值）。
func (p *Pool) refreshActiveValidTimes() {
	if p.provider == nil {
		return
	}
	now := p.now()
	p.mu.Lock()
	if !p.lastValidRefresh.IsZero() && now.Sub(p.lastValidRefresh) < 5*time.Minute {
		p.mu.Unlock()
		return
	}
	addrs := make([]string, 0, len(p.ips))
	for _, ip := range p.ips {
		if ip.State == "active" && now.Before(ip.ExpiresAt) {
			addrs = append(addrs, ip.Addr)
		}
	}
	p.lastValidRefresh = now
	p.mu.Unlock()
	if len(addrs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	m, err := p.provider.ValidSeconds(ctx, addrs)
	if err != nil || len(m) == 0 {
		return
	}
	now = p.now()
	p.mu.Lock()
	for addr, sec := range m {
		if ip, ok := p.byAddr[addr]; ok && ip.State == "active" && sec > 0 {
			ip.ExpiresAt = now.Add(time.Duration(sec) * time.Second)
			ip.ExpireSource = "provider"
		}
	}
	p.mu.Unlock()
}

// RefreshBalance 主动拉取供应商余额（面板「刷新余额」按钮 / 后台低频轮询共用）。
func (p *Pool) RefreshBalance() error {
	if p.provider == nil {
		return fmt.Errorf("未配置代理供应商")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := p.provider.BalanceDetail(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stats.BalanceAt = p.now()
	if err != nil {
		p.stats.BalanceError = err.Error()
		return err
	}
	if info.Remain >= 0 {
		p.stats.Balance = info.Remain
	}
	if info.Fetch >= 0 {
		p.stats.FetchBalance = info.Fetch
	}
	p.stats.BalanceError = ""
	return nil
}

// refreshBalance 后台低频刷新余额：失败只记错误，不清掉上次成功值。
func (p *Pool) refreshBalance() {
	_ = p.RefreshBalance()
}

// reapExpired 处理到期 IP：不直接释放，先实际验活确认是否真的不可用。
//   - 验活仍可用：延长 5 分钟后继续观察（以实际测试为准，不浪费生命周期）；
//   - 验活失败：标记 expired；
//   - 验活接口本身不可用（网络/限频/无 ProbeURL）：暂延长 5 分钟，下轮再试，避免误释放。
func (p *Pool) reapExpired() {
	now := p.now()
	p.mu.Lock()
	var due []string
	for _, ip := range p.ips {
		if ip.State == "active" && !now.Before(ip.ExpiresAt) {
			due = append(due, ip.Addr)
		}
	}
	p.mu.Unlock()
	if len(due) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	aliveSet, checked, unsupported := p.probeAddrsAlive(ctx, due)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, addr := range due {
		ip := p.byAddr[addr]
		if ip == nil || ip.State != "active" {
			continue
		}
		switch {
		case checked && aliveSet[addr]:
			ip.ExpiresAt = p.now().Add(5 * time.Minute)
			ip.ExpireSource = "verified"
			ip.Healthy = true
			ip.HealthFailStreak = 0
			log.Printf("[proxy] 到期验活仍可用，延长 5 分钟: %s", addr)
			p.logEventLocked("extend", ip)
		case checked:
			ip.State = "expired"
			log.Printf("[proxy] IP 到期且验活失败，标记过期: %s", addr)
			p.logEventLocked("expire", ip)
		case unsupported:
			// 供应商不支持验活且未配置 ProbeURL：没有实际测试手段，按 TTL 到期处理。
			ip.State = "expired"
			log.Printf("[proxy] IP 到期且无验活手段，按 TTL 标记过期: %s", addr)
			p.logEventLocked("expire", ip)
		default:
			// 验活接口临时失败（网络/限频）：不贸然释放，短延期重试。
			ip.ExpiresAt = p.now().Add(5 * time.Minute)
			ip.ExpireSource = "verified"
			log.Printf("[proxy] 到期验活无结果，暂延长 5 分钟: %s", addr)
		}
	}
}

// releaseExpiredIsolation 清理已到期的临时隔离标记：隔离到期后自动回到候选，
// 同时触发一次定向真实探测确认（不释放 IP，生命周期仍由 TTL/人工/验活确认决定）。
func (p *Pool) releaseExpiredIsolation() {
	now := p.now()
	p.mu.Lock()
	var expired []string
	for _, ip := range p.ips {
		if ip.State == "active" && ip.Isolated && !ip.UnhealthyUntil.IsZero() && !now.Before(ip.UnhealthyUntil) {
			ip.Isolated = false
			ip.UnhealthyUntil = time.Time{}
			expired = append(expired, ip.Addr)
			p.logEventLocked("unisolate", ip)
		}
	}
	p.mu.Unlock()
	for _, addr := range expired {
		go p.probeOne(addr)
	}
}

// probeAddrsAlive 对一组地址做实际验活：优先 Provider.CheckAlive，失败/不支持时用 ProbeURL 本地探测。
// checked=false 表示两种方式都没有可用结果（不能据此判死）。
func (p *Pool) probeAddrsAlive(ctx context.Context, addrs []string) (alive map[string]bool, checked, unsupported bool) {
	if len(addrs) == 0 {
		return map[string]bool{}, true, false
	}
	var list []string
	var err error
	if p.provider != nil {
		list, err = p.provider.CheckAlive(ctx, addrs)
	}
	if err == nil && list != nil {
		set := make(map[string]bool, len(list))
		for _, a := range list {
			set[a] = true
		}
		return set, true, false
	}
	if err != nil {
		log.Printf("[proxy] 验活接口失败，尝试本地探测: %v", err)
	}
	if local := p.localProbe(ctx, addrs); local != nil {
		set := make(map[string]bool, len(local))
		for _, a := range local {
			set[a] = true
		}
		return set, true, false
	}
	return nil, false, false
}

func (p *Pool) checkAlive() {
	p.mu.Lock()
	addrs := make([]string, 0, len(p.ips))
	for _, ip := range p.ips {
		if ip.State == "active" {
			addrs = append(addrs, ip.Addr)
		}
	}
	p.mu.Unlock()
	if len(addrs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var alive []string
	var err error
	if p.provider != nil {
		alive, err = p.provider.CheckAlive(ctx, addrs)
	}
	if err != nil {
		// Provider 验活接口失败（网络/限频）：本轮没有可信判据，跳过摘除，
		// 避免把整池 IP 在供应商抖动时全部误判为失效。
		log.Printf("[proxy] 验活接口失败，跳过本轮: %v", err)
		return
	}
	if alive == nil {
		// Provider 不支持官方验活（返回 nil, nil）：走本地探测兜底（ProbeURL）。
		alive = p.localProbe(ctx, addrs)
		if alive == nil {
			return
		}
	}
	aliveSet := map[string]bool{}
	for _, a := range alive {
		aliveSet[a] = true
	}
	// 供应商验活接口可能仍显示有效但出口实际连不通：配置了 ProbeURL 时叠加真实探测。
	if len(aliveSet) > 0 {
		checkAddrs := make([]string, 0, len(aliveSet))
		for a := range aliveSet {
			checkAddrs = append(checkAddrs, a)
		}
		if local := p.localProbe(ctx, checkAddrs); local != nil {
			localSet := map[string]bool{}
			for _, a := range local {
				localSet[a] = true
			}
			for a := range aliveSet {
				if !localSet[a] {
					aliveSet[a] = false
				}
			}
		}
	}
	now := p.now()
	p.mu.Lock()
	for _, ip := range p.ips {
		if ip.State != "active" {
			continue
		}
		ip.LastCheckAt = now
		if aliveSet[ip.Addr] {
			ip.Healthy = true
			ip.HealthFailStreak = 0
			ip.Isolated = false
			ip.UnhealthyUntil = time.Time{}
			continue
		}
		// 验活失败：先降级健康标记（分配时健康 IP 优先），不立即释放；
		// 连续多次验活失败才说明 IP 真的不可用，允许自动释放，避免继续浪费请求。
		ip.Healthy = false
		ip.HealthFailStreak++
		log.Printf("[proxy] 验活失败，标记不健康（连续 %d 次）: %s", ip.HealthFailStreak, ip.Addr)
		p.logEventLocked("unhealthy", ip)
		if ip.Isolated {
			// 隔离期内保持隔离，等待下一次真实探测确认。
			ip.UnhealthyUntil = p.now().Add(isolateDuration)
		}
		if ip.HealthFailStreak >= autoReleaseHealthFailThreshold {
			p.autoReleaseLocked(ip, "自测连续失败")
		}
	}
	p.mu.Unlock()
}

// localProbe 本地探测：经代理访问 ProbeURL，2xx/3xx/4xx 都算可达（4xx 也证明出口能连上游）。
func (p *Pool) localProbe(ctx context.Context, addrs []string) []string {
	cfg := p.Config()
	probeURL := cfg.ProbeURL
	if probeURL == "" {
		probeURL = DefaultProbeURL
	}
	alive := make([]string, 0, len(addrs))
	for _, a := range addrs {
		ip := p.byAddr[a]
		u, err := p.ProxyURL(ip)
		if err != nil {
			continue
		}
		tr := &http.Transport{Proxy: http.ProxyURL(u)}
		client := &http.Client{Timeout: 8 * time.Second, Transport: tr}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode < 500 {
				alive = append(alive, a)
			}
		}
		tr.CloseIdleConnections()
	}
	return alive
}

// ---- 路由（账号 → 代理） ----

// ProxyURL 把 ProxyIP 转成标准 proxy URL（http://user:pass@host:port）。
func (p *Pool) ProxyURL(ip *ProxyIP) (*url.URL, error) {
	if ip == nil || ip.Addr == "" {
		return nil, fmt.Errorf("empty proxy")
	}
	if ip.Username != "" {
		return url.Parse("http://" + url.QueryEscape(ip.Username) + ":" + url.QueryEscape(ip.Password) + "@" + ip.Addr)
	}
	return url.Parse("http://" + ip.Addr)
}

// FallbackAllowed 代理池当前生效时，无可用 IP 是否允许回退直连（来自配置 fallback_direct）。
func (p *Pool) FallbackAllowed() bool {
	return p.Config().FallbackDirect
}

// Acquire 为一次上游请求占用一个代理出口槽位。
//
// 槽位共享：不绑定账号，只要求 IP 活跃、未到期且 InFlight < ipCapacity。
// 选择顺序：上次该账号用的 IP（软亲和，有空槽）→ 健康优先 → 槽位负载最低 → 最旧使用（LRU）→ 地址稳定序。
// 如无可用 IP：
//   - FallbackDirect=true：返回直连租约（Exit=nil，不消耗代理槽位；直连容量满时仍允许回退，避免请求失败）；
//   - FallbackDirect=false：等待最多 500ms，仍无槽位返回 error。
//
// 无槽位或需要更多 IP 时异步触发 ensureCapacity（不阻塞请求）。
func (p *Pool) Acquire(uid string) (*Lease, error) {
	cfg := p.Config()
	if !cfg.Enabled {
		return &Lease{}, nil
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		p.mu.Lock()
		ip := p.pickIPLocked(uid, cfg)
		if ip != nil {
			ip.InFlight++
			if ip.InFlight > ip.PeakInFlight {
				ip.PeakInFlight = ip.InFlight
			}
			ip.LastUsedAt = p.now()
			p.recordRecentAccountLocked(ip, uid)
			p.lastIP[uid] = ip.Addr
			addr := ip.Addr
			release := func() {
				p.mu.Lock()
				if cur, ok := p.byAddr[addr]; ok && cur.InFlight > 0 {
					cur.InFlight--
					p.slotCond.Broadcast()
				}
				p.mu.Unlock()
			}
			var once sync.Once
			l := &Lease{
				Exit:     &ProxyExitRef{Addr: ip.Addr, Username: ip.Username, Password: ip.Password},
				released: func() { once.Do(release) },
			}
			p.mu.Unlock()
			p.triggerEnsure()
			return l, nil
		}
		// 没有可用槽位：看看是否有活跃 IP 但都满槽，或压根没有 IP（需要扩容）。
		p.mu.Unlock()
		p.triggerEnsure()
		if !cfg.FallbackDirect {
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("代理池无可用槽位（所有 IP 并发槽已满或已过期）")
			}
			time.Sleep(25 * time.Millisecond)
			continue
		}
		// 允许回退直连：直连槽位也由 DirectMaxConcurrency 限制；满直连时仍回退直连
		// 会导致本机出口并发突破阈值，所以这里计数但不阻塞（返回直连租约）。
		p.mu.Lock()
		p.directInflight++
		p.mu.Unlock()
		var once sync.Once
		l := &Lease{released: func() {
			once.Do(func() {
				p.mu.Lock()
				if p.directInflight > 0 {
					p.directInflight--
				}
				p.slotCond.Broadcast()
				p.mu.Unlock()
			})
		}}
		return l, nil
	}
}

// pickIPLocked 在持锁状态下选择一个有空槽的活跃 IP（调用方持 p.mu）。
// 首先排除临时隔离（UnhealthyUntil 未到期）的 IP；隔离到期后自动回到候选，
// 并触发后台真实探测确认（不释放，符合生命周期只由 TTL/人工/验活确认决定）。
func (p *Pool) pickIPLocked(uid string, cfg Config) *ProxyIP {
	now := p.now()
	capSlots := p.ipCapacity(cfg)
	var cands []*ProxyIP
	for _, ip := range p.ips {
		if ip.State != "active" || !now.Before(ip.ExpiresAt) {
			continue
		}
		// 临时隔离期内不分配（隔离不是释放，仍需等真实探测/请求恢复健康）。
		if !ip.UnhealthyUntil.IsZero() && now.Before(ip.UnhealthyUntil) {
			continue
		}
		// 隔离刚到期：清除隔离标记；若仍不健康，仍参与候选（健康过滤会优先健康 IP）。
		if !ip.UnhealthyUntil.IsZero() && !now.Before(ip.UnhealthyUntil) {
			ip.UnhealthyUntil = time.Time{}
			ip.Isolated = false
		}
		if ip.InFlight >= capSlots {
			continue
		}
		cands = append(cands, ip)
	}
	if len(cands) == 0 {
		return nil
	}
	// 健康优先：只要有健康候选，就不选不健康的（先过滤，再做软亲和）。
	healthy := make([]*ProxyIP, 0, len(cands))
	for _, ip := range cands {
		if ip.Healthy && ip.UnhealthyUntil.IsZero() {
			healthy = append(healthy, ip)
		}
	}
	if len(healthy) > 0 {
		cands = healthy
	}
	// 软亲和：上次该账号用的 IP 仍在候选（健康/有空槽）时优先。
	if last, ok := p.lastIP[uid]; ok && last != "" {
		for _, ip := range cands {
			if ip.Addr == last {
				return ip
			}
		}
	}
	// 最小槽位负载优先；平局用最久未使用（LRU）；再按地址稳定排序。
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].InFlight != cands[j].InFlight {
			return cands[i].InFlight < cands[j].InFlight
		}
		if !cands[i].LastUsedAt.Equal(cands[j].LastUsedAt) {
			return cands[i].LastUsedAt.Before(cands[j].LastUsedAt)
		}
		return cands[i].Addr < cands[j].Addr
	})
	return cands[0]
}

// triggerEnsure 异步触发一次扩容（1 秒节流，内部 ensureCapacity 幂等）。
func (p *Pool) triggerEnsure() {
	if p.tryEnsure() {
		go p.ensureCapacity()
	}
}

// recordRecentAccountLocked 记录最近使用该 IP 的账号（最多保留 32 个，仅展示）。
func (p *Pool) recordRecentAccountLocked(ip *ProxyIP, uid string) {
	if uid == "" {
		return
	}
	for i, a := range ip.RecentAccounts {
		if a == uid {
			// 移到末尾表示最近使用
			ip.RecentAccounts = append(ip.RecentAccounts[:i], ip.RecentAccounts[i+1:]...)
			break
		}
	}
	ip.RecentAccounts = append(ip.RecentAccounts, uid)
	if len(ip.RecentAccounts) > 32 {
		ip.RecentAccounts = ip.RecentAccounts[len(ip.RecentAccounts)-32:]
	}
}

// ReleaseIP 人工释放指定 IP：标记 released 并退出活跃分配；在飞请求结束后不再承接新请求。
// 返回是否找到并释放。若 IP 已非 active 返回 false。
func (p *Pool) ReleaseIP(addr, reason string) bool {
	if addr == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ip := p.byAddr[addr]
	if ip == nil || ip.State != "active" {
		return false
	}
	if reason == "" {
		reason = "manual"
	}
	ip.State = "released"
	ip.ReleasedAt = p.now()
	ip.ReleaseReason = reason
	p.stats.TotalReleased++
	p.logEventLocked("release", ip)
	p.slotCond.Broadcast()
	log.Printf("[proxy] 人工释放: %s (%s)", ip.Addr, reason)
	return true
}

// ---- 统计与被动摘除 ----

// RecordSuccess 记一次经代理成功（tokens 可 0）。
// 成功会清零连续失败与验活失败计数；若 IP 处于隔离期为防止「偶发成功」掩盖问题，
// 不主动解除隔离（隔离到期后由真实探测决定是否恢复），只有探测通过才提前恢复。
func (p *Pool) RecordSuccess(addr string, tokens int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ip := p.byAddr[addr]
	if ip == nil {
		return
	}
	ip.Requests++
	ip.Success++
	ip.ConsecFail = 0
	ip.HealthFailStreak = 0
	ip.Healthy = true
	ip.Tokens += tokens
	ip.LastUsedAt = p.now()
	p.stats.TotalReqs++
}

// RecordFailure 记一次经代理失败（连接失败/超时/5xx）。失败只做统计与短期熔断/隔离，
// 不直接释放 IP：请求失败可能是账号/上游问题，不能证明 IP 不可用；生命周期由 TTL、
// 人工释放或主动验活连续失败（自测确认不可用）决定。
//
// 熔断规则（解决坏 IP 被持续分发的问题）：
//   - 传输层错误（连接失败/超时/EOF/Proxy Failed 等）在 2 分钟窗口内达到 2 次，
//     立即临时隔离 2 分钟（UnhealthyUntil），隔离期内不分配该 IP；
//   - 窗口内失败率 >= 30%（至少 6 个样本）或连续失败 >= 3 次，同样隔离 2 分钟；
//   - 隔离不是释放：隔离到期自动回到候选，后台真实探测通过则立即恢复健康；
//   - 传输层错误同时触发定向真实验活，连续 2 次验活失败才自动释放。
func (p *Pool) RecordFailure(addr string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ip := p.byAddr[addr]
	if ip == nil {
		return
	}
	now := p.now()
	ip.Requests++
	ip.Fail++
	ip.ConsecFail++
	ip.LastUsedAt = now
	p.stats.TotalReqs++
	p.stats.TotalFail++
	transport := err != nil && isProxyTransportError(err.Error())
	if err != nil {
		p.stats.LastError = err.Error()
	}
	// 维护 2 分钟滑动失败窗口。
	cut := now.Add(-failureWindow)
	ip.RecentFailures = append(ip.RecentFailures, now)
	keep := ip.RecentFailures[:0]
	for _, t := range ip.RecentFailures {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	ip.RecentFailures = keep
	transportInWindow := 0
	if transport {
		ip.RecentTransportFails = append(ip.RecentTransportFails, now)
	}
	tkeep := ip.RecentTransportFails[:0]
	for _, t := range ip.RecentTransportFails {
		if t.After(cut) {
			tkeep = append(tkeep, t)
		}
	}
	ip.RecentTransportFails = tkeep
	transportInWindow = len(ip.RecentTransportFails)
	// 熔断判定（仅在当前未隔离时触发；隔离到期自动恢复参与候选）。
	isolated := false
	if !ip.Isolated && ip.State == "active" && now.Before(ip.ExpiresAt) {
		// 窗口内请求数：用成功数 + 窗口失败数近似（无法精确取窗口成功数，取偏大值避免误伤）。
		winRequests := int(ip.Success) + len(ip.RecentFailures)
		if transportInWindow >= transportFailIsolateThreshold {
			isolated = true
		} else if ip.ConsecFail >= maxConsecutiveCurFailures {
			isolated = true
		} else if len(ip.RecentFailures) >= failureRateMinSamples && winRequests > 0 {
			if float64(len(ip.RecentFailures))/float64(winRequests) >= failureRateIsolateThreshold {
				isolated = true
			}
		}
	}
	if isolated {
		ip.Isolated = true
		ip.UnhealthyUntil = now.Add(isolateDuration)
		ip.Healthy = false
		p.logEventLocked("isolate", ip)
		log.Printf("[proxy] 失败熔断隔离 %s（%v，连续失败 %d，窗口失败 %d，请求 %d）", ip.Addr, isolateDuration, ip.ConsecFail, len(ip.RecentFailures), ip.Requests)
	}
	if transport {
		p.triggerProxyProbe(addr)
	}
}

// isProxyTransportError 判断是否为代理出口本身的传输层错误（不是上游 4xx/5xx 业务错误）。
func isProxyTransportError(msg string) bool {
	lower := strings.ToLower(msg)
	for _, s := range []string{
		"proxy failed", "proxy setup failed", "proxy authentication required",
		"proxyconnect", "proxy error", "407",
		"eof", "timeout awaiting response headers", "connection reset by peer",
		"connection refused", "i/o timeout", "no such host",
	} {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return false
}

// triggerProxyProbe 异步对指定 IP 做一次实际验活（1 分钟内同一 IP 不重复探测）。
func (p *Pool) triggerProxyProbe(addr string) {
	p.probeMu.Lock()
	if p.lastProbe == nil {
		p.lastProbe = map[string]time.Time{}
	}
	if t, ok := p.lastProbe[addr]; ok && p.now().Sub(t) < time.Minute {
		p.probeMu.Unlock()
		return
	}
	p.lastProbe[addr] = p.now()
	p.probeMu.Unlock()
	go p.probeOne(addr)
}

// probeOne 对单个 IP 做实际验活并更新健康/自动释放状态。
func (p *Pool) probeOne(addr string) {
	p.mu.Lock()
	if ip, ok := p.byAddr[addr]; !ok || ip.State != "active" {
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	aliveSet, checked, unsupported := p.probeAddrsAlive(ctx, []string{addr})
	// 供应商验活接口可能仍显示有效，但实际出口已连不通（Proxy Failed/EOF/超时）；
	// 用真实网络请求经代理确认一次（默认探测地址内置）。
	if checked && aliveSet[addr] {
		local := p.localProbe(ctx, []string{addr})
		if local == nil || len(local) == 0 {
			aliveSet[addr] = false
		}
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	ip := p.byAddr[addr]
	if ip == nil || ip.State != "active" {
		return
	}
	ip.LastCheckAt = now
	switch {
	case checked && aliveSet[addr]:
		ip.Healthy = true
		ip.HealthFailStreak = 0
		if ip.Isolated {
			ip.Isolated = false
			ip.UnhealthyUntil = time.Time{}
			p.logEventLocked("recover", ip)
			log.Printf("[proxy] 验活通过，解除隔离: %s", addr)
		}
	case unsupported:
		// 没有验活手段：仅按请求失败统计，不释放。
	case checked:
		ip.Healthy = false
		ip.HealthFailStreak++
		p.logEventLocked("unhealthy", ip)
		log.Printf("[proxy] 请求失败后验活失败（连续 %d 次）: %s", ip.HealthFailStreak, addr)
		if ip.HealthFailStreak >= autoReleaseHealthFailThreshold {
			p.autoReleaseLocked(ip, "验活确认不可用")
		}
	}
}

// autoReleaseLocked 自动释放不可用 IP（调用方持锁）。
// 与人工释放区分：state=released，reason 记录自动原因；若在飞请求完成前不再分配新请求。
func (p *Pool) autoReleaseLocked(ip *ProxyIP, reason string) {
	if ip == nil || ip.State != "active" {
		return
	}
	ip.State = "released"
	ip.ReleasedAt = p.now()
	ip.ReleaseReason = reason
	p.stats.TotalReleased++
	p.logEventLocked("release", ip)
	p.slotCond.Broadcast()
	log.Printf("[proxy] 自动释放不可用 IP: %s (%s)", ip.Addr, reason)
}

// RecordRisk 记一次经代理请求遇到账号级风控（200109/200114/401/403）。
// 只记统计，不释放 IP：这些错误属于账号状态，不是代理 IP 失效。
func (p *Pool) RecordRisk(addr string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ip := p.byAddr[addr]
	if ip == nil {
		return
	}
	ip.RiskLocks++
	p.stats.TotalRisk++
}

// Snapshot 返回面板展示快照：当前活跃 IP + 统计。
func (p *Pool) Snapshot() map[string]any {
	conc, _ := p.SnapshotLoad()
	needed := p.neededIPs()
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	active := make([]*ProxyIP, 0, len(p.ips))
	for _, ip := range p.ips {
		if ip.State == "active" && now.Before(ip.ExpiresAt) {
			cp := *ip
			cp.RecentFailures = nil
			cp.RecentTransportFails = nil
			// 隔离期内健康展示用 Isolated 覆盖，面板可区分「隔离中」与「自测不健康」。
			active = append(active, &cp)
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].Addr < active[j].Addr })
	st := p.stats
	st.Enabled = p.cfg.Enabled
	st.ActiveIPs = len(active)
	usedSlots := 0
	totalSlots := 0
	healthyCount := 0
	isolatedCount := 0
	for _, ip := range active {
		usedSlots += ip.InFlight
		totalSlots += p.ipCapacity(p.cfg)
		if ip.Isolated {
			isolatedCount++
		} else if ip.Healthy {
			healthyCount++
		}
	}
	return map[string]any{
		"stats":  st,
		"ips":    active,
		"config": p.cfg,
		"load":   map[string]any{"concurrency": conc, "needed_ips": needed, "direct_inflight": p.directInflight, "used_slots": usedSlots, "total_slots": totalSlots, "healthy_ips": healthyCount, "isolated_ips": isolatedCount},
	}
}

// maxHistoryIPs 限制非活跃 IP 的保留条数（生命周期日志已落盘，内存/状态无需无限增长）。
const maxHistoryIPs = 64

// trimHistoryLocked 清理最旧的已结束 IP，保留活跃 IP 与最近 maxHistoryIPs 条历史（调用方持锁）。
func (p *Pool) trimHistoryLocked() {
	var dead []*ProxyIP
	for _, ip := range p.ips {
		if ip.State != "active" || !p.now().Before(ip.ExpiresAt) {
			dead = append(dead, ip)
		}
	}
	if len(dead) <= maxHistoryIPs {
		return
	}
	// 按到期时间升序，删除最旧的部分。
	sort.Slice(dead, func(i, j int) bool { return dead[i].ExpiresAt.Before(dead[j].ExpiresAt) })
	drop := make(map[string]bool, len(dead)-maxHistoryIPs)
	for _, ip := range dead[:len(dead)-maxHistoryIPs] {
		drop[ip.Addr] = true
		delete(p.byAddr, ip.Addr)
	}
	kept := p.ips[:0]
	for _, ip := range p.ips {
		if !drop[ip.Addr] {
			kept = append(kept, ip)
		}
	}
	p.ips = kept
}

func summarizeAddrs(list []ProxyIP) string {
	parts := make([]string, 0, len(list))
	for _, ip := range list {
		parts = append(parts, ip.Addr)
	}
	return strings.Join(parts, ",")
}

// ---- 生命周期日志（JSONL） ----

func (p *Pool) logEventLocked(kind string, ip *ProxyIP) {
	if p.logPath == "" || ip == nil {
		return
	}
	ev := map[string]any{
		"time":        p.now().Format(time.RFC3339),
		"event":       kind,
		"addr":        ip.Addr,
		"acquired":    ip.AcquiredAt.Format(time.RFC3339),
		"expires":     ip.ExpiresAt.Format(time.RFC3339),
		"requests":    ip.Requests,
		"success":     ip.Success,
		"fail":        ip.Fail,
		"tokens":      ip.Tokens,
		"risk_locks":  ip.RiskLocks,
		"accounts":    ip.RecentAccounts,
		"reason":      ip.ReleaseReason,
		"healthy":     ip.Healthy,
		"isolated":    ip.Isolated,
		"recent_fail": len(ip.RecentFailures),
	}
	raw, _ := json.Marshal(ev)
	f, err := os.OpenFile(p.logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(raw, '\n'))
}

// ---- 持久化（重启后保留活跃 IP 与统计；过期 IP 由 reap 清理） ----

func (p *Pool) save() {
	if p.stateFp == "" {
		return
	}
	p.mu.Lock()
	sf := struct {
		IPs   []*ProxyIP `json:"ips"`
		Stats Stats      `json:"stats"`
	}{IPs: p.ips, Stats: p.stats}
	p.mu.Unlock()
	raw, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return
	}
	if dir := filepath.Dir(p.stateFp); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	_ = os.WriteFile(p.stateFp, raw, 0o600)
}

func (p *Pool) load() {
	if p.stateFp == "" {
		return
	}
	raw, err := os.ReadFile(p.stateFp)
	if err != nil {
		return
	}
	var sf struct {
		IPs   []*ProxyIP `json:"ips"`
		Stats Stats      `json:"stats"`
	}
	if json.Unmarshal(raw, &sf) != nil {
		return
	}
	now := p.now()
	p.mu.Lock()
	for _, ip := range sf.IPs {
		// 旧版状态里被标记 suspicious/invalid 的 IP：按新模型恢复为 active（用户要求
		// 生命周期内不因请求失败摘除）；已到期的标 expired。未知状态按 active 兼容。
		if ip.State == "" || ip.State == "suspicious" || ip.State == "invalid" {
			ip.State = "active"
		}
		// 旧版「连续失败自动释放」是误释放（可能是账号/上游问题），未过期则恢复 active。
		if ip.State == "released" && strings.Contains(ip.ReleaseReason, "连续失败") && now.Before(ip.ExpiresAt) {
			ip.State = "active"
			ip.ReleasedAt = time.Time{}
			ip.ReleaseReason = ""
		}
		if ip.State == "active" && !now.Before(ip.ExpiresAt) {
			ip.State = "expired"
		}
		// 重启后旧的 InFlight 不复存在；健康状态默认 true，避免旧数据无字段时被误判。
		// 隔离状态保留（UnhealthyUntil 落盘），到期后自动解除；已过期的隔离标记清除。
		ip.InFlight = 0
		if ip.State == "active" {
			ip.Healthy = true
			if ip.Isolated && (ip.UnhealthyUntil.IsZero() || !now.Before(ip.UnhealthyUntil)) {
				ip.Isolated = false
				ip.UnhealthyUntil = time.Time{}
			}
		}
		// 鉴权信息不落盘（json:"-"）；重启后从供应商配置/接口补全，否则代理会 407。
		if ip.Username == "" && ip.Password == "" && p.provider != nil {
			if prov, ok := p.provider.(interface{ Credentials() (string, string) }); ok {
				if u, pw := prov.Credentials(); u != "" {
					ip.Username, ip.Password = u, pw
				}
			}
		}
		p.ips = append(p.ips, ip)
		p.byAddr[ip.Addr] = ip
	}
	p.stats = sf.Stats
	p.mu.Unlock()
	// 启动时把加载的内存状态立即落盘一次：上轮代理关闭期间过期的 active 无法被
	// tick 回收（tick 在 enabled=false 时不执行），磁盘会残留过期 active 脏数据。
	// 这里强制写回，保证文件与内存一致（过期项已在上面被转为 expired）。
	p.save()
}

// 编译期确保 io 被使用（避免将来裁剪时导入报错）。
var _ = io.Discard
