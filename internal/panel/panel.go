// Package panel 同进程管理页：账号池、模型、配置、日志。
package panel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/httpauth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/proxy"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/reqlog"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/scheduler"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/usage"
)

// Config 面板依赖。AuthDir 用进程启动时的目录，改配置里的路径要重启才生效。
type Config struct {
	Pool      *pool.Pool
	Upstream  *upstream.Client
	Scheduler *scheduler.Scheduler
	AuthDir   string
	APIKey    string
	Version   string
	// BindAll listen 绑了所有网卡（空密钥时面板对全网开放，不只是本机）——app.js 的提示要分开说。
	BindAll bool
	// CallbackBase 环回授权回调的基址（http://127.0.0.1:<端口>）。空 = 不支持浏览器授权，
	// 面板只能走「导入账号」粘贴。官方授权页只认 127.0.0.1 的环回地址，所以这里不能用 LAN IP。
	CallbackBase string
	Logs         *Ring
	Models       func() []map[string]any
	Usage        *usage.Recorder // 可选，用量台账
	// RequestLog 可选，请求级指标/归档（运行日志页的「请求记录」）。nil = 该接口 501。
	RequestLog *reqlog.Recorder
	ConfigPath string
	LoadConfig func() (any, error)
	SaveConfig func(raw []byte) ([]string, error)
	// ProxyPool 可选：短效代理池（面板「代理池」视图与运维接口用）。nil = 未启用。
	ProxyPool *proxy.Pool
}

// Panel 挂在 /panel/ 下，pattern 使用完整路径。
type Panel struct {
	cfg     Config
	mux     *http.ServeMux
	started time.Time
	logs    *Ring

	// apiKey 随配置热改（面板保存配置后 ApplyAPIKey）。独立存一份而不是读 cfg.APIKey：
	// cfg 是 New 时复制进来的快照，配置改了它不会变。
	keyMu  sync.RWMutex
	apiKey string

	loginMu sync.Mutex
	logins  map[string]loginSession
	// smsAttempts 每个手机号的短信登录尝试时刻（进程内）：这条端点按设计不需要人机校验，
	// 有面板密钥就能对着一个已知手机号猜 6 位码，所以本地留一道限流，别只指望上游。
	smsMu       sync.Mutex
	smsAttempts map[string][]time.Time
	// loginDone 记已成功入池的会话（state → 账号），只服务「同一回调重复提交」的幂等回报。
	loginDone map[string]loginDone

	// invites 缓存：逐号查 /tasks 是 N 次上游请求（80 个号就是 80 次），
	// 60 秒内复用同一份结果，避免每次切到邀请页都对网关连打。
	invitesMu   sync.Mutex
	invitesAt   time.Time
	invitesJSON []byte

	// 积分对账（逐号查上游流水）是 N 次网络请求：打开「请求记录」时同步跑会把
	// 页面拖到几十秒（138 个号实测 33–55s），再加前端 5s 轮询就是持续打满。
	// 改成后台跑 + 最短间隔，接口本身只读归档/内存，立刻返回。
	reconcileMu   sync.Mutex
	reconcileAt   time.Time
	reconcileBusy bool

	// bal 「刷新全部积分」后台任务：串行 + 号间 1~2s 随机间隔，前端轮询进度。
	// 放在面板而不是调度器：它只为面板按钮服务，且要能被 /balance/stop 中止。
	bal balTask

	// chal 打卡挑战（2026-winter）全池概览缓存（3 分钟）。
	chal challengeState
	// chalTask 批量打卡 / 批量抽奖后台任务（串行 + 号间间隔）。
	chalTask chalTask
	// chalShop 兑换商店（2026-winter 坚果商店）全池快照缓存（3 分钟）。
	chalShop chalShopState

	// pwInitMu 入池自动设密码的单飞锁：同一 uid 的「设密码 → 密码登录 → 落盘」不能被
	// 入池异步任务 / 调度器每小时兜底 / 面板按钮三路并发打（设过一次后上游会拒重设，
	// 并发还会互相顶掉刚换的新票）。
	pwInitMu sync.Mutex
	// saveMu 串行化 saveAccount（落盘 + Pool.Add）：同 uid 并发入池时，
	// 「继承旧密码 → 写盘 → 入池」必须原子，否则两条路径会互相覆盖刚写进去的密码。
	saveMu sync.Mutex

	// prog 所有批量进度任务（保活/密码/补全手机号/新手任务/新手礼包/每日领取状态…）。
	// 「刷新积分」「打卡挑战」另有专用任务（panel_balancetask.go / challenge_task.go），
	// 因为它们持有调度器锁、快照字段更多（并发/重试队列）。
	prog *progressHub
}

