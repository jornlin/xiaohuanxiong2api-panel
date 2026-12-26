// main.go xiaohuanxiong2api-panel 入口：加载配置 → 构建 pool → 起 HTTP 服务。
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/panel"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/proxy"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/reqlog"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/scheduler"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/server"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/session"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/usage"
)

// appVersion 面板版本，透出到 /panel/api/overview 的 version（与 workbuddy2api-panel 同口径）。
// 本地构建/源码跑显示 dev；发版由 CI 用 -X main.appVersion=<tag 版本> 注入。
var appVersion = "dev"

// limitsOf 把配置翻成池参数（唯一转换点：启动与热改走同一个函数，不会两处漂移）。
func limitsOf(c *Config) pool.Limits {
	return pool.Limits{
		MaxInFlight:        c.Pool.MaxInFlight,
		BreakerThreshold:   c.Pool.BreakerThreshold,
		BreakerCooldown:    c.BreakerCooldownDur,
		BreakerCooldownMax: c.BreakerCooldownMaxD,
		DegradeThreshold:   c.Pool.DegradeThreshold,
		DegradeCooldown:    c.DegradeCooldownDur,
		DegradeCooldownMax: c.DegradeCooldownMaxD,
		IdleWeightPerHour:  c.Pool.IdleWeightPerHour,
		IdleWeightMax:      c.Pool.IdleWeightMax,
		ExpiringSoon:       c.ExpiringSoonDur,
		PlanCooldown:       c.PlanCreditDur,
		SoftCooldown:       c.SoftRateDur,
		SoftCooldownMax:    c.SoftRateMaxDur,
		PreferDaily:        c.Pool.PreferDailyQuota,
		DailyTailPoints:    c.Pool.DailyTailPoints,
		TokensPerMin:       tokensPerMinOf(c),
	}
}

// tokensPerMinOf 取单账号 token 预算（nil 表示未配置，交给池默认值）。
func tokensPerMinOf(c *Config) int64 {
	if c.Pool.MaxTokensPerMin == nil {
		return -1 // 让 ApplyLimits 的 >=0 判据跳过，保留池默认
	}
	return *c.Pool.MaxTokensPerMin
}

// applyUpstream 出站身份与超时（启动与热改共用）。
func applyUpstream(up *upstream.Client, c *Config) {
	up.SetTimeouts(
		time.Duration(c.Upstream.TimeoutSeconds)*time.Second,
		time.Duration(c.Upstream.HeaderTimeoutSeconds)*time.Second,
		time.Duration(c.Upstream.IdleTimeoutSeconds)*time.Second,
	)
	up.SetIdentity(c.Upstream.UserAgent, c.Upstream.ClientVersion)
	// 网关基址：显式配置优先，留空回落内置常量。这里**必须显式写回**（不能只在非空时
	// 赋值）：否则面板里清空该项后旧值会留在结构体里，用户以为清掉了其实没有。
	// 写侧走 SetAgentHosts：请求路径在并发读这两个字段（applyUpstream 是热路径）。
	llmBase, authBase := c.Upstream.LLMBase, c.Upstream.AuthBase
	if llmBase == "" {
		llmBase = upstream.LLMBase
	}
	if authBase == "" {
		authBase = upstream.AuthBase
	}
	up.SetAgentHosts(llmBase, authBase)
	pointsBase, origin := c.Upstream.PointsBase, c.Upstream.Origin
	if pointsBase == "" {
		pointsBase = upstream.PointsBase
	}
	if origin == "" {
		origin = upstream.Origin
	}
	up.SetAPIHosts(pointsBase, origin)
	// 社区活动域基址（打卡挑战）：显式配置优先，留空由 upstream 回落内置常量。
	up.SetCommunityBase(c.Upstream.CommunityBase)
}

// usagePathFor 由 state 文件路径推出用量台账路径：同目录、文件名 usage.json。
// 这样 config 里改 state_file 时用量数据跟着走，不用多加一个配置项。
func usagePathFor(stateFile string) string { return stateSibling(stateFile, "usage.json") }

// requestArchiveDir 请求归档目录：显式配置优先，否则 state 文件同级的 requests/。
func requestArchiveDir(cfg *Config) string {
	if d := cfg.Logging.RequestArchiveDir; d != "" {
		return d
	}
	return stateSibling(cfg.StateFile, "requests")
}

// stateSibling 返回与 state 文件同目录的指定文件名路径（相对路径场景回落当前目录）。
func stateSibling(stateFile, name string) string {
	dir := filepath.Dir(stateFile)
	if dir == "" || dir == "." {
		return name
	}
	return filepath.Join(dir, name)
}

