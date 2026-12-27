package panel

import (
	"errors"
	"log"
	"math/rand"
	"net/http"
	"sync"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// ── 通用批量进度任务（2026-12-19）────────────────────────────────────────────
//
// 背景：面板上有 8 个「全部/批量」按钮要逐号打上游（保活、密码续期、
// 补全手机号、新手任务、新手礼包、每日领取状态……），原先都是同步 POST，点完
// 浏览器干等到最后一号结束（几十秒到几分钟），没有任何进度、不能中止、页面还会
// 因为 fetch 挂起看起来像卡死。这里抽一套与「刷新积分」（panel_balancetask.go）
// 同构的后台任务框架：启动后立即返回快照，前端 1 秒轮询 /panel/api/progress，
// 画进度条 + 当前号 + 成功/失败/跳过 + 用时，可随时中止。
//
// 每个批量动作对应一种 kind（run/renew/profiles/tasks/grants ...），
// 同一时刻同一 kind 只跑一条（重复点击返回当前快照，不排队也不翻倍打上游）。
// 不同 kind 互不阻塞：比如保活在跑时仍可补全手机号（它们打的不是同一个端点）。
//
// 任务只在内存里（重启后清空）；前端刷新/切页后回到对应视图会重新拉到快照。

// batchJob 是所有批量任务的公开进度快照（JSON 直出给面板）。
type batchJob struct {
	Kind      string    `json:"kind"`
	Label     string    `json:"label,omitempty"`
	Running   bool      `json:"running"`
	Total     int       `json:"total"`
	Done      int       `json:"done"`
	OK        int       `json:"ok"`
	Failed    int       `json:"failed"`
	Skipped   int       `json:"skipped"`
	Current   string    `json:"current,omitempty"`
	CurrentAt time.Time `json:"current_at,omitzero"`
	StartedAt time.Time `json:"started_at,omitzero"`
	EndedAt   time.Time `json:"ended_at,omitzero"`
	Aborted   string    `json:"aborted,omitempty"` // 非空 = 被用户中止（或连败中止）
	Error     string    `json:"error,omitempty"`   // 最近一次失败摘要
	Last      string    `json:"last,omitempty"`    // 最近一条结果摘要
	// 可选的补充细节（不同 kind 各自填，前端按 kind 展示）。
	PasswordSet int      `json:"password_set,omitempty"`
	Manual      []string `json:"manual,omitempty"` // 需人工处理的账号
	// ManualDetails uid → 原因；前端展开「需人工」列表时直接展示。
	ManualDetails map[string]string `json:"manual_details,omitempty"`
	Updated       int               `json:"updated,omitempty"`
	Suspicious    int               `json:"suspicious,omitempty"` // 设备体检发现的设备异常数
	Results       []any             `json:"results,omitempty"`    // 原始逐号结果（部分 kind 需要）
	// GapMinSec/GapMaxSec 本轮号间随机间隔（仅信息展示）。
	GapMinSec float64 `json:"gap_min_sec,omitempty"`
	GapMaxSec float64 `json:"gap_max_sec,omitempty"`
}

// batchWorker 执行一个后台批量任务。report 的 uid 为 "" 表示不更新当前号。
// 返回后框架自动补齐 done/endedAt。ok/failed/skipped 的计数由任务自己在每次
// report 时累加（通过 job 指针直接改），框架在收尾时置 Running=false。
type batchWorker func(job *batchJob, report func(uid, label string, okN, failN, skipN int, msg string), stop func() bool) error

type batchTask struct {
	job    batchJob
	cancel chan struct{}
	// busy 后台 goroutine 还在跑（含「用户已点中止、当前号请求未返回」的收尾期）：
	// 收尾期里不能再起同 kind 的新任务，否则两轮 goroutine 会同时打同一批号。
	busy bool
}

// progressHub 管理所有批量进度任务（每种 kind 一个槽位）。
type progressHub struct {
	mu    sync.Mutex
	tasks map[string]*batchTask
}

// cloneManualDetails 深拷贝 manual_details（避免前端快照与活任务共享 map）。
func cloneManualDetails(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func newProgressHub() *progressHub {
	return &progressHub{tasks: map[string]*batchTask{}}
}

// batchTaskStart 启动一个 kind 的后台任务：同一 kind 已在跑时直接返回当前快照
// （不排队、不翻倍打上游）。立即返回，不等任务结束。
func (p *Panel) batchTaskStart(kind, label string, total int, gapMin, gapMax time.Duration, worker batchWorker) batchJob {
	p.prog.mu.Lock()
	if t, ok := p.prog.tasks[kind]; ok && (t.job.Running || t.busy) {
		s := t.job
		s.Running = t.job.Running
		s.Manual = append([]string(nil), t.job.Manual...)
		p.prog.mu.Unlock()
		return s
	}
	now := time.Now()
	bt := &batchTask{
		job: batchJob{
			Kind: kind, Label: label, Running: true, Total: total,
			StartedAt: now, GapMinSec: gapMin.Seconds(), GapMaxSec: gapMax.Seconds(),
		},
		cancel: make(chan struct{}),
		busy:   true,
	}
	p.prog.tasks[kind] = bt
	out := bt.job
	p.prog.mu.Unlock()

	go p.runBatchTask(bt, worker)
	return out
}

// runBatchTask 执行任务并维护快照收尾。
func (p *Panel) runBatchTask(bt *batchTask, worker batchWorker) {
	kind := bt.job.Kind
	report := func(uid, label string, okN, failN, skipN int, msg string) {
		p.prog.mu.Lock()
		defer p.prog.mu.Unlock()
		j := &bt.job
		if uid != "" {
			j.Current = label
			j.CurrentAt = time.Now()
		}
		j.Done++
		j.OK += okN
		j.Failed += failN
		j.Skipped += skipN
		if msg != "" {
			j.Last = msg
		}
		if failN > 0 {
			if label != "" {
				j.Error = label + "：" + msg
			} else {
				j.Error = msg
			}
		}
	}
	stop := func() bool {
		select {
		case <-bt.cancel:
			return true
		default:
			return false
		}
	}
	err := worker(&bt.job, report, stop)

	p.prog.mu.Lock()
	bt.busy = false
	j := &bt.job
	j.Running = false
	j.Current = ""
	j.CurrentAt = time.Time{}
	if j.EndedAt.IsZero() {
		j.EndedAt = time.Now()
	}
	if err != nil && j.Error == "" {
		j.Error = publicErr(err)
	}
	aborted := j.Aborted != ""
	snap := *j
	p.prog.mu.Unlock()
	log.Printf("[batch] %s 完成：共 %d（成功 %d / 失败 %d / 跳过 %d）%s",
		kind, snap.Total, snap.OK, snap.Failed, snap.Skipped, func() string {
			if aborted {
				return "（" + snap.Aborted + "）"
			}
			return ""
		}())
}

// batchKindRunning 某 kind 是否有任务在跑（用于互斥组判断）。
func (p *Panel) batchKindRunning(kind string) bool {
	p.prog.mu.Lock()
	defer p.prog.mu.Unlock()
	t, ok := p.prog.tasks[kind]
	return ok && t.job.Running
}

// batchTaskStatus 返回某 kind 的当前快照（没有跑过时返回零值 Running=false）。
func (p *Panel) batchTaskStatus(kind string) batchJob {
	p.prog.mu.Lock()
	defer p.prog.mu.Unlock()
	if t, ok := p.prog.tasks[kind]; ok {
		s := t.job
		s.Manual = append([]string(nil), t.job.Manual...)
		s.ManualDetails = cloneManualDetails(t.job.ManualDetails)
		return s
	}
	return batchJob{Running: false}
}

// batchTaskStop 请求中止某 kind 的任务：当前号跑完即停。
func (p *Panel) batchTaskStop(kind string) batchJob {
	p.prog.mu.Lock()
	defer p.prog.mu.Unlock()
	t, ok := p.prog.tasks[kind]
	if !ok {
		return batchJob{}
	}
	if t.job.Running {
		select {
		case <-t.cancel:
		default:
			close(t.cancel)
		}
		t.job.Running = false
		t.job.Current = ""
		t.job.CurrentAt = time.Time{}
		t.job.Aborted = "用户中止（当前账号跑完后停止）"
		if t.job.EndedAt.IsZero() {
			t.job.EndedAt = time.Now()
		}
	}
	s := t.job
	s.Manual = append([]string(nil), t.job.Manual...)
	s.ManualDetails = cloneManualDetails(t.job.ManualDetails)
	return s
}

// batchTaskAll 返回所有 kind 的最近快照（key=kind，含逐号 Results）。
func (p *Panel) batchTaskAll() map[string]batchJob {
	return p.batchTaskSnapshots(true)
}

// batchTaskSummaryAll 返回所有 kind 的最近快照，但**不带 Results**：overview 每 5s
// 拉一次，tasks/profiles 的逐号结果可能有上百行，不能塞进首屏 JSON。
func (p *Panel) batchTaskSummaryAll() map[string]batchJob {
	return p.batchTaskSnapshots(false)
}

func (p *Panel) batchTaskSnapshots(withResults bool) map[string]batchJob {
	p.prog.mu.Lock()
	defer p.prog.mu.Unlock()
	out := make(map[string]batchJob, len(p.prog.tasks))
	for k, t := range p.prog.tasks {
		s := t.job
		s.Manual = append([]string(nil), t.job.Manual...)
		s.ManualDetails = cloneManualDetails(t.job.ManualDetails)
		if !withResults {
			s.Results = nil
		}
		out[k] = s
	}
	return out
}

// batchProgressHandler GET /panel/api/progress → 全部批量任务快照（kind → job）。
func (p *Panel) batchProgressHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "jobs": p.batchTaskAll()})
}