// New 构建面板。Logs 为空时自建一个环，但 main 应传入和标准日志共用的那个。
func New(cfg Config) *Panel {
	if cfg.Logs == nil {
		cfg.Logs = NewRing(400)
	}
	p := &Panel{
		cfg:         cfg,
		apiKey:      cfg.APIKey,
		mux:         http.NewServeMux(),
		started:     time.Now(),
		logs:        cfg.Logs,
		prog:        newProgressHub(),
		logins:      map[string]loginSession{},
		smsAttempts: map[string][]time.Time{},
		loginDone:   map[string]loginDone{},
	}
	p.mux.HandleFunc("GET /panel/{$}", p.index)
	p.mux.HandleFunc("GET /panel/app.js", p.appScript)
	p.mux.HandleFunc("GET /panel/theme.js", p.themeScript)
	p.mux.HandleFunc("GET /panel/api/overview", p.withAuth(p.overview))
	// 通用批量进度任务：GET 全部快照 / POST 中止某 kind（见 progtask.go）。
	p.mux.HandleFunc("GET /panel/api/progress", p.withAuth(p.batchProgressHandler))
	p.mux.HandleFunc("POST /panel/api/progress/{kind}/stop", p.withAuth(p.batchStopHandler))
	p.mux.HandleFunc("GET /panel/api/logs", p.withAuth(p.logsHandler))
	p.mux.HandleFunc("GET /panel/api/request_logs", p.withAuth(p.requestLogs))
	p.mux.HandleFunc("GET /panel/api/models", p.withAuth(p.models))
	p.mux.HandleFunc("GET /panel/api/packages", p.withAuth(p.packages))
	p.mux.HandleFunc("GET /panel/api/usage", p.withAuth(p.usage))
	p.mux.HandleFunc("POST /panel/api/usage/save", p.withAuth(p.usageSave))
	p.mux.HandleFunc("GET /panel/api/config", p.withAuth(p.getConfig))
	p.mux.HandleFunc("POST /panel/api/config", p.withAuth(p.saveConfig))
	// 短效代理池状态与最近生命周期事件（只读）。
	p.mux.HandleFunc("GET /panel/api/proxy/status", p.withAuth(p.proxyStatus))
	p.mux.HandleFunc("GET /panel/api/proxy/events", p.withAuth(p.proxyEvents))
	p.mux.HandleFunc("POST /panel/api/proxy/release", p.withAuth(p.proxyRelease))
	p.mux.HandleFunc("POST /panel/api/proxy/balance", p.withAuth(p.proxyRefreshBalance))
	p.mux.HandleFunc("POST /panel/api/login/start", p.withAuth(p.loginStart))
	// 环回授权回调不带 Bearer：它是浏览器跳转过来的，不是面板前端发的请求（见 authCallback）。
	p.mux.HandleFunc("GET /auth/callback", p.authCallback)
	p.mux.HandleFunc("GET /panel/api/login/poll", p.withAuth(p.loginPoll))
	// 微信扫码登录：不需要回调地址，服务器/局域网部署也能用（见 qrlogin.go）。
	p.mux.HandleFunc("POST /panel/api/login/qr/start", p.withAuth(p.loginQrStart))
	p.mux.HandleFunc("GET /panel/api/login/qr.png", p.withAuth(p.loginQrImage))
	// 粘贴回调链接（跨机/服务器部署时 127.0.0.1 回调到不了，走这条）。
	p.mux.HandleFunc("POST /panel/api/login/code", p.withAuth(p.loginCode))
	// 手机号 + 验证码：发码走官方 auth 域的 /send_sms，登录走 /login_with_sms
	// （手机号必须密文，见 upstream.EncryptSmsField）。登录那条不需要滑块，
	// 所以「官网/客户端取码 + 面板登录」也成立。
	p.mux.HandleFunc("GET /panel/api/login/sms/nations", p.withAuth(p.smsNations))
	p.mux.HandleFunc("POST /panel/api/login/sms/send", p.withAuth(p.loginSmsSend))
	p.mux.HandleFunc("POST /panel/api/login/sms", p.withAuth(p.loginSms))
	// refreshToken 直登：不经过浏览器把号加进来（对方只给了一条 refresh_token 时的备用入口）。
	p.mux.HandleFunc("POST /panel/api/login/refresh", p.withAuth(p.loginRefresh))
	p.mux.HandleFunc("POST /panel/api/balance", p.withAuth(p.balanceAll))
	// 刷新全部积分的进度 / 中止。POST /balance 本身已经变成异步（启动即返回），
	// 这三个端点合起来就是一个「串行队列」：任何入口都只会有一条队列在打上游。
	p.mux.HandleFunc("GET /panel/api/balance/status", p.withAuth(p.balanceStatus))
	p.mux.HandleFunc("POST /panel/api/balance/stop", p.withAuth(p.balanceStop))
	p.mux.HandleFunc("POST /panel/api/keepalive", p.withAuth(p.keepaliveAll))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/balance", p.withAuth(p.accountBalance))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/disable", p.withAuth(p.accountDisable))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/enable", p.withAuth(p.accountEnable))
	// 手动「优先消耗」标记：优先组里的号始终先被选中（高于每日积分/快过期/权重），
	// 用于尽快把指定账号的积分花光。测试用来看它是「设置/取消」两条动作。
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/prefer", p.withAuth(p.accountPrefer))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/unprefer", p.withAuth(p.accountUnprefer))
	p.mux.HandleFunc("GET /panel/api/preferred", p.withAuth(p.preferredList))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/clear-cooldown", p.withAuth(p.accountClear))
	// 换 ug 族设备指纹（手动解 9074 风控标记）。
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/remove", p.withAuth(p.accountRemove))
	// 运维单号动作与批量导入（见 ops.go）。导入端点收「回调链接」或「凭证 JSON」裸文本。
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/refresh", p.withAuth(p.accountRefreshToken))
	// IAM 密码续期（2026-12-19）：设密码 / 填写已有密码 / 单号续期 / 全池续期（见 password.go）
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/set-password", p.withAuth(p.accountSetPassword))
	p.mux.HandleFunc("GET /panel/api/accounts/{uid}/password", p.withAuth(p.accountPasswordValue))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/password", p.withAuth(p.accountPassword))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/renew-password", p.withAuth(p.accountRenewPassword))
	p.mux.HandleFunc("POST /panel/api/accounts/renew-all", p.withAuth(p.renewAllPasswords))
	// 入池自动设密码的手动入口：单号补设（见 password.go autoInitAccountPassword）
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/auto-password", p.withAuth(p.accountAutoPassword))
	// 用已保存的旧密码改成新随机密码并立即续期（POST /api/iam/v1/account/password/old）。
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/change-password", p.withAuth(p.accountChangePassword))
	p.mux.HandleFunc("POST /panel/api/accounts/change-all-passwords", p.withAuth(p.changeAllPasswords))
	p.mux.HandleFunc("GET /panel/api/accounts/{uid}/json", p.withAuth(p.accountCredential))
	// 账号专属设备标识（一账号一设备，生成后固定；上游按设备绑定活跃会话）。
	p.mux.HandleFunc("GET /panel/api/accounts/{uid}/device", p.withAuth(p.accountDevice))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/device", p.withAuth(p.accountDeviceSet))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/device/rotate", p.withAuth(p.accountDeviceRotate))
	p.mux.HandleFunc("POST /panel/api/accounts/device-audit", p.withAuth(p.accountsDeviceAudit))
	p.mux.HandleFunc("POST /panel/api/accounts/import", p.withAuth(p.accountImport))
	// 导出 JSON 批量导入（2026-12-20）：客户端导出的账号 JSON / 数组 / {"accounts":[…]}，
	// 原样落盘全部有用字段（密码/设备/注册资料/邀请归因/积分快照/原始导出）并直接入池。
	p.mux.HandleFunc("POST /panel/api/accounts/json-import", p.withAuth(p.jsonImport))
	// 一次性新手礼包（桌面端/移动端各 3000）与任务状态：前者是领取动作，后者只读。
	// 礼包独立成一步（不挂每日领取路径，见 scheduler.claimNewcomerGrants）。
	p.mux.HandleFunc("POST /panel/api/grants", p.withAuth(p.grantsAll))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/grants", p.withAuth(p.accountGrants))
	p.mux.HandleFunc("GET /panel/api/tasks", p.withAuth(p.tasksStatus))
	// 批量补全手机号（授权码入池的号没有 loginid，只能从 user_info 补）
	p.mux.HandleFunc("POST /panel/api/profiles/sync", p.withAuth(p.profilesSync))
	// 单号补绑邀请码（/auth/v1/iam/confirm；是否真正生效以归因回读为准）
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/bind_invite", p.withAuth(p.bindInvite))
	// 池里各账号的邀请码：面板用它拼「带邀请码的注册链接」
	p.mux.HandleFunc("GET /panel/api/invites", p.withAuth(p.invites))
	// 邀请记录明细（只读，20 条/页）：官网「赚取积分」邀请列表同款端点
	p.mux.HandleFunc("GET /panel/api/invite_records", p.withAuth(p.inviteRecords))
	// 「21 天打卡挑战」（2026-winter）：
	// 概览（全池逐号状态聚合，3 分钟缓存） + 单号明细/动作（同意规则/抽奖/领阶段奖励/补卡/记录）。
	p.mux.HandleFunc("GET /panel/api/challenge", p.withAuth(p.challengeOverview))
	p.mux.HandleFunc("GET /panel/api/accounts/{uid}/challenge", p.withAuth(p.accountChallenge))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/challenge/consent", p.withAuth(p.accountChallengeConsent))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/challenge/draw", p.withAuth(p.accountChallengeDraw))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/challenge/claim-rewards", p.withAuth(p.accountChallengeClaimRewards))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/challenge/checkin", p.withAuth(p.accountChallengeCheckin))
	p.mux.HandleFunc("POST /panel/api/accounts/probe", p.withAuth(p.accountsProbe))
	// 单号测活：与批量测活同一套判定，同步返回结果文案（设备异常账号拒绝）。
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/probe", p.withAuth(p.accountProbe))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/challenge/makeup", p.withAuth(p.accountChallengeMakeup))
	p.mux.HandleFunc("GET /panel/api/accounts/{uid}/challenge/records", p.withAuth(p.accountChallengeRecords))
	// 批量打卡 / 批量抽奖（后台串行任务 + 进度轮询 + 中止）
	p.mux.HandleFunc("GET /panel/api/challenge/rewards", p.withAuth(p.challengeRewardsOverview))
	p.mux.HandleFunc("GET /panel/api/challenge/shop", p.withAuth(p.challengeShopOverview))
	p.mux.HandleFunc("POST /panel/api/accounts/{uid}/challenge/shop/exchange", p.withAuth(p.accountChallengeShopExchange))
	p.mux.HandleFunc("POST /panel/api/challenge/shop/task/start", p.withAuth(p.challengeShopTaskStart))
	p.mux.HandleFunc("POST /panel/api/challenge/task/start", p.withAuth(p.challengeTaskStart))
	p.mux.HandleFunc("GET /panel/api/challenge/task/status", p.withAuth(p.challengeTaskStatus))
	p.mux.HandleFunc("POST /panel/api/challenge/task/stop", p.withAuth(p.challengeTaskStop))
	return p
}