func main() {
	cfgPath := flag.String("config", "config.json", "path to config json")
	flag.Parse()

	logs := panel.NewRing(400)
	log.SetOutput(io.MultiWriter(os.Stderr, logs))

	// 首次运行自动落一份推荐配置（后面改配置就有文件可编辑/可版本化）。
	if *cfgPath != "" {
		if _, statErr := os.Stat(*cfgPath); os.IsNotExist(statErr) {
			key, err := WriteDefault(*cfgPath)
			if err != nil {
				log.Printf("生成默认配置 %s 失败（继续用内置默认值）: %v", *cfgPath, err)
			} else {
				log.Printf("首次运行：已生成默认配置 %s（已随机生成 api_key）", *cfgPath)
				// 密钥只写 stderr，不进日志环：面板的日志视图里不该出现可用于登录的密钥
				// （环里的脱敏规则是兜底，不是许可）。journalctl / 终端里能看到。
				fmt.Fprintf(os.Stderr, "api_key = %s   （写在 %s 的 api_key 里，也可在面板里改）\n", key, *cfgPath)
			}
		}
	}
	cfg, err := Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	// 账号目录不存在就先建出来：首跑没有账号是正常状态（面板里添加），
	// 不该因此起不来。
	if err := os.MkdirAll(cfg.AuthDir, 0o700); err != nil {
		log.Fatalf("创建账号目录 %s: %v", cfg.AuthDir, err)
	}
	auths, err := auth.LoadDir(cfg.AuthDir)
	if err != nil {
		log.Fatalf("load auths: %v", err)
	}
	log.Printf("loaded %d account(s) from %s", len(auths), cfg.AuthDir)
	if len(auths) == 0 {
		log.Printf("还没有账号：打开面板 → 账号 → 添加账号（浏览器授权或 PAT 导入）")
	}

	bound := cfg.Clone()
	var cfgMu sync.Mutex

	p := pool.New(cfg.StateFile)
	p.ApplyLimits(limitsOf(cfg))
	p.SyncToDir(auths) // 对齐：剔除 state.json 中已删除 auth 文件的幽灵账号

	// 用量台账：进程内累计 + 防抖原子落盘，面板「用量」视图读它。
	usagePath := usagePathFor(cfg.StateFile)
	rec := usage.New(usagePath)
	rec.Start()
	defer rec.Stop()
	log.Printf("[usage] 用量台账 %s（%s）", usagePath, rec.Describe())

	// 请求记录：内存指标 + 可选 JSONL 归档（面板「运行日志」页的请求记录）。
	// 归档目录缺省为 state 文件同级的 requests/（改 state_file 即跟着搬）。
	rlog := reqlog.New(reqlog.Config{
		Dir:           requestArchiveDir(cfg),
		Enabled:       cfg.Logging.RequestArchiveEnabled,
		RetentionDays: cfg.Logging.RequestArchiveRetentionDays,
		MaxBytes:      int64(cfg.Logging.RequestArchiveMaxMB) << 20,
	})
	defer rlog.Close()
	if cfg.Logging.RequestArchiveEnabled {
		log.Printf("[reqlog] 请求归档 %s（保留 %d 天 / 上限 %d MB）", requestArchiveDir(cfg),
			cfg.Logging.RequestArchiveRetentionDays, cfg.Logging.RequestArchiveMaxMB)
	} else {
		log.Printf("[reqlog] 请求记录仅存内存（最近 100 条）；开启 logging.request_archive_enabled 可跨重启保留")
	}

	up := upstream.New()
	applyUpstream(up, cfg)

	// 短效代理池：供应商为快代理即构造（禁用时后台循环不拉取，路由返回 nil 走直连）。
	// ProxyRouter 适配器把账号→IP 路由注入 upstream（聊天/生图/短请求共用）。
	var proxyPool *proxy.Pool
	var proxyProvider *proxy.KuaidailiProvider
	proxyRouter := &proxyAdapter{}
	// 只要供应商是快代理就构造代理池（禁用时 loop 不拉取）：这样在面板里开关
	// 「启用短效代理池」与改凭据都能热生效，不必重启进程。
	if cfg.Proxy.Provider == "kuaidaili" {
		proxyProvider = &proxy.KuaidailiProvider{
			SecretID: cfg.Proxy.SecretID, SecretKey: cfg.Proxy.SecretKey, OrderID: cfg.Proxy.OrderID,
			Username: cfg.Proxy.Username, Password: cfg.Proxy.Password,
		}
		proxyPool = proxy.NewPool(proxyConfigOf(cfg), proxyProvider, proxyStatePath(cfg), proxyLogPath(cfg))
		proxyRouter.set(proxyPool)
		up.SetProxyRouter(proxyRouter)
		defer proxyPool.Close()
	}

	// 会话粘性：同一会话的多轮请求粘同一账号（上游 prompt 缓存命中）。
	sess := session.New(session.Config{
		Enabled:    cfg.SessionSticky.Enabled,
		TTL:        cfg.SessionTTL,
		GCInterval: cfg.SessionGCInterval,
	})
	defer sess.Stop()

	sch := scheduler.New(scheduler.Config{
		Pool:                   p,
		Upstream:               up,
		KeepaliveHours:         cfg.Schedule.KeepaliveHours,
		KeepaliveEnabled:       cfg.Schedule.KeepaliveEnabled,
		BalanceRefreshInterval: cfg.BalanceRefreshInt,
		BalancePace:            paceOf(cfg),
	})

	// 注意：不能把 typed-nil 的 *proxy.Pool 直接赋给接口字段（接口会非 nil，调用方法 panic）。
	var proxyLoad server.ProxyLoadReporter
	if proxyPool != nil {
		proxyLoad = proxyPool
	}
	h := server.NewHandler(server.Config{
		Pool:              p,
		Upstream:          up,
		APIKey:            cfg.APIKey,
		DefaultModel:      cfg.DefaultModel,
		PromptMode:        cfg.Prompt.Mode,
		PromptText:        cfg.PromptText,
		MaxRotate:         cfg.Retry.MaxRotate,
		BusyRotate:        cfg.Retry.BusyRotate,
		RetryDelay:        time.Duration(cfg.Retry.DelayMs) * time.Millisecond,
		RetryMaxDelay:     time.Duration(cfg.Retry.MaxDelayMs) * time.Millisecond,
		Session:           sess,
		Usage:             rec,
		RequestLog:        rlog,
		RequestClientInfo: cfg.Logging.RequestClientInfo,
		ProxyPool:         proxyLoad,
	})
	var pn *panel.Panel // 先声明：SaveConfig 闭包里要调 pn.ApplyAPIKey，赋值在这之后
	pn = panel.New(panel.Config{
		Pool:      p,
		Upstream:  up,
		Scheduler: sch,
		AuthDir:   cfg.AuthDir,
		APIKey:    cfg.APIKey,
		BindAll:   bindsAllInterfaces(cfg.Listen),
		// 浏览器授权的环回回调基址（官方页只认 127.0.0.1）；空 = 该机器只能粘贴导入。
		CallbackBase: loopbackCallbackBase(cfg.Listen),
		Version:      appVersion,
		Logs:         logs,
		Models:       h.Models,
		Usage:        rec,
		RequestLog:   rlog,
		ProxyPool:    proxyPool,
		ConfigPath:   *cfgPath,
		LoadConfig: func() (any, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			// 如实回显整份配置（含 api_key）：面板显示的就是 config.json 的内容。
			return cfg.Clone(), nil
		},
		SaveConfig: func(raw []byte) ([]string, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			next, err := ParseBody(cfg, raw)
			if err != nil {
				return nil, err
			}
			path := *cfgPath
			if path == "" {
				path = "config.json"
			}
			if err := SaveFile(path, next); err != nil {
				return nil, err
			}
			*cfg = *next
			// 热生效：池参数、运行期设置、出站身份/超时、会话粘性开关。
			// 排程（时点/开关/余额周期）走 ApplySchedule：唤醒调度循环重算，不用重启。
			// 只剩 listen/auth_dir/state_file、会话 GC 周期、请求归档需要重启（RestartFields）。
			p.ApplyLimits(limitsOf(next))
			h.ApplyRuntime(server.Runtime{
				DefaultModel:  next.DefaultModel,
				PromptMode:    next.Prompt.Mode,
				PromptText:    next.PromptText,
				APIKey:        next.APIKey,
				MaxRotate:     next.Retry.MaxRotate,
				BusyRotate:    next.Retry.BusyRotate,
				RetryDelay:    time.Duration(next.Retry.DelayMs) * time.Millisecond,
				RetryMaxDelay: time.Duration(next.Retry.MaxDelayMs) * time.Millisecond,
			})
			// force = 本次保存改了余额刷新的节奏或周期：让周期刷新从现在重新计时
			// （否则把 4 小时改成 10 分钟还要等满 4 小时才生效）。
			sch.ApplySchedule(next.Schedule.KeepaliveEnabled, next.Schedule.KeepaliveHours,
				next.BalanceRefreshInt, paceOf(next),
				next.BalanceRefreshInt != cfg.BalanceRefreshInt || paceOf(next) != paceOf(cfg))
			pn.ApplyAPIKey(next.APIKey) // 面板自己也认新密钥，否则保存完就把自己挡在门外
			applyUpstream(up, next)
			if proxyProvider != nil {
				proxyProvider.UpdateConfig(next.Proxy.SecretID, next.Proxy.SecretKey, next.Proxy.OrderID,
					next.Proxy.Username, next.Proxy.Password)
			}
			if proxyPool != nil {
				proxyPool.ApplyConfig(proxyConfigOf(next))
			}
			sess.Apply(session.Config{Enabled: next.SessionSticky.Enabled, TTL: next.SessionTTL})
			// 来源记录开关是热项（每次请求现读）；归档段需重启，由 RestartFields 如实报出。
			h.SetRequestClientInfo(next.Logging.RequestClientInfo)
			return RestartFields(bound, next), nil
		},
	})
	h.MountPanel(pn)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go sch.Run(ctx)
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           h,
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	host := cfg.Listen
	if strings.HasPrefix(host, ":") {
		host = "127.0.0.1" + host
	}
	log.Printf("xhx2api-panel listening on %s (api_key=%v) panel http://%s/panel/", cfg.Listen, cfg.APIKey != "", host)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("http: %v", err)
	}
	log.Printf("bye")
}