// batchStopHandler POST /panel/api/progress/{kind}/stop → 中止某类批量任务。
func (p *Panel) batchStopHandler(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	if kind == "" {
		writeErr(w, http.StatusBadRequest, "缺 kind")
		return
	}
	job := p.batchTaskStop(kind)
	log.Printf("[batch] 用户中止 %s（已完成 %d/%d）", kind, job.Done, job.Total)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}

// ── 批量任务公共小工具 ──────────────────────────────────────────────────────

// 批量进度任务 kind（前端按这个 key 画对应位置的进度条）。
const (
	batchKindKeepalive   = "keepalive"   // 全部保活
	batchKindGrants      = "grants"      // 领新手礼包
	batchKindRenew       = "renew"       // 全池密码续期（renew-all）
	batchKindChange      = "change"      // 批量改密码（change-all-passwords）
	batchKindProfiles    = "profiles"    // 补全手机号
	batchKindTasks       = "tasks"       // 新手任务查询
	batchKindProbe       = "probe"       // 冷却账号批量测活
	batchKindRescue      = "rescue"      // 复测 200114 自动禁用账号
	batchKindDeviceAudit = "deviceaudit" // 设备信任体检
)

// batchGap 随机等待 [lo, hi]。
func batchGap(lo, hi time.Duration) time.Duration {
	if hi <= lo {
		return lo
	}
	return lo + time.Duration(rand.Int63n(int64(hi-lo)+1))
}