func (p *Panel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	p.mux.ServeHTTP(w, r)
}

func (p *Panel) authorized(r *http.Request) bool {
	want := p.key()
	if want == "" {
		// 空密钥 = 只信本机。写操作再收一道同源：本机浏览器上的任意网页都能发跨站简单
		// 请求（表单/fetch），RemoteAddr 依旧是回环，只看 IP 等于对它们全放行——实测
		// 跨站 POST .../remove 会真把凭证删掉。读操作保持原样。
		if !isLoopback(r) {
			return false
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			return true
		}
		return sameOrigin(r)
	}
	return httpauth.VerifyBearer(r, want)
}

// key 当前生效的面板密钥（空 = 不鉴权）。
func (p *Panel) key() string {
	p.keyMu.RLock()
	defer p.keyMu.RUnlock()
	return p.apiKey
}

// ApplyAPIKey 换面板密钥，立即生效（面板保存配置改了 api_key 时调用）。
func (p *Panel) ApplyAPIKey(k string) {
	p.keyMu.Lock()
	p.apiKey = k
	p.keyMu.Unlock()
}

// sameOrigin 写请求是不是面板自己发的：浏览器跨站请求一定带自己的 Origin/Referer，
// 落不到本机或面板自己的 host 上就拒。非浏览器客户端（curl）不带这两个头，放行。
func sameOrigin(r *http.Request) bool {
	ref := r.Header.Get("Origin")
	if ref == "" {
		ref = r.Header.Get("Referer")
	}
	if ref == "" {
		return true
	}
	u, err := url.Parse(ref)
	if err != nil {
		return false
	}
	h := u.Hostname()
	// r.Host 可能带端口、也可能是反代域名：只比主机名部分。
	if hh, _, err := net.SplitHostPort(r.Host); err == nil {
		return strings.EqualFold(h, hh)
	}
	return strings.EqualFold(h, r.Host)
}

// isLoopback 请求是否来自本机。见过转发头就直接判否：隧道/反代（Cloudflare、nps、frp）
// 会把 RemoteAddr 变成 127.0.0.1 并补上转发头，那时「空 key = 仅本机」等于对公众全放行。
func isLoopback(r *http.Request) bool {
	if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Real-Ip") != "" || r.Header.Get("Forwarded") != "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (p *Panel) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 面板 API 一律不缓存：/panel/api/config 的响应体里是明文密钥，/overview 里有账号状态。
		w.Header().Set("Cache-Control", "no-store")
		if !p.authorized(r) {
			writeErr(w, http.StatusUnauthorized, "missing or invalid API key")
			return
		}
		next(w, r)
	}
}

// usagePanelHours 账号池「用量」列的统计窗口，与用量视图默认窗口一致。
const usagePanelHours = 72

