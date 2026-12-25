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

// Pool 短效代理池管理器（Provider 无关）。
//
// 生命周期：
//   - 按需弹性：每 10s 采样近 60s 的在飞并发与 token 吞吐，超过「原生直连容量」的差额
//     才换算成需要的 IP 数；需要时一次性向 Provider 取差量 IP；TTL 用满不主动释放，
//     到期前 10 分钟预取新 IP 做替换；
//   - 主动验活：每 CheckInterval 调 Provider.CheckAlive（不支持时本地探测 ProbeURL），
//     失效立即标记 invalid 不再分给请求；
//   - 被动兜底：请求经代理失败/风控（200109/200114）时 RecordFailure/RecordRisk 累计，
//     连续失败达阈值或命中风控立即摘除；
//   - 账号—IP 固定分组：AccountsPerIP>0 时按 uid 哈希分组，同组账号固定同一 IP，
//     换 IP 只换整组，避免同账号 IP 跳变。
type Pool struct {
	cfg      Config
	provider Provider
	stateFp  string
	logPath  string

	mu     sync.Mutex
	ips    []*ProxyIP // active + suspicious + expired 最近记录（保留用于面板/统计）
	byAddr map[string]*ProxyIP
	stats  Stats

	// 流量采样：在飞并发计数 + 近 60s token 环形窗口。
	loadMu       sync.Mutex
	inflight     int
	recentTokens []tokSample

	stopCh    chan struct{}
	doneCh    chan struct{}
	now       func() time.Time
	lastCheck time.Time
}

type tokSample struct {
	at     time.Time
	tokens int64
}

// NewPool 构造代理池。stateFp 为空则只在内存（不持久化）；logPath 非空时写 JSONL 生命周期日志。
func NewPool(cfg Config, provider Provider, stateFp, logPath string) *Pool {
	p := &Pool{
		cfg: cfg, provider: provider, stateFp: stateFp, logPath: logPath,
		byAddr: map[string]*ProxyIP{},
		stopCh: make(chan struct{}), doneCh: make(chan struct{}),
		now: time.Now,
	}
	p.stats.Balance = -1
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
	p.mu.Lock()
	p.cfg = cfg
	p.mu.Unlock()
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
	p.reapExpired()
	p.ensureCapacity()
	// 主动验活：按 CheckInterval 节流。
	if cfg.CheckIntervalSeconds > 0 && p.shouldCheck() {
		p.checkAlive()
	}
	// 余额刷新（低频：每 10 个 tick 一次）。
	if p.now().Unix()%100 < 10 {
		p.refreshBalance()
	}
	p.save()
}

var lastCheck time.Time

func (p *Pool) shouldCheck() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	cfg := p.cfg
	if cfg.CheckIntervalSeconds <= 0 || len(p.ips) == 0 {
		return false
	}
	if time.Since(lastCheck) < time.Duration(cfg.CheckIntervalSeconds)*time.Second {
		return false
	}
	lastCheck = time.Now()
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
	p.loadMu.Unlock()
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
	conc, tok := p.SnapshotLoad()
	ipConc := cfg.IPCapacityConcurrency
	if ipConc <= 0 {
		ipConc = 18
	}
	ipTok := cfg.IPCapacityTokensPerMin
	if ipTok <= 0 {
		ipTok = 3_700_000
	}
	need := 0
	if cfg.DirectMaxConcurrency >= 0 && conc > cfg.DirectMaxConcurrency {
		over := conc - cfg.DirectMaxConcurrency
		need = (over + ipConc - 1) / ipConc
	}
	if cfg.DirectMaxTokensPerMin >= 0 && tok > cfg.DirectMaxTokensPerMin {
		over := tok - cfg.DirectMaxTokensPerMin
		n := int((over + ipTok - 1) / ipTok)
		if n > need {
			need = n
		}
	}
	if need < 0 {
		need = 0
	}
	if cfg.MaxIPs > 0 && need > cfg.MaxIPs {
		need = cfg.MaxIPs
	}
	return need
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