// batchSleep 可被中止打断的等待：返回 false 表示被中止。50ms 粒度轮询，中止响应快。
func batchSleep(stop func() bool, d time.Duration) bool {
	if d <= 0 {
		return !stop()
	}
	step := 50 * time.Millisecond
	for {
		if stop() {
			return false
		}
		if d <= 0 {
			return true
		}
		w := step
		if d < w {
			w = d
		}
		time.Sleep(w)
		d -= w
	}
}

// batchJobSkipInit 把「启动时就跳过的号」先记进快照（不逐号 report）。
func (p *Panel) batchJobSkipInit(j *batchJob, skipped int) {
	if skipped <= 0 {
		return
	}
	p.prog.mu.Lock()
	j.Skipped += skipped
	p.prog.mu.Unlock()
}

// batchSetLast 更新快照的「最近一条摘要」（如排队等待提示）。
func (p *Panel) batchSetLast(j *batchJob, msg string) {
	p.prog.mu.Lock()
	j.Last = msg
	p.prog.mu.Unlock()
}

// batchLabel 返回账号展示标签「昵称 · uid」。
func (p *Panel) batchLabel(uid string) string {
	if st, ok := p.cfg.Pool.Status(uid); ok && st.Nickname != "" {
		return st.Nickname + " · " + uid
	}
	return uid
}

// noteAuthFailureMaybe 账号级鉴权失败统一处置：面板所有单号/批量接口（刷新 token、
// 刷新积分、补全手机号、新手任务/礼包、打卡挑战等）遇到 401 或上游封禁都走这里。
//   - ErrSessionDead（401 凭证失效）→ 立即禁用本地账号（pool.NoteSessionDead）；
//   - ErrAccountDisabled（403 platform account unavailable，账号被上游禁用）→ 立即禁用。
func (p *Panel) noteAuthFailureMaybe(uid string, err error) {
	kind := upstream.ErrNone
	var ue *upstream.Error
	if errors.As(err, &ue) {
		kind = ue.Kind
	} else {
		var se *upstream.StreamError
		if errors.As(err, &se) {
			kind = se.Kind()
		}
	}
	switch kind {
	case upstream.ErrSessionDead:
		if p.cfg.Pool.NoteSessionDead(uid) {
			log.Printf("[panel] %s: session 失效（401 凭证失效）— 禁用", uid)
		}
	case upstream.ErrAccountDisabled:
		p.cfg.Pool.Disable(uid, "platform account unavailable")
		log.Printf("[panel] %s: 上游已禁用账号（platform account unavailable）— 禁用", uid)
	case upstream.ErrRiskLock:
		p.cfg.Pool.CooldownRisk(uid)
		log.Printf("[panel] %s: 200109 账号级风控锁 — 长冷却", uid)
	case upstream.ErrAccountRestricted:
		if p.cfg.Pool.CooldownModelRestricted(uid) {
			log.Printf("[panel] %s: 200114 连续受限 — 已自动禁用", uid)
		} else {
			log.Printf("[panel] %s: 200114 无权访问模型服务 — 冷却 6h", uid)
		}
	}
}