// accountRow 账号状态 + 窗口内的用量汇总。嵌入后 JSON 平铺，前端仍按 uid/credits/... 读账号字段，
// 用量在 a.usage（无记录时为 null）。
type accountRow struct {
	pool.Status
	Usage *usage.Agg `json:"usage,omitempty"`
	// 累计口径（不受用量视图窗口影响），字段名与 wb 对齐：
	// 池级重试放大/坏号靠「成功 / 失败 + 在途（Status.InFlight）」一眼可见。
	SuccessCount int64     `json:"success_count,omitempty"`
	ErrTotal     int64     `json:"err_total,omitempty"`
	LastSuccess  time.Time `json:"last_success,omitempty"`
	// ug 族设备指纹（按 uid + 种子派生）：面板展示 + 「换指纹」用。
	// DeviceID 是该账号专属的小浣熊设备标识（一账号一设备，生成后固定）。
	// 上游按设备绑定活跃会话，两个号共用同一设备 ID 会互相顶下线（实测 2026-12-13）。
	DeviceID string `json:"device_id,omitempty"`
	// 今日每日积分领取状态（setting_info.daily_point_claim，仅当天有效）。
	ClaimedToday bool `json:"claimed_today,omitempty"` // 今日每日积分已领
	Claimable    bool `json:"claimable,omitempty"`     // 今日仍可领
	ClaimKnown   bool `json:"claim_known,omitempty"`   // 上面两个是否可信
	// TokenExpiresAt access token 到期时刻（Unix 秒）。与 Status.Expire（积分包到期）不是
	// 一回事：那个是「积分什么时候作废」，这个是「这张票还能用多久」。
	TokenExpiresAt int64 `json:"token_expires_at,omitempty"`
	// HasPassword 是否已保存 IAM 登录密码（用于密码登录续期）。
	HasPassword bool `json:"has_password,omitempty"`
	// PasswordMismatch 密码登录返回了不同账号（旧凭证未覆盖），面板密码列标红提示。
	PasswordMismatch   string `json:"password_mismatch,omitempty"`
	PasswordMismatchAt int64  `json:"password_mismatch_at,omitempty"` // Unix 毫秒
}

func (p *Panel) overview(w http.ResponseWriter, r *http.Request) { p.writeOverview(w, nil) }

// writeOverview 面板首屏 JSON。extra 让动作类端点把「本次发生了什么」搭车带回：
// 前端一次请求就拿到账号状态 + 结果，不必再猜本次拿了多少分。
func (p *Panel) writeOverview(w http.ResponseWriter, extra map[string]any) {
	list := p.cfg.Pool.List()
	var healthy, cooling, disabled int
	for _, st := range list {
		switch {
		case st.Disabled:
			disabled++
		case st.Cooling:
			cooling++
		default:
			healthy++
		}
	}
	// 用量列与用量视图同源（同一份台账、同一窗口）：另存一份每账号累计计数器早晚会和台账
	// 对不上，届时运维得先分辨该信哪个。台账为空/无调用时 usage 缺席，前端显示「—」。
	rows := make([]accountRow, len(list))
	for i, st := range list {
		rows[i] = accountRow{Status: st}
		if a := p.cfg.Pool.AuthByUID(st.UID); a != nil {
			rows[i].DeviceID = a.DeviceIDValue()
			rows[i].HasPassword = a.PasswordValue() != ""
			rows[i].PasswordMismatch, rows[i].PasswordMismatchAt = a.PasswordMismatchInfo()
			// 领取状态只在「今天观测过」时展示：跨天后的旧快照不能冒充今日状态。
			if a.ClaimKnownToday() {
				rows[i].ClaimedToday = a.ClaimedToday
				rows[i].Claimable = a.Claimable
				rows[i].ClaimKnown = true
			}
			// 字段口径是 Unix 秒，但凭证文件里的 exp 历史上存过毫秒；按量级归一，
			// 否则前端会算出「2000 万天后到期」这种明显错的行。
			if v := a.ExpiresAtValue(); v > 1e12 {
				rows[i].TokenExpiresAt = v / 1000
			} else {
				rows[i].TokenExpiresAt = v
			}
		}
	}
	for _, a := range p.cfg.Usage.Snapshot(usagePanelHours, p.nicks()).ByAccount {
		for i := range rows {
			if rows[i].UID != a.Key {
				continue
			}
			agg := a.Agg
			rows[i].Usage = &agg
			// 成功数 = 全历史请求 - 全历史失败：台账每次尝试都记一次，成败都由那一个
			// ok 标记决定，不另算一份计数器。
			if a.Life != nil {
				rows[i].SuccessCount = a.Life.Requests - a.Life.Errors
				rows[i].ErrTotal = a.Life.Errors
			}
			rows[i].LastSuccess = a.LastOK
			break
		}
	}
	// agent 基址现状：上游换域名时这里是第一现场（自动发现 > 显式配置 > 内置常量）。
	hostInfo := map[string]any{}
	if p.cfg.Upstream != nil {
		global, cn := p.cfg.Upstream.AgentHosts()
		hostInfo["agent_host_intl"] = global
		hostInfo["agent_host_cn"] = cn
	}
	// key=有密钥；loopback=空密钥且只绑本机；open=空密钥但绑了所有网卡（面板"本机免鉴权"
	// 的说明此时是错的，前端按这个字段分开提示）。
	scope := "key"
	if p.key() == "" {
		scope = "loopback"
		if p.cfg.BindAll {
			scope = "open"
		}
	}
	// 每日/永久积分汇总（顶部卡片）：每日已用 = 今日发放 - 当前每日剩余。
	// 数据来自每号最近一次余额刷新（v1 或 setting_info+流水推算）；拿不到拆分的号不计入。
	// 可花费/锁定口径：冻结的充值桶不算永久余额；Chargeable 与账面 Credits 的差额
	// 是上游锁定的部分（total_chargeable_points 剔除后剩下的）。
	var dailyBal, dailyToday, permBal, chargeableBal, lockedBal int64
	var chargeableKnown, dailyTodayKnown int
	for _, st := range list {
		dailyBal += st.Daily
		dailyToday += st.DailyToday
		if st.DailyTodayKnown {
			dailyTodayKnown++
		}
		perm := st.Monthly + st.Reward + st.Topup
		if st.TopupFrozen && st.FrozenTopup > 0 {
			perm -= st.FrozenTopup
		}
		if perm < 0 {
			perm = 0
		}
		permBal += perm
		if st.CreditUnit != "usd" && st.CreditsKnown && st.ChargeableKnown {
			chargeableKnown++
			chargeableBal += st.Chargeable
			if st.Credits > st.Chargeable {
				lockedBal += st.Credits - st.Chargeable
			}
		}
	}
	dailyUsed := dailyToday - dailyBal
	if dailyUsed < 0 {
		dailyUsed = 0
	}
	body := map[string]any{
		"version":             p.cfg.Version,
		"uptime_sec":          int(time.Since(p.started).Seconds()),
		"auth_required":       p.key() != "",
		"auth_scope":          scope,
		"total":               len(list),
		"healthy":             healthy,
		"cooling":             cooling,
		"disabled":            disabled,
		"usage_hours":         usagePanelHours,
		"accounts":            rows,
		"daily_balance":       dailyBal,
		"daily_today_granted": dailyToday,
		"daily_today_known":   dailyTodayKnown,
		"daily_used_today":    dailyUsed,
		"permanent_balance":   permBal,
		"chargeable_balance":  chargeableBal,
		"locked_balance":      lockedBal,
		"chargeable_known":    chargeableKnown,
		// 余额接口（v1）403 熔断中：积分列显示的是最后一次成功快照，不是实时值。
		"quota_blocked": p.cfg.Upstream != nil && p.cfg.Upstream.QuotaBlocked(),
	}
	for k, v := range hostInfo {
		body[k] = v
	}
	// 排程现状（下次保活几点 / 余额刷新周期）：面板首屏就能看到，不必翻日志猜。
	if p.cfg.Scheduler != nil {
		body["schedule"] = p.cfg.Scheduler.Status()
	}
	// 当前所有批量任务的进度快照（kind → job 摘要，不带逐号 Results）：overview 轮询
	// 一并带回，前端不必为每个按钮单独轮询；空 map 也带上，前端好判断「没有在跑的任务」。
	// 注意：打卡挑战的 ChallengeTaskStatus 会触发全池现查（缓存过期时 ~7s），不能塞进
	// overview；挑战页有自己的 /challenge/task/status 轮询。
	body["batch_jobs"] = p.batchTaskSummaryAll()
	for k, v := range extra {
		body[k] = v
	}
	writeJSON(w, http.StatusOK, body)
}