func (p *Pool) ensureCapacity() {
	cfg := p.Config()
	if p.provider == nil {
		return
	}
	need := p.neededIPs()
	p.mu.Lock()
	have := p.activeCountLocked()
	p.mu.Unlock()
	if need <= have {
		return
	}
	want := need - have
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
		ip.AcquiredAt = now
		if ip.ExpiresAt.IsZero() || !ip.ExpiresAt.After(now) {
			ttl := cfg.TTLSeconds
			if ttl <= 0 {
				ttl = 7200
			}
			ip.ExpiresAt = now.Add(time.Duration(ttl) * time.Second)
		}
		cp := ip
		p.ips = append(p.ips, &cp)
		p.byAddr[cp.Addr] = &cp
		p.stats.TotalAcq++
	}
	p.stats.LastAcquireAt = now
	p.stats.LastError = ""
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
		}
	}
	p.mu.Unlock()
}

func (p *Pool) refreshBalance() {
	if p.provider == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if n, err := p.provider.Balance(ctx); err == nil {
		p.mu.Lock()
		p.stats.Balance = n
		p.mu.Unlock()
	}
}

func (p *Pool) reapExpired() {
	now := p.now()
	p.mu.Lock()
	for _, ip := range p.ips {
		if ip.State == "active" && !now.Before(ip.ExpiresAt) {
			ip.State = "expired"
			log.Printf("[proxy] IP 到期: %s", ip.Addr)
			p.logEventLocked("expire", ip)
		}
	}
	p.mu.Unlock()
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
	if err != nil || alive == nil {
		// Provider 不支持验活或失败：走本地探测兜底（ProbeURL）。
		alive = p.localProbe(ctx, addrs)
	}
	aliveSet := map[string]bool{}
	for _, a := range alive {
		aliveSet[a] = true
	}
	now := p.now()
	p.mu.Lock()
	for _, ip := range p.ips {
		if ip.State != "active" {
			continue
		}
		ip.LastCheckAt = now
		if !aliveSet[ip.Addr] {
			ip.State = "invalid"
			log.Printf("[proxy] 验活失败，摘除: %s", ip.Addr)
			p.logEventLocked("invalid", ip)
		}
	}
	p.mu.Unlock()
}

// localProbe 本地探测：经代理访问 ProbeURL，2xx/3xx/4xx 都算可达（4xx 也证明出口能连上游）。
func (p *Pool) localProbe(ctx context.Context, addrs []string) []string {
	cfg := p.Config()
	if cfg.ProbeURL == "" {
		return nil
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
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, cfg.ProbeURL, nil)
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

// PickForAccount 返回该账号当前应使用的代理 IP；nil = 直连（代理未启用/无可用 IP/未达阈值）。
// 账号—IP 固定分组：AccountsPerIP>0 时同一组账号始终映射同一个 IP，组内换 IP 整组切换。
func (p *Pool) PickForAccount(uid string) *ProxyIP {
	cfg := p.Config()
	if !cfg.Enabled {
		return nil
	}
	// 低峰：并发与吞吐都在直连容量内 → 不取代理（除非已有活跃 IP，则继续复用）。
	p.mu.Lock()
	active := p.activeIPsLocked()
	p.mu.Unlock()
	if len(active) == 0 {
		return nil
	}
	// 低峰时（need==0）已有 IP 仍复用（TTL 用满不浪费），靠天然到期淘汰。
	if cfg.AccountsPerIP <= 0 {
		// 不分组：按账号哈希稳定选一个活跃 IP（同账号尽量同一 IP）。
		return active[hashIndex(uid, len(active))]
	}
	// 稳定分组：组号 = hash(uid) % groupCount（groupCount 取 MaxIPs，至少 8），
	// 组号 → 活跃 IP 按 gid % len(active) 取模映射：只要活跃 IP 数不变，同组账号始终
	// 走同一个 IP；扩容/缩容时只有部分组整体切到新 IP（组内账号一起换，不拆散）。
	groupCount := cfg.MaxIPs
	if groupCount <= 0 {
		groupCount = 8
	}
	gid := hashIndex(uid, groupCount)
	chosen := active[gid%len(active)]
	// 记录账号绑定（去重，供面板展示；先从旧 IP 的 Accounts 里移除）。
	p.mu.Lock()
	for _, ip := range p.ips {
		if ip.Addr == chosen.Addr {
			continue
		}
		for i, a := range ip.Accounts {
			if a == uid {
				ip.Accounts = append(ip.Accounts[:i], ip.Accounts[i+1:]...)
				break
			}
		}
	}
	found := false
	for _, a := range chosen.Accounts {
		if a == uid {
			found = true
			break
		}
	}
	if !found {
		chosen.Accounts = append(chosen.Accounts, uid)
	}
	p.mu.Unlock()
	return chosen
}

// activeIPsLocked 返回按地址排序的活跃 IP 列表（调用方持锁）。
func (p *Pool) activeIPsLocked() []*ProxyIP {
	now := p.now()
	out := make([]*ProxyIP, 0, len(p.ips))
	for _, ip := range p.ips {
		if ip.State == "active" && now.Before(ip.ExpiresAt) {
			out = append(out, ip)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Addr < out[j].Addr })
	return out
}

func hashIndex(s string, n int) int {
	if n <= 0 {
		return 0
	}
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return int(h % uint32(n))
}

// ---- 统计与被动摘除 ----

// RecordSuccess 记一次经代理成功（tokens 可 0）。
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
	ip.Tokens += tokens
	ip.LastUsedAt = p.now()
	p.stats.TotalReqs++
}