// paceOf 把配置里的余额刷新节奏转成调度器口径。
// 用时长而不是小数秒：配置里是秒（可以是 1.5），运行时一律按 Duration 比较与取随机。
func paceOf(c *Config) scheduler.Pace {
	if c == nil {
		return scheduler.Pace{Concurrency: 1}
	}
	b := c.Schedule.BalanceRefresh
	sec := func(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }
	return scheduler.Pace{Concurrency: b.Concurrency, GapMin: sec(b.GapMinSeconds), GapMax: sec(b.GapMaxSeconds)}.Normalize()
}

// proxyConfigOf 把配置翻成 proxy.Config。
func proxyConfigOf(c *Config) proxy.Config {
	return proxy.Config{
		Enabled:               c.Proxy.Enabled,
		DirectMaxConcurrency:  c.Proxy.DirectMaxConcurrency,
		IPCapacityConcurrency: c.Proxy.IPCapacityConcurrency,
		MaxIPs:                c.Proxy.MaxIPs,
		TTLSeconds:            c.Proxy.TTLSeconds,
		CheckIntervalSeconds:  c.Proxy.CheckIntervalSeconds,
		ProbeURL:              c.Proxy.ProbeURL,
		FallbackDirect:        c.Proxy.FallbackDirect,
	}
}