// nicks 池内 uid→昵称，仅供展示（不含任何凭证）。
func (p *Panel) nicks() map[string]string {
	nicks := map[string]string{}
	for _, st := range p.cfg.Pool.List() {
		if st.Nickname != "" {
			nicks[st.UID] = st.Nickname
		}
	}
	return nicks
}

func (p *Panel) logsHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"entries": p.logs.Snapshot()})
}

func (p *Panel) models(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Models == nil {
		writeErr(w, http.StatusNotImplemented, "models unavailable")
		return
	}
	// 顺手按官方目录刷一次（10 分钟 TTL，失败静默回落到缓存/静态兜底）：
	// 面板这一页是「官方此刻给了什么」的展示口，不应该只有重启才更新。
	if a := p.cfg.Pool.Peek(); a != nil && p.cfg.Upstream != nil {
		if _, err := p.cfg.Upstream.RefreshModels(a, false); err != nil {
			log.Printf("panel: 模型目录刷新失败（用缓存/兜底）: %v", err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": p.cfg.Models()})
}

// packages 返回全部账号的积分包构成，供「积分构成」视图对比。
// 逐账号**实时**查上游（同 balanceAll 的口径），失败的单列出来不拖累其余账号——
// 一个号凭证过期不该让整页空白。
//
// 口径感知：国内返回积分包（remain/size 是积分），国际返回美元包（remain_usd/limit_usd）。
// 实测国际 Free plan 就是一条 basic_usage_limit=1（$1）、已用 $0.00059 的包，
// 老代码只认 credits_limit 会把它整条跳过 → 面板显示「无积分套餐」，那是假象。
func (p *Panel) packages(w http.ResponseWriter, r *http.Request) {
	type item struct {
		UID      string `json:"uid"`
		Nickname string `json:"nickname,omitempty"`
		Realm    string `json:"realm,omitempty"`
		// CreditUnit 账号级口径，键名与 overview（pool.Status）**必须一致**。
		// 曾经这里叫 unit、overview 叫 credit_unit，前端 isUSD() 只认后者 →
		// 构成视图里美元号被判成积分号，整张卡显示 0（= 用户看到的那个 0）。
		// 同概念两个键名就是这类静默失效的来源，所以这里有 TestPackagesUnitKeyMatchesOverview 兜着。
		CreditUnit string                   `json:"credit_unit"`
		Remain     int64                    `json:"remain"`
		Size       int64                    `json:"size"`
		UsedUSD    float64                  `json:"used_usd,omitempty"`
		LimitUSD   float64                  `json:"limit_usd,omitempty"`
		Packages   []upstream.CreditPackage `json:"packages"`
		Error      string                   `json:"error,omitempty"`
	}
	list := p.cfg.Pool.List()
	out := make([]item, 0, len(list))
	for _, st := range list {
		it := item{UID: st.UID, Nickname: st.Nickname, Realm: st.Realm,
			CreditUnit: upstream.UnitCredit, Packages: []upstream.CreditPackage{}}
		if st.Disabled {
			it.Error = "账号已禁用"
			out = append(out, it)
			continue
		}
		if st.Cooling && (st.Reason == "risk_lock" || st.Reason == "model_restricted") {
			it.Error = "风控冷却中"
			out = append(out, it)
			continue
		}
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			it.Error = "凭证不可用"
			out = append(out, it)
			continue
		}
		packs, u, err := p.cfg.Upstream.BalancePackages(a)
		if err != nil {
			p.noteAuthFailureMaybe(st.UID, err)
			it.Error = err.Error()
			out = append(out, it)
			continue
		}
		it.Packages = packs
		it.CreditUnit = u.Unit
		it.Remain, it.Size = u.Remain, u.Total
		it.UsedUSD, it.LimitUSD = u.UsedUSD, u.LimitUSD
		out = append(out, it)
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": out})
}

// reqIDMarker 请求记录里请求 id 的前缀（reqlog.NewRequestID 生成，16 位 hex）。
const reqIDMarker = "req-"

// reconcileCredits 用上游扣费流水回填请求记录的积分。
//
// 小浣熊不按次回报扣了多少分（token_usage 帧里只有 token），但每笔扣费都会落一条
// 积分流水：biz_type=desktop、points<0、老版本 event_name 里带着我们出站时的
// X-RACCOON-Title（「任务消耗 · req-xxxxxxxxxxxxxxxx」）。历史上的行仍按 rid 回填；
// 新版本 X-RACCOON-Title 对齐官方会话标题（不再含 req-），这些行取不到 rid，保持
// 「—」不估算（准确性优先）。
//
// 只在面板打开「请求记录」时跑一次（每账号一次只读流水请求），不做后台轮询：
// 流水本身滞后 1~3 分钟，用户看的时候对一次就够了。
// reconcileCreditsAsync 触发一次后台对账：最短间隔 2 分钟、同一时刻只跑一轮。
// 打开/轮询「请求记录」只排队，不等它——回填结果在下一轮读取时自然出现。
func (p *Panel) reconcileCreditsAsync() {
	p.reconcileMu.Lock()
	if p.reconcileBusy || time.Since(p.reconcileAt) < 2*time.Minute {
		p.reconcileMu.Unlock()
		return
	}
	p.reconcileBusy = true
	p.reconcileAt = time.Now()
	p.reconcileMu.Unlock()
	go func() {
		defer func() {
			p.reconcileMu.Lock()
			p.reconcileBusy = false
			p.reconcileMu.Unlock()
		}()
		p.reconcileCredits()
	}()
}

func (p *Panel) reconcileCredits() int {
	if p.cfg.RequestLog == nil || p.cfg.Upstream == nil || p.cfg.Pool == nil {
		return 0
	}
	filled := 0
	for _, st := range p.cfg.Pool.List() {
		if st.Disabled || (st.Cooling && (st.Reason == "risk_lock" || st.Reason == "model_restricted")) {
			continue
		}
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		rows, err := p.cfg.Upstream.RecentBills(a, 100)
		if err != nil {
			p.noteAuthFailureMaybe(st.UID, err)
			continue // 单个号查不到流水不拖累其它号，也不报错刷屏
		}
		for _, row := range rows {
			if row.Points >= 0 {
				continue // 只对消费行；发放行与我们无关
			}
			rid := requestIDFromBillEvent(row.EventName)
			if rid == "" {
				continue
			}
			if p.cfg.RequestLog.SetCredit(rid, float64(-row.Points)) {
				filled++
			}
		}
	}
	if filled > 0 {
		log.Printf("panel: 积分对账回填 %d 条请求记录", filled)
	}
	return filled
}

// requestIDFromBillEvent 从流水 event_name 里取我们自己的请求 id（req-…）。
//
// 上游把标题原样拼在「任务消耗 · <title>」后面；没带标题的老行（「桌面端 LLM 对话消耗」）
// 取不到 id，返回空串 = 这条对不上，保持面板上的「—」。
func requestIDFromBillEvent(name string) string {
	i := strings.Index(name, reqIDMarker)
	if i < 0 {
		return ""
	}
	rest := name[i+len(reqIDMarker):]
	// rid 是 req- 加 16 位 hex：只吃连续的十六进制字符，避免把后续标点带进来。
	end := 0
	for end < len(rest) {
		c := rest[end]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			end++
			continue
		}
		break
	}
	if end == 0 {
		return ""
	}
	return reqIDMarker + rest[:end]
}

// requestLogs 请求记录取数：优先读 JSONL 归档（可跨重启）；归档未开时回落到进程内最近 100 条
// metrics.recent——否则「归档默认关」会让这一页永远空白，看起来像功能没做。
// 筛选（关键字/结果）在前端做（一页最多 1000 条，零延迟）。
//
// 读之前先对一次账：上游扣费流水滞后 1~3 分钟，用户打开这一页通常就是想看「刚才那次扣了多少」，
// 顺手回填比让用户等后台轮询更直接（每账号一次只读流水请求）。
func (p *Panel) requestLogs(w http.ResponseWriter, r *http.Request) {
	p.reconcileCreditsAsync()
	if p.cfg.RequestLog == nil {
		writeErr(w, http.StatusNotImplemented, "request logger not available")
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 1000 {
		limit = 1000
	}
	// 筛选在服务端做（不是前端筛已拉取的条目）：时间区间落在更早的时段时，
	// 「最近 N 条」里根本没有那些记录，只能让归档按区间取。判据与归档读盘共用
	// reqlog.Filter，开/关归档两条路径口径一致。
	q := r.URL.Query()
	flt := reqlog.Filter{
		Outcome:   q.Get("outcome"),
		Account:   q.Get("account"),
		Model:     q.Get("model"),
		ClientIP:  q.Get("client_ip"),
		UserAgent: q.Get("user_agent"),
		Retried:   q.Get("retried"),
		Proxied:   q.Get("proxied"),
		From:      parseTimeParam(q.Get("from")),
		To:        parseTimeParam(q.Get("to")),
	}
	snap := p.cfg.RequestLog.Snapshot()
	entries, err := p.cfg.RequestLog.ReadArchive(limit, flt)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// archived 报的是「归档是不是这次取数的来源」（=归档开着），不是「这次取到了几条」：
	// 带筛选条件时「区间内没有记录」是一个真实结果，按条数判断会把它错误地回落成
	// 内存里的最近 N 条，把筛选条件之外的请求显示出来。
	archived := snap.Archive.Enabled
	if !archived {
		// 归档未开：回落到进程内最近事件，同一套筛选条件照过（倒序与归档一致）。
		entries = entries[:0]
		for _, e := range snap.Recent {
			if flt.Match(e) {
				entries = append(entries, e)
			}
		}
		if len(entries) > limit {
			entries = entries[:limit]
		}
	}
	if entries == nil {
		entries = []reqlog.Event{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"metrics":  snap,
		"entries":  entries,
		"limit":    limit,
		"archived": archived,
	})
}

// parseTimeParam 解析时间区间参数：unix 秒 / unix 毫秒 / RFC3339 / 本地
// "2006-01-02T15:04"（datetime-local 的原始值）。空串或不可解析都返回零值，
// 零值在 reqlog.Filter 里表示「不过滤这一端」。
func parseTimeParam(v string) time.Time {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n <= 0 {
			return time.Time{}
		}
		if n > 1e12 {
			return time.UnixMilli(n)
		}
		return time.Unix(n, 0)
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t
	}
	if t, err := time.ParseInLocation("2006-01-02T15:04", v, time.Local); err == nil {
		return t
	}
	return time.Time{}
}

// usage 返回逐请求用量聚合。hours 查询参数控制统计窗口（默认 72，上限 1440=60 天，
// 显式 hours=0 表示全部历史）：汇总卡片/按账号/按模型/时序**全部**按同一窗口统计。
func (p *Panel) usage(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Usage == nil {
		writeErr(w, http.StatusNotImplemented, "usage recorder not available")
		return
	}
	hours := 72
	if v := r.URL.Query().Get("hours"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			hours = n
		}
	}
	if hours > 1440 {
		hours = 1440
	}
	writeJSON(w, http.StatusOK, p.cfg.Usage.Snapshot(hours, p.nicks()))
}

// usageSave 立即把内存里的用量桶落盘（正常由后台 30s 防抖刷新负责）。
func (p *Panel) usageSave(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Usage == nil {
		writeErr(w, http.StatusNotImplemented, "usage recorder not available")
		return
	}
	p.cfg.Usage.Save()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (p *Panel) getConfig(w http.ResponseWriter, r *http.Request) {
	if p.cfg.LoadConfig == nil {
		writeErr(w, http.StatusNotImplemented, "config api not available")
		return
	}
	cfg, err := p.cfg.LoadConfig()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "load config failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": p.cfg.ConfigPath, "config": cfg})
}

