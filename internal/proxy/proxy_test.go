package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProvider 可控的测试 Provider。
type fakeProvider struct {
	mu       sync.Mutex
	n        int
	failAll  bool
	alive    map[string]bool
	validSec int64
	balance  int
}

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) Fetch(ctx context.Context, n int) ([]ProxyIP, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failAll {
		return nil, nil
	}
	out := make([]ProxyIP, 0, n)
	now := time.Now()
	for i := 0; i < n; i++ {
		f.n++
		out = append(out, ProxyIP{Addr: "10.0.0." + itoa(f.n) + ":8080", AcquiredAt: now, ExpiresAt: now.Add(2 * time.Hour), Username: "u", Password: "p"})
	}
	return out, nil
}
func (f *fakeProvider) CheckAlive(ctx context.Context, addrs []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// 空集合以「非 nil 空切片」表达：Pool 用 nil 区分「Provider 不支持验活」。
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if f.alive == nil || f.alive[a] {
			out = append(out, a)
		}
	}
	return out, nil
}
func (f *fakeProvider) ValidSeconds(ctx context.Context, addrs []string) (map[string]int64, error) {
	return nil, nil
}
func (f *fakeProvider) Balance(ctx context.Context) (int, error) { return f.balance, nil }
func (f *fakeProvider) BalanceDetail(ctx context.Context) (BalanceInfo, error) {
	return BalanceInfo{Remain: f.balance, Fetch: f.balance}, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	b := []byte{}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func newTestPool(t *testing.T, cfg Config, prov Provider) *Pool {
	t.Helper()
	p := NewPool(cfg, prov, "", "")
	t.Cleanup(func() { p.Close() })
	return p
}

// 低峰（并发与吞吐都在直连容量内）：不取 IP。
func TestNeededIPsLowLoadZero(t *testing.T) {
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	p := newTestPool(t, cfg, prov)
	p.BeginRequest()
	p.BeginRequest()
	p.EndRequest(500_000)
	if n := p.neededIPs(); n != 0 {
		t.Fatalf("低峰不应需要 IP，得到 %d", n)
	}
}

// 超过直连容量：仅按并发差额计算 IP 数，并受 MaxIPs 上限约束（token 不再参与扩容）。
func TestNeededIPsAboveDirect(t *testing.T) {
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 10
	cfg.IPCapacityConcurrency = 18
	cfg.MaxIPs = 8
	p := newTestPool(t, cfg, prov)
	// 并发 47：超出 37，37/18 → 3 个 IP
	for i := 0; i < 47; i++ {
		p.BeginRequest()
	}
	if n := p.neededIPs(); n != 3 {
		t.Fatalf("并发 47 应需 3 个 IP，得到 %d", n)
	}
	// 并发回落到 20：超出 10，10/18 → 1 个 IP
	for i := 0; i < 27; i++ {
		p.EndRequest(0)
	}
	if n := p.neededIPs(); n != 1 {
		t.Fatalf("并发 20 应需 1 个 IP，得到 %d", n)
	}
	// 仅 token 很高、并发不高时不应扩容
	for i := 0; i < 20; i++ {
		p.EndRequest(0)
	}
	p.BeginRequest()
	p.EndRequest(8_000_000)
	if n := p.neededIPs(); n != 0 {
		t.Fatalf("低并发高 token 不应需要 IP，得到 %d", n)
	}
}

// ensureCapacity 在需要时拉取 IP；验活失败摘除；连续失败/风控摘除；TTL 用满不主动释放。
func TestPoolAcquireCheckAndReap(t *testing.T) {
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 0
	cfg.IPCapacityConcurrency = 1
	cfg.MaxIPs = 3
	p := newTestPool(t, cfg, prov)
	// 触发需要 2 个 IP（保持并发在途）
	p.BeginRequest()
	p.BeginRequest()
	p.ensureCapacity()
	p.EndRequest(2)
	// 等待异步 refreshValidTimes 完成（无操作）
	time.Sleep(50 * time.Millisecond)
	snap := p.Snapshot()
	st := snap["stats"].(Stats)
	if st.ActiveIPs < 1 {
		t.Fatalf("应至少获取 1 个 IP，得到 %d", st.ActiveIPs)
	}
	if st.TotalAcq == 0 {
		t.Fatal("TotalAcq 应为正")
	}
	// 取一个活跃 IP，模拟风控摘除
	p.mu.Lock()
	addr := ""
	for _, ip := range p.ips {
		if ip.State == "active" {
			addr = ip.Addr
			break
		}
	}
	p.mu.Unlock()
	p.RecordRisk(addr)
	p.mu.Lock()
	if p.byAddr[addr].State != "active" {
		t.Fatalf("风控不应释放 IP，状态 %s", p.byAddr[addr].State)
	}
	if p.byAddr[addr].RiskLocks != 1 {
		t.Fatalf("风控应累计统计，得到 %d", p.byAddr[addr].RiskLocks)
	}
	p.mu.Unlock()
	p.RecordFailure(addr, nil)
	p.RecordFailure(addr, nil)
	p.RecordFailure(addr, nil)
	p.mu.Lock()
	if p.byAddr[addr].State != "active" {
		t.Fatalf("连续 3 次失败不应释放 IP，状态 %s", p.byAddr[addr].State)
	}
	p.mu.Unlock()
}

// 验活失败摘除（官方 alive 集合为空）。
func TestCheckAliveRemovesDead(t *testing.T) {
	prov := &fakeProvider{alive: map[string]bool{}}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 0
	cfg.IPCapacityConcurrency = 1
	p := newTestPool(t, cfg, prov)
	p.BeginRequest()
	p.ensureCapacity()
	p.EndRequest(1)
	time.Sleep(100 * time.Millisecond)
	p.checkAlive()
	p.mu.Lock()
	if len(p.ips) == 0 {
		p.mu.Unlock()
		t.Fatal("应存在已获取 IP")
	}
	for _, ip := range p.ips {
		if ip.State != "active" || ip.Healthy {
			p.mu.Unlock()
			t.Fatalf("单次验活失败应仅标记不健康且保持 active: %+v", ip)
		}
	}
	p.mu.Unlock()
	// 连续第 2 次验活失败：IP 判定真不可用，自动释放。
	p.checkAlive()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ip := range p.ips {
		if ip.State == "active" {
			t.Fatalf("连续验活失败应自动释放: %s", ip.Addr)
		}
	}
}

// 代理鉴权信息自动获取（用户名/密码留空时）。
func TestKuaidailiProxyAuthorization(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/get_secret_token", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"secret_token":"tok-sc","expire":3600}}`))
	})
	mux.HandleFunc("/api/getproxyauthorization", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("plaintext") != "1" || r.URL.Query().Get("signature") != "tok-sc" {
			t.Errorf("getproxyauthorization 参数错误: %v", r.URL.Query())
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"type":"Basic","username":"kd-user","password":"kd-pass"}}`))
	})
	mux.HandleFunc("/api/getdps", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"count":1,"proxy_list":["1.2.3.4:1001"]}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	kp := &KuaidailiProvider{SecretID: "sc", SecretKey: "sk", Endpoint: srv.URL, TokenEndpoint: srv.URL}
	list, err := kp.Fetch(context.Background(), 1)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if list[0].Username != "kd-user" || list[0].Password != "kd-pass" {
		t.Fatalf("未自动获取代理鉴权: %+v", list[0])
	}
}

// 快代理 Provider：getdps / checkdpsvalid / getdpsvalidtime / getipbalance 响应解析。
func TestKuaidailiProvider(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/get_secret_token", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"secret_token":"tok-sc","expire":3600}}`))
	})
	mux.HandleFunc("/api/getdps", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("num") != "2" || r.URL.Query().Get("signature") != "tok-sc" {
			t.Errorf("getdps 参数错误: %v", r.URL.Query())
		}
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"count":2,"proxy_list":["1.2.3.4:1001","5.6.7.8:1002"],"order_left_count":99}}`))
	})
	mux.HandleFunc("/api/checkdpsvalid", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"1.2.3.4:1001":true,"5.6.7.8:1002":false}}`))
	})
	mux.HandleFunc("/api/getdpsvalidtime", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"1.2.3.4:1001":5400}}`))
	})
	mux.HandleFunc("/api/getipbalance", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"success","data":{"balance":88,"fetch_balance":120}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	kp := &KuaidailiProvider{SecretID: "sc", SecretKey: "sk", Username: "user", Password: "pass",
		Endpoint: srv.URL, TokenEndpoint: srv.URL}
	list, err := kp.Fetch(context.Background(), 2)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(list) != 2 || list[0].Addr != "1.2.3.4:1001" || list[0].Username != "user" {
		t.Fatalf("Fetch 结果不对: %+v", list)
	}
	alive, err := kp.CheckAlive(context.Background(), []string{"1.2.3.4:1001", "5.6.7.8:1002"})
	if err != nil || len(alive) != 1 || alive[0] != "1.2.3.4:1001" {
		t.Fatalf("CheckAlive = %v, %v", alive, err)
	}
	vt, err := kp.ValidSeconds(context.Background(), []string{"1.2.3.4:1001"})
	if err != nil || vt["1.2.3.4:1001"] != 5400 {
		t.Fatalf("ValidSeconds = %v, %v", vt, err)
	}
	bal, err := kp.Balance(context.Background())
	if err != nil || bal != 88 {
		t.Fatalf("Balance = %d, %v", bal, err)
	}
	bi, err := kp.BalanceDetail(context.Background())
	if err != nil || bi.Remain != 88 || bi.Fetch != 120 {
		t.Fatalf("BalanceDetail = %+v, %v", bi, err)
	}
}

// 生命周期日志 JSONL 写入。
func TestLifecycleLog(t *testing.T) {
	dir := t.TempDir()
	logPath := dir + "/proxy-events.jsonl"
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 0
	cfg.IPCapacityConcurrency = 1
	p := NewPool(cfg, prov, dir+"/proxy.json", logPath)
	defer p.Close()
	p.BeginRequest()
	p.ensureCapacity()
	p.EndRequest(1)
	time.Sleep(50 * time.Millisecond)
	p.mu.Lock()
	addr := p.ips[0].Addr
	p.mu.Unlock()
	p.ReleaseIP(addr, "manual")
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("日志未写: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 2 {
		t.Fatalf("应记录 acquire 与 release 两条事件，得到: %s", raw)
	}
	var first, ev map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("首条日志不是 JSON: %v %s", err, lines[0])
	}
	if first["event"] != "acquire" || first["addr"] != addr {
		t.Fatalf("获取事件内容不对: %v", first)
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &ev); err != nil {
		t.Fatalf("日志不是 JSON: %v %s", err, raw)
	}
	if ev["event"] != "release" || ev["addr"] != addr {
		t.Fatalf("日志内容不对: %v", ev)
	}
}

// 代理全失效时是否允许回退直连由 fallback_direct 决定。
func TestFallbackAllowed(t *testing.T) {
	p := newTestPool(t, DefaultConfig(), nil)
	if !p.FallbackAllowed() {
		t.Fatal("默认应允许回退直连")
	}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.FallbackDirect = false
	p.ApplyConfig(cfg)
	if p.FallbackAllowed() {
		t.Fatal("fallback_direct=false 时不应允许回退")
	}
	if ip := p.PickForAccount("u-1"); ip != nil {
		t.Fatalf("无活跃 IP 应返回 nil，得到 %v", ip)
	}
}

// 账号分组：同账号多次选择返回同一 IP；不同组可不同。
func TestPickForAccountStable(t *testing.T) {
	p := newTestPool(t, DefaultConfig(), nil)
	p.mu.Lock()
	now := time.Now()
	p.ips = []*ProxyIP{
		{Addr: "a:1", State: "active", ExpiresAt: now.Add(time.Hour), Username: "u", Password: "p"},
		{Addr: "b:2", State: "active", ExpiresAt: now.Add(time.Hour), Username: "u", Password: "p"},
	}
	p.byAddr["a:1"] = p.ips[0]
	p.byAddr["b:2"] = p.ips[1]
	p.cfg.Enabled = true
	p.cfg.AccountsPerIP = 40
	p.mu.Unlock()
	first := p.PickForAccount("u-1")
	if first == nil {
		t.Fatal("应选中一个 IP")
	}
	for i := 0; i < 10; i++ {
		if got := p.PickForAccount("u-1"); got == nil || got.Addr != first.Addr {
			t.Fatalf("同账号应固定同一 IP: %v vs %v", got, first)
		}
	}
}

// 共享槽位：单 IP 容量 N，N 个并发成功，第 N+1 个禁止回退时返回错误；释放后可再分配。
func TestAcquireSlotLimitAndRelease(t *testing.T) {
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 0
	cfg.IPCapacityConcurrency = 2
	cfg.MaxIPs = 1
	cfg.FallbackDirect = false
	p := newTestPool(t, cfg, prov)
	// 直接注入一个活跃 IP，避免异步 Fetch 干扰。
	p.mu.Lock()
	now := time.Now()
	ip := &ProxyIP{Addr: "1.1.1.1:1", State: "active", Healthy: true, AcquiredAt: now, ExpiresAt: now.Add(time.Hour)}
	p.ips = append(p.ips, ip)
	p.byAddr[ip.Addr] = ip
	p.mu.Unlock()

	l1, err := p.Acquire("u-1")
	if err != nil || l1.Exit == nil || l1.Exit.Addr != ip.Addr {
		t.Fatalf("第一个槽位应成功: %v %v", l1, err)
	}
	l2, err := p.Acquire("u-2")
	if err != nil || l2.Exit == nil {
		t.Fatalf("第二个槽位应成功: %v %v", l2, err)
	}
	if _, err := p.Acquire("u-3"); err == nil {
		t.Fatal("容量已满且禁止回退时应报错")
	}
	l1.Release()
	l1.Release() // 幂等
	l3, err := p.Acquire("u-3")
	if err != nil || l3.Exit == nil {
		t.Fatalf("释放后应可再分配: %v %v", l3, err)
	}
	l2.Release()
	l3.Release()
	p.mu.Lock()
	if ip.InFlight != 0 {
		t.Fatalf("全部释放后 InFlight 应为 0，得到 %d", ip.InFlight)
	}
	p.mu.Unlock()
}

// 账号不固定绑定：不同账号可共享同一 IP；软亲和只在有空槽时优先上次 IP。
func TestAcquireSharedSlotsNotFixedBinding(t *testing.T) {
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 0
	cfg.IPCapacityConcurrency = 2
	cfg.MaxIPs = 2
	p := newTestPool(t, cfg, prov)
	p.mu.Lock()
	now := time.Now()
	for _, a := range []string{"1.1.1.1:1", "2.2.2.2:2"} {
		ip := &ProxyIP{Addr: a, State: "active", Healthy: true, AcquiredAt: now, ExpiresAt: now.Add(time.Hour)}
		p.ips = append(p.ips, ip)
		p.byAddr[a] = ip
	}
	p.mu.Unlock()
	// 槽位在账号间共享：不同账号、同一账号都可以落到任意有空槽的 IP（不按账号固定绑定）。
	l1, err := p.Acquire("u-1")
	if err != nil {
		t.Fatal(err)
	}
	l2, err := p.Acquire("u-2")
	if err != nil {
		t.Fatal(err)
	}
	if l1.Exit == nil || l2.Exit == nil {
		t.Fatal("两个请求都应获得代理槽位")
	}
	// 两个 IP 各有 2 个槽位，四个请求都能成功（同一账号重复请求也可换到另一个 IP）。
	seen := map[string]int{l1.Exit.Addr: 1, l2.Exit.Addr: 1}
	l3, err := p.Acquire("u-1")
	if err != nil {
		t.Fatal(err)
	}
	seen[l3.Exit.Addr]++
	if seen[l3.Exit.Addr] > 2 {
		t.Fatalf("同一 IP 槽位超过容量 2: %v", seen)
	}
	l4, err := p.Acquire("u-2")
	if err != nil {
		t.Fatal(err)
	}
	seen[l4.Exit.Addr]++
	if seen[l4.Exit.Addr] > 2 {
		t.Fatalf("同一 IP 槽位超过容量 2: %v", seen)
	}
	l1.Release()
	l2.Release()
	l3.Release()
	l4.Release()
}

// 失败/风控不释放 IP；人工释放后不再分配。
func TestFailuresDoNotReleaseAndManualRelease(t *testing.T) {
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 0
	cfg.IPCapacityConcurrency = 1
	p := newTestPool(t, cfg, prov)
	p.mu.Lock()
	now := time.Now()
	ip := &ProxyIP{Addr: "1.1.1.1:1", State: "active", Healthy: true, AcquiredAt: now, ExpiresAt: now.Add(time.Hour)}
	p.ips = append(p.ips, ip)
	p.byAddr[ip.Addr] = ip
	p.mu.Unlock()
	for i := 0; i < autoReleaseFailThreshold-1; i++ {
		p.RecordFailure(ip.Addr, nil)
	}
	p.RecordRisk(ip.Addr)
	p.mu.Lock()
	if ip.State != "active" {
		t.Fatalf("失败/风控不应释放 IP: %s", ip.State)
	}
	p.mu.Unlock()
	if !p.ReleaseIP(ip.Addr, "manual") {
		t.Fatal("人工释放应成功")
	}
	p.mu.Lock()
	if ip.State != "released" || ip.ReleasedAt.IsZero() || ip.ReleaseReason != "manual" {
		t.Fatalf("人工释放状态不对: %+v", ip)
	}
	p.mu.Unlock()
	l, err := p.Acquire("u-1")
	if err != nil || l.Exit != nil {
		// fallback_direct 默认 true → 返回直连租约
		t.Fatalf("释放后不应再分配该 IP: %+v %v", l, err)
	}
	l.Release()
}

// 已释放未过期的 IP 可以恢复；旧状态的 Username/Password 不持久化，恢复时用供应商凭据补全。
func TestRestoreReleasedIPWithProviderCredentials(t *testing.T) {
	prov := &fakeCredProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 0
	cfg.IPCapacityConcurrency = 1
	p := newTestPool(t, cfg, prov)
	p.mu.Lock()
	now := time.Now()
	ip := &ProxyIP{Addr: "1.1.1.1:1", State: "released", ReleaseReason: "manual",
		AcquiredAt: now, ExpiresAt: now.Add(time.Hour), Username: "", Password: ""}
	p.ips = append(p.ips, ip)
	p.byAddr[ip.Addr] = ip
	p.mu.Unlock()
	if !p.RestoreIP(ip.Addr) {
		t.Fatal("未过期已释放 IP 应能恢复")
	}
	p.mu.Lock()
	state, user, pass := ip.State, ip.Username, ip.Password
	restored := p.stats.TotalRestored
	p.mu.Unlock()
	if state != "active" || user != "u" || pass != "pw" {
		t.Fatalf("恢复后状态/鉴权不对: %s %q %q", state, user, pass)
	}
	if restored != 1 {
		t.Fatalf("TotalRestored = %d", restored)
	}
	// 已过期的 released IP 不能恢复。
	p2 := newTestPool(t, cfg, prov)
	exp := time.Now().Add(-time.Hour)
	p2.mu.Lock()
	p2.ips = append(p2.ips, &ProxyIP{Addr: "2.2.2.2:2", State: "released", AcquiredAt: exp.Add(-time.Hour), ExpiresAt: exp})
	p2.byAddr["2.2.2.2:2"] = p2.ips[0]
	p2.mu.Unlock()
	if p2.RestoreIP("2.2.2.2:2") {
		t.Fatal("已过期 IP 不应恢复")
	}
}

type fakeCredProvider struct{ fakeProvider }

func (fakeCredProvider) Credentials() (string, string) { return "u", "pw" }

// 连续失败达到阈值自动释放（IP 真不可用）。
func TestAutoReleaseAfterConsecutiveFailures(t *testing.T) {
	prov := &fakeProvider{}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 0
	cfg.IPCapacityConcurrency = 1
	p := newTestPool(t, cfg, prov)
	p.mu.Lock()
	now := time.Now()
	ip := &ProxyIP{Addr: "1.1.1.1:1", State: "active", Healthy: true, AcquiredAt: now, ExpiresAt: now.Add(time.Hour)}
	p.ips = append(p.ips, ip)
	p.byAddr[ip.Addr] = ip
	p.mu.Unlock()
	for i := 0; i < autoReleaseFailThreshold; i++ {
		p.RecordFailure(ip.Addr, nil)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if ip.State != "released" || ip.ReleaseReason == "" {
		t.Fatalf("连续失败达阈值应自动释放: %+v", ip)
	}
}