func proxyStatePath(c *Config) string {
	dir := filepath.Dir(c.StateFile)
	if dir == "" || dir == "." {
		return "./data/proxy.json"
	}
	return filepath.Join(dir, "proxy.json")
}

func proxyLogPath(c *Config) string {
	dir := filepath.Dir(c.StateFile)
	if dir == "" || dir == "." {
		return "./data/proxy-events.jsonl"
	}
	return filepath.Join(dir, "proxy-events.jsonl")
}

// proxyAdapter 把 proxy.Pool 适配成 upstream.ProxyRouter。
type proxyAdapter struct {
	mu   sync.RWMutex
	pool *proxy.Pool
}

func (a *proxyAdapter) set(p *proxy.Pool) {
	a.mu.Lock()
	a.pool = p
	a.mu.Unlock()
}
func (a *proxyAdapter) get() *proxy.Pool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.pool
}
func (a *proxyAdapter) Acquire(uid string) (*upstream.ProxyLease, error) {
	p := a.get()
	if p == nil {
		return &upstream.ProxyLease{}, nil
	}
	lease, err := p.Acquire(uid)
	if err != nil {
		return nil, err
	}
	var exit *upstream.ProxyExit
	if lease != nil && lease.Exit != nil {
		exit = &upstream.ProxyExit{Addr: lease.Exit.Addr, Username: lease.Exit.Username, Password: lease.Exit.Password}
	}
	return &upstream.ProxyLease{Exit: exit, OnRelease: lease.Release}, nil
}
func (a *proxyAdapter) FallbackAllowed() bool {
	p := a.get()
	if p == nil {
		return true
	}
	return p.FallbackAllowed()
}
func (a *proxyAdapter) RecordSuccess(addr string, tokens int64) {
	if p := a.get(); p != nil {
		p.RecordSuccess(addr, tokens)
	}
}
func (a *proxyAdapter) RecordFailure(addr string, err error) {
	if p := a.get(); p != nil {
		p.RecordFailure(addr, err)
	}
}
func (a *proxyAdapter) RecordRisk(addr string) {
	if p := a.get(); p != nil {
		p.RecordRisk(addr)
	}
}