func (p *Panel) saveConfig(w http.ResponseWriter, r *http.Request) {
	if p.cfg.SaveConfig == nil {
		writeErr(w, http.StatusNotImplemented, "config api not available")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	restart, err := p.cfg.SaveConfig(raw)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if restart == nil {
		restart = []string{}
	}
	log.Printf("panel: config saved restart_fields=%d", len(restart))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "restart_required": restart})
}

// keepaliveAll 启动「全部保活」后台任务：逐号刷新 token（不花积分，只刷新凭证）。
// 后台串行 + 号间 200ms，进度走通用进度任务（kind=keepalive），前端 1s 轮询。
func (p *Panel) keepaliveAll(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler unavailable")
		return
	}
	// 调度器自动保活（整点轮）走 RunRefreshNow（自带 refreshLock 单飞）；本任务每次
	// RefreshToken 是纯 HTTP 调用，调度器并发跑时两边都在刷新同一批号——概率低且
	// ExchangeToken 幂等，不额外加锁。任务本身已有「同 kind 只跑一条」保护。
	// 名额：禁用号不刷；没有 refresh_token 的号跳（与 RunRefreshNow 同口径）。
	uids := make([]string, 0, 16)
	skipped := 0
	for _, st := range p.cfg.Pool.List() {
		if st.Disabled {
			skipped++
			continue
		}
		if st.Cooling && (st.Reason == "risk_lock" || st.Reason == "model_restricted") {
			skipped++
			continue
		}
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.RefreshTokenValue() == "" {
			skipped++
			continue
		}
		uids = append(uids, st.UID)
	}
	job := p.batchTaskStart(batchKindKeepalive, "全部保活", len(uids)+skipped, 150*time.Millisecond, 350*time.Millisecond,
		func(j *batchJob, report func(uid, label string, okN, failN, skipN int, msg string), stop func() bool) error {
			// 与周期刷新 / 定时保活 / 面板刷新积分共用调度器的刷新通道（refreshLock）：
			// 别的刷新在跑时等它结束（可被中止打断），避免两路同时刷新同一批 token。
			if p.cfg.Scheduler != nil {
				for !p.cfg.Scheduler.TryLockRefresh() {
					if stop() {
						return nil
					}
					p.batchSetLast(j, "等待刷新积分/定时任务结束…")
					if !batchSleep(stop, 500*time.Millisecond) {
						return nil
					}
				}
				defer p.cfg.Scheduler.UnlockRefresh()
			}
			p.batchJobSkipInit(j, skipped)
			for i, uid := range uids {
				if i > 0 {
					if !batchSleep(stop, batchGap(150*time.Millisecond, 350*time.Millisecond)) {
						return nil
					}
				}
				if stop() {
					return nil
				}
				a := p.cfg.Pool.AuthByUID(uid)
				label := p.batchLabel(uid)
				if a == nil {
					report(uid, label, 0, 0, 1, "凭证不可用，跳过")
					continue
				}
				if err := p.cfg.Upstream.RefreshToken(a); err != nil {
					p.noteAuthFailureMaybe(uid, err)
					report(uid, label, 0, 1, 0, publicErr(err))
					continue
				}
				p.cfg.Pool.ClearSessionDead(uid)
				if err := a.SaveAtomic(); err != nil {
					report(uid, label, 0, 1, 0, "新票落盘失败: "+err.Error())
					continue
				}
				report(uid, label, 1, 0, 0, "保活成功")
			}
			return nil
		})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}