// RecordFailure 记一次经代理失败（连接失败/超时/5xx）。连续 3 次失败摘除。
func (p *Pool) RecordFailure(addr string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ip := p.byAddr[addr]
	if ip == nil {
		return
	}
	ip.Requests++
	ip.Fail++
	ip.ConsecFail++
	ip.LastUsedAt = p.now()
	p.stats.TotalReqs++
	p.stats.TotalFail++
	if err != nil {
		p.stats.LastError = err.Error()
	}
	if ip.ConsecFail >= 3 && ip.State == "active" {
		ip.State = "suspicious"
		log.Printf("[proxy] 连续失败 %d 次，摘除: %s", ip.ConsecFail, ip.Addr)
		p.logEventLocked("suspicious", ip)
	}
}

// RecordRisk 记一次经代理请求触发风控（200109/200114）。立即摘除该 IP（同组账号整体换新）。
func (p *Pool) RecordRisk(addr string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ip := p.byAddr[addr]
	if ip == nil {
		return
	}
	ip.RiskLocks++
	p.stats.TotalRisk++
	if ip.State == "active" {
		ip.State = "suspicious"
		log.Printf("[proxy] 风控命中，摘除: %s", ip.Addr)
		p.logEventLocked("risk", ip)
	}
}

// Snapshot 返回面板展示快照：当前活跃 IP + 统计。
func (p *Pool) Snapshot() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	active := make([]*ProxyIP, 0, len(p.ips))
	for _, ip := range p.ips {
		if ip.State == "active" && now.Before(ip.ExpiresAt) {
			cp := *ip
			active = append(active, &cp)
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].Addr < active[j].Addr })
	st := p.stats
	st.Enabled = p.cfg.Enabled
	st.ActiveIPs = len(active)
	return map[string]any{"stats": st, "ips": active, "config": p.cfg}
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
	if p.logPath == "" {
		return
	}
	ev := map[string]any{
		"time":       p.now().Format(time.RFC3339),
		"event":      kind,
		"addr":       ip.Addr,
		"acquired":   ip.AcquiredAt.Format(time.RFC3339),
		"expires":    ip.ExpiresAt.Format(time.RFC3339),
		"requests":   ip.Requests,
		"success":    ip.Success,
		"fail":       ip.Fail,
		"tokens":     ip.Tokens,
		"risk_locks": ip.RiskLocks,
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
		if ip.State == "active" && !now.Before(ip.ExpiresAt) {
			ip.State = "expired"
		}
		p.ips = append(p.ips, ip)
		p.byAddr[ip.Addr] = ip
	}
	p.stats = sf.Stats
	p.mu.Unlock()
}

// 编译期确保 io 被使用（避免将来裁剪时导入报错）。
var _ = io.Discard