// balanceAll 启动「刷新全部积分」（异步，串行队列见 panel_balancetask.go）。
//
// 以前是同步循环、号与号之间**不留间隔**：138 个号连着打，余额接口很快按频率回 403，
// 而 v1 balance 一旦 403 会让全池切到 setting_info，等于每次刷新都在上游留一条风控痕迹。
// 现在一次只跑一个号、号间 1~2s 随机间隔，进度由 /balance/status 轮询。
//
// 已在跑时不另起队列，直接返回当前快照（避免连点把请求频率翻倍）。
func (p *Panel) balanceAll(w http.ResponseWriter, r *http.Request) {
	job := p.BalanceStart()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}

func (p *Panel) balanceStatus(w http.ResponseWriter, r *http.Request) {
	// 只有面板轮询带 settle=1：它会在两次轮询之间补发一次「当前号已完成」的唤醒。
	settle := r.URL.Query().Get("settle") == "1"
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": p.BalanceStatus(settle)})
}

func (p *Panel) balanceStop(w http.ResponseWriter, r *http.Request) {
	job := p.BalanceStop()
	log.Printf("[balance] 用户中止了刷新全部（已完成 %d/%d）", job.Done, job.Total)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}

func (p *Panel) accountBalance(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	if err := p.refreshBalance(uid); err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, scheduler.ErrNotFound) {
			code = http.StatusNotFound
		}
		writeErr(w, code, publicErr(err))
		return
	}
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": st})
}

func (p *Panel) accountDisable(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	if _, exists := p.cfg.Pool.Status(uid); !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	p.cfg.Pool.Disable(uid, "disabled from panel")
	log.Printf("panel: disabled uid=%s", uid)
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": st})
}

// accountEnable 重新启用被禁用的账号（启用后立刻参与选号）。
func (p *Panel) accountEnable(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	old, exists := p.cfg.Pool.Status(uid)
	if !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if !old.Disabled {
		writeErr(w, http.StatusConflict, "account not disabled")
		return
	}
	if !p.cfg.Pool.Enable(uid) {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	log.Printf("panel: enabled uid=%s", uid)
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": st})
}

// accountPrefer 把账号加入「优先消耗」组（持久化，重启不丢）。
//
// POST /panel/api/accounts/{uid}/prefer
func (p *Panel) accountPrefer(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	if !p.cfg.Pool.SetPreferred(uid, true) {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	log.Printf("panel: preferred uid=%s", uid)
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": st})
}

// accountUnprefer 取消「优先消耗」标记。
//
// POST /panel/api/accounts/{uid}/unprefer
func (p *Panel) accountUnprefer(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	if !p.cfg.Pool.SetPreferred(uid, false) {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	log.Printf("panel: unpreferred uid=%s", uid)
	st, _ := p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": st})
}

// preferredList 当前「优先消耗」账号列表（按 uid 排序）。
//
// GET /panel/api/preferred
func (p *Panel) preferredList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uids": p.cfg.Pool.PreferredUIDs()})
}

// accountsDeviceAudit 全池设备信任体检：POST /panel/api/accounts/device-audit
// 逐号调 user_info 读 trusted_device：suspicious 的标 device_untrusted（选号跳过），
// bound/unbound 的清掉标记。后台批量任务（kind=deviceaudit），只读、号间 300ms。
// 网页端重新登录并重新导入凭证后点「设备体检」刷新设备状态（清除旧标记）。
func (p *Panel) accountsDeviceAudit(w http.ResponseWriter, r *http.Request) {
	uids := make([]string, 0, 32)
	skipped := 0
	for _, st := range p.cfg.Pool.List() {
		if st.Disabled {
			skipped++
			continue
		}
		if p.cfg.Pool.AuthByUID(st.UID) == nil {
			skipped++
			continue
		}
		uids = append(uids, st.UID)
	}
	if len(uids) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": batchJob{
			Kind: batchKindDeviceAudit, Label: "设备体检", Running: false, Skipped: skipped,
		}})
		return
	}
	job := p.batchTaskStart(batchKindDeviceAudit, "设备体检", len(uids)+skipped, 300*time.Millisecond, 300*time.Millisecond,
		func(j *batchJob, report func(uid, label string, okN, failN, skipN int, msg string), stop func() bool) error {
			p.batchJobSkipInit(j, skipped)
			suspicious := 0
			for i, uid := range uids {
				if i > 0 && !batchSleep(stop, 300*time.Millisecond) {
					break
				}
				if stop() {
					break
				}
				a := p.cfg.Pool.AuthByUID(uid)
				label := p.batchLabel(uid)
				if a == nil {
					report(uid, label, 0, 0, 1, "凭证不可用")
					continue
				}
				pr, err := p.cfg.Upstream.FetchProfile(a)
				if err != nil {
					p.noteAuthFailureMaybe(uid, err)
					report(uid, label, 0, 1, 0, publicErr(err))
					continue
				}
				untrusted := pr.TrustedState == "suspicious"
				p.cfg.Pool.SetDeviceUntrusted(uid, untrusted)
				if untrusted {
					suspicious++
					report(uid, label, 0, 0, 0, "设备异常（suspicious）")
				} else {
					report(uid, label, 1, 0, 0, "设备正常（"+pr.TrustedState+"）")
				}
			}
			p.prog.mu.Lock()
			j.Suspicious = suspicious
			p.prog.mu.Unlock()
			log.Printf("panel: 设备体检完成 共 %d 个，suspicious %d", len(uids), suspicious)
			return nil
		})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}

func (p *Panel) accountClear(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	st, exists := p.cfg.Pool.Status(uid)
	if !exists {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	if st.Disabled {
		writeErr(w, http.StatusConflict, "account disabled")
		return
	}
	if st.DeviceUntrusted {
		writeErr(w, http.StatusConflict, "该账号设备状态 suspicious（device_session_mismatch），需网页端重新登录后重新导入，无法通过解除冷却恢复")
		return
	}
	if !p.cfg.Pool.ClearCooldown(uid) {
		writeErr(w, http.StatusConflict, "not cooling")
		return
	}
	log.Printf("panel: cooldown cleared uid=%s", uid)
	st, _ = p.cfg.Pool.Status(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": st})
}

func (p *Panel) accountRemove(w http.ResponseWriter, r *http.Request) {
	uid, ok := p.uidFrom(w, r)
	if !ok {
		return
	}
	path, err := authPath(p.cfg.AuthDir, uid)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad uid")
		return
	}
	if _, found := p.cfg.Pool.Remove(uid); !found {
		if _, statErr := os.Stat(path); statErr != nil {
			writeErr(w, http.StatusNotFound, "account not found")
			return
		}
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		writeErr(w, http.StatusInternalServerError, "remove file failed")
		return
	}
	log.Printf("panel: removed uid=%s", uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (p *Panel) refreshBalance(uid string) error {
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return scheduler.ErrNotFound
	}
	// 口径感知：国内写积分、国际写美元。老接口 UserEntUsage 对国际号恒返回 0，
	// 面板就会显示成「无额度」——实测国际 Free plan 有 $1 额度、已用 $0.00059。
	// 用带到期的口径：面板「到期」列与「积分到期提醒」卡片都读 pool 里的 expire，
	// 而余额接口本身不返回到期时间（见 upstream.UserEntUsageDetailWithExpiry）。
	u, err := p.cfg.Upstream.UserEntUsageDetailWithExpiry(a)
	if err != nil {
		// 401 凭证失效 / 403 账号被上游禁用：单号刷新、批量刷新积分都从这里统一禁用账号。
		p.noteAuthFailureMaybe(uid, err)
		return err
	}
	// 桶必须一起写：只传 Remain/Total 会把 daily/reward 清零，单号「刷新」等于
	// 把「每日优先」刚算出来的拆分抹掉。
	// v2 流水也 403（BucketsKnown=false）时保留上一份桶快照，不能拿 0 把拆分抹掉。
	if !u.BucketsKnown {
		if prev, ok := p.cfg.Pool.Status(uid); ok {
			u.Daily, u.DailyToday, u.Monthly, u.Reward, u.Topup = prev.Daily, prev.DailyToday, prev.Monthly, prev.Reward, prev.Topup
			u.DailyTodayKnown = prev.DailyTodayKnown
		}
	}
	p.cfg.Pool.SetBalance(uid, pool.Balance{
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
	p.cfg.Pool.SetExpireCredits(uid, u.ExpirePoints)
	// 余额查询顺手带回了 daily_point_claim（每日积分领取状态），落盘保存。
	if err := a.SaveAtomic(); err != nil {
		log.Printf("panel: %s 余额快照落盘失败: %v", uid, err)
	}
	return nil
}

func (p *Panel) uidFrom(w http.ResponseWriter, r *http.Request) (string, bool) {
	uid := r.PathValue("uid")
	if !validUID(uid) {
		writeErr(w, http.StatusBadRequest, "bad uid")
		return "", false
	}
	return uid, true
}

var uidRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func validUID(s string) bool { return uidRE.MatchString(s) }

// authPath 只允许 auths/{uid}.json，拒绝路径穿越。
func authPath(dir, uid string) (string, error) {
	if dir == "" || !validUID(uid) {
		return "", fmt.Errorf("bad uid")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	full := filepath.Join(absDir, auth.FileNameFor(uid))
	rel, err := filepath.Rel(absDir, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("bad uid")
	}
	return full, nil
}

func publicErr(err error) string {
	if err == nil {
		return ""
	}
	var ue *upstream.Error
	if errors.As(err, &ue) {
		msg := fmt.Sprintf("upstream %s http %d", ue.Kind, ue.Status)
		// 带上上游原话/我们翻的处置：没有它，「刷 token 失败」只剩一个状态码，
		// 运维看不出是「该重登」还是「网络抖动」（换票被拒的四个码就是这么翻出来的）。
		if ue.Msg != "" {
			msg += "：" + ue.Msg
		}
		return msg
	}
	return err.Error()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "encode failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}
