// challenge_task.go 「21 天打卡挑战」批量打卡 / 批量抽奖后台任务。
//
// 与「刷新全部积分」（panel_balancetask.go）同一套交互：串行队列 + 号间随机间隔 +
// 进度快照 + 中止。为什么要后台任务：每号打卡要真发一次模型生成（4~5 秒），
// 全池串行就是几分钟，同步返回只会让前端干等、用户以为卡死。
//
// 频次限制（防限流 / 200109 风控）：
//   - 打卡：串行，号间随机 3~6 秒（叠加生成本身 4~5 秒 ≈ 每 8~11 秒一个号）
//   - 抽奖：串行，每次抽奖之间随机 1.5~3 秒
//   - 不按连败中止：失败号记入重试队列、本轮继续跑完（前 5 个恰好是风控死号时会卡死整轮）。
package panel

import (
	"log"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

const (
	// 打卡号间间隔：生成本身 4~5s，串行 + 该间隔 ≈ 每号 8~11 秒。
	chalGapMin = 3 * time.Second
	chalGapMax = 6 * time.Second
	// 抽奖间隔：抽奖是纯 HTTP 调用（<1s），间隔 1.5~3 秒足够。
	chalDrawGapMin = 1500 * time.Millisecond
	chalDrawGapMax = 3 * time.Second
	// 注意：不再有「连续 N 个失败就中止」的逻辑。实测会遇到前 5 个恰好都是
	// 风控冷却期内的死号，连续失败即中止会让整轮卡死（这 5 个号进重试队列后
	// 下次仍然只跑它们，永远跑不完）。失败账号改为记入重试队列、本轮继续跑完。
	// 单账号最多抽多少次（邀请上限 20 次，兜底防止异常计数把队列拖死）。
	chalMaxDrawsPerAccount = 20
	// 瞬时失败重试：503 / 超时 / 网络抖动等非风控失败，等 3 秒重试一次。
	chalRetryDelay = 3 * time.Second
	// 风控冷却：429/200109 是账号级临时限流（数小时后自动解除），
	// 冷却期内不重试（重试只会继续触发），到期后再进入重试队列。
	chalCooldown = 3 * time.Hour
)

// chalFail 记录一个账号最近一次失败（用于下次批量打卡只重试失败账号）。
type chalFail struct {
	At          time.Time
	RateLimited bool // 429/200109 风控限流（需要冷却）
}

// chalJob 是批量任务的公开快照（JSON 直出给面板）。
type chalJob struct {
	Running   bool      `json:"running"`
	Action    string    `json:"action,omitempty"` // checkin | draw
	Total     int       `json:"total"`
	Done      int       `json:"done"`
	OK        int       `json:"ok"`
	Failed    int       `json:"failed"`
	Skipped   int       `json:"skipped"`
	Current   string    `json:"current,omitempty"`
	CurrentAt time.Time `json:"current_at,omitzero"`
	StartedAt time.Time `json:"started_at,omitzero"`
	EndedAt   time.Time `json:"ended_at,omitzero"`
	Aborted   string    `json:"aborted,omitempty"`
	Error     string    `json:"error,omitempty"`
	GapMinSec float64   `json:"gap_min_sec"`
	GapMaxSec float64   `json:"gap_max_sec"`
	// PrevFailed 是本次任务开始时待重试的失败账号数（0 表示全量重扫未打卡）。
	PrevFailed int `json:"prev_failed,omitempty"`
	// RetryLeft 是当前重试队列中尚未处理的失败账号数（任务未运行时也能看到）。
	RetryLeft int `json:"retry_left,omitempty"`
	// Last 是最近一条结果摘要（「成功/跳过/失败 + 原因」），面板直接展示。
	Last string `json:"last,omitempty"`
}

// chalTask 后台任务状态（mu 保护整块）。
type chalTask struct {
	mu      sync.Mutex
	st      chalJob
	running bool
	// busy 后台 goroutine 还在跑（含「用户已点中止、当前号请求未返回」的收尾期）：
	// 收尾期里不能再起新任务，否则两轮 goroutine 会同时写同一份 st。
	busy bool
	stop chan struct{}
	// failed 失败账号重试队列：uid -> 最近一次失败。下次批量打卡优先只重试这些
	// （已打卡成功的不在队列里，自动跳过；风控号在冷却期内不重试）。
	failed map[string]chalFail
}

// isRateLimited 判断失败原因是否为 429/200109 风控限流。
func isRateLimited(msg string) bool {
	return strings.Contains(msg, "429") || strings.Contains(msg, "200109") ||
		strings.Contains(msg, "限流")
}

// retryCountLocked 返回当前可重试的失败账号数（排除风控冷却期内的号）。调用方需持 t.mu。
func (t *chalTask) retryCountLocked() int {
	n := 0
	for _, f := range t.failed {
		if time.Since(f.At) < chalCooldown && f.RateLimited {
			continue
		}
		n++
	}
	return n
}

// chalGap 返回该动作的随机间隔。
func chalGap(action string) time.Duration {
	lo, hi := chalGapMin, chalGapMax
	switch action {
	case "draw", "shop":
		lo, hi = chalDrawGapMin, chalDrawGapMax
	}
	return lo + time.Duration(rand.Int63n(int64(hi-lo)+1))
}

// ChallengeTaskStart 启动一轮批量任务（action=checkin|draw）。
// 已有任务在跑时返回当前快照，不另起队列。
// 打卡任务：存在失败记录时自动只重试失败账号（已打卡的跳过），队列为空时全量扫描未打卡。
func (p *Panel) ChallengeTaskStart(action string) chalJob {
	t := &p.chalTask
	t.mu.Lock()
	if t.running {
		s := t.st
		s.Running = true
		s.RetryLeft = t.retryCountLocked()
		t.mu.Unlock()
		return s
	}
	if t.busy {
		// 上一轮已请求中止但当前号请求还没返回：不能起新任务（会并发写同一份状态）。
		s := t.st
		s.Running = false
		s.RetryLeft = t.retryCountLocked()
		t.mu.Unlock()
		return s
	}
	t.mu.Unlock()

	// 用概览快照预筛候选。
	// **必须在锁外调用**：缓存过期时这会现查全池（约 7 秒），持锁会卡住 /task/status 轮询。
	rows := p.challengeRowsCached()
	byUID := make(map[string]challengeRow, len(rows))
	for _, rw := range rows {
		byUID[rw.UID] = rw
	}

	// 重试队列：仅打卡任务生效。存在「可重试」的失败记录时只重试这些（已打卡成功的
	// 不在队列里，自动跳过；冷却期内的风控号跳过）。**冷却中的号不算可重试**：
	// 若队列里只剩冷却号，必须回落到全量扫描未打卡账号，否则永远只跑这几个冷却号。
	prevFailed := 0
	var retrySet map[string]bool
	if action == "checkin" {
		retrySet = map[string]bool{}
		t.mu.Lock()
		for uid, f := range t.failed {
			if time.Since(f.At) < chalCooldown && f.RateLimited {
				continue // 风控冷却期内，重试只会继续触发
			}
			retrySet[uid] = true
		}
		t.mu.Unlock()
		if len(retrySet) > 0 {
			prevFailed = len(retrySet)
		} else {
			retrySet = nil // 无可用重试 → 回落到全量扫描
		}
	}

	// 冷却中的风控号（429/200109）排到最后：本轮若遇到它们失败，也不会挡在前排
	// 导致每轮都从同一批死号开始（实测前 5 个恰好都是风控号时会一直卡住）。
	t.mu.Lock()
	cooldownSet := map[string]bool{}
	for uid, f := range t.failed {
		if time.Since(f.At) < chalCooldown && f.RateLimited {
			cooldownSet[uid] = true
		}
	}
	t.mu.Unlock()

	uids := make([]string, 0, 16)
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
		if retrySet != nil {
			// 重试模式：只取队列里的号；已打卡 / 凭证不可用等照常跳过。
			if !retrySet[st.UID] {
				skipped++
				continue
			}
			if rw, ok := byUID[st.UID]; ok && rw.Error == "" && rw.TodayStatus == "checked" {
				skipped++
				continue // 本轮重试前已打卡成功（手动或他处完成），不再重试
			}
			uids = append(uids, st.UID)
			continue
		}
		// 全量模式：抽奖只跑有次数的号，打卡只跑今日未打卡的号。
		// 否则会对 130+ 个「无次数/已打卡」的号白等一轮间隔（实测抽奖空跑 142 个号要 6 分钟）。
		if rw, ok := byUID[st.UID]; ok && rw.Error == "" {
			if action == "draw" {
				if rw.Assets == nil || rw.Assets.DrawCount <= 0 {
					skipped++
					continue
				}
			} else if rw.TodayStatus == "checked" {
				skipped++
				continue
			}
		}
		uids = append(uids, st.UID)
	}
	// 排序：冷却中的风控号排后；其余按累计打卡天数升序（落后/新号优先），
	// 同天数保持稳定顺序（Pool.List 原序），避免每轮总从同一批号开始。
	sort.SliceStable(uids, func(i, j int) bool {
		ci, cj := cooldownSet[uids[i]], cooldownSet[uids[j]]
		if ci != cj {
			return !ci // 非冷却优先
		}
		di, dj := int64(0), int64(0)
		if rw, ok := byUID[uids[i]]; ok && rw.Assets != nil {
			di = rw.Assets.TotalCheckinDays
		}
		if rw, ok := byUID[uids[j]]; ok && rw.Assets != nil {
			dj = rw.Assets.TotalCheckinDays
		}
		return di < dj
	})
	lo, hi := chalGapMin, chalGapMax
	if action == "draw" {
		lo, hi = chalDrawGapMin, chalDrawGapMax
	}
	t.mu.Lock()
	if t.busy || t.running {
		// 并发两次点「开始」：后到的直接返回已启动的那一轮。
		s := t.st
		s.Running = t.running
		s.RetryLeft = t.retryCountLocked()
		t.mu.Unlock()
		return s
	}
	t.running = true
	t.busy = true
	t.stop = make(chan struct{})
	t.st = chalJob{
		Running: true, Action: action, Total: len(uids), Skipped: skipped,
		StartedAt: time.Now(), GapMinSec: lo.Seconds(), GapMaxSec: hi.Seconds(),
		PrevFailed: prevFailed,
	}
	out := t.st
	t.mu.Unlock()
	go p.runChallengeTask(action, uids)
	return out
}

// invalidateChallengeCaches 统一清空打卡相关三份缓存（概览 / 奖励汇总 / 兑换商店）。
// 任何改写活动状态的操作（打卡、抽奖、领奖、补卡、兑换、任务开始/中止）都必须调用它，
// 否则「刷新」后可能读到旧快照。
func (p *Panel) invalidateChallengeCaches() {
	p.chal.mu.Lock()
	p.chal.at, p.chal.json = time.Time{}, nil
	p.chal.rwAt, p.chal.rwJSON = time.Time{}, nil
	p.chal.mu.Unlock()
	p.chalShop.mu.Lock()
	p.chalShop.at, p.chalShop.json = time.Time{}, nil
	p.chalShop.mu.Unlock()
}

// ChallengeTaskStatus 返回任务快照。
func (p *Panel) ChallengeTaskStatus() chalJob {
	t := &p.chalTask
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.st
	s.Running = t.running
	s.RetryLeft = t.retryCountLocked()
	return s
}

// ChallengeTaskStop 请求中止（当前号跑完后不再取下一个）。
func (p *Panel) ChallengeTaskStop() chalJob {
	t := &p.chalTask
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stop != nil {
		select {
		case <-t.stop:
		default:
			close(t.stop)
		}
	}
	t.running = false
	t.st.Running = false
	t.st.Current = ""
	t.st.CurrentAt = time.Time{}
	if t.st.EndedAt.IsZero() {
		t.st.EndedAt = time.Now()
	}
	return t.st
}

// runChallengeTask 串行跑一遍候选账号。
func (p *Panel) runChallengeTask(action string, uids []string) {
	t := &p.chalTask
	stop := p.chalStopCh()
	defer func() {
		t.mu.Lock()
		t.running = false
		t.busy = false
		t.st.Running = false
		t.st.Current = ""
		t.st.CurrentAt = time.Time{}
		if t.st.EndedAt.IsZero() {
			t.st.EndedAt = time.Now()
		}
		s := t.st
		t.mu.Unlock()
		log.Printf("[challenge] 批量%s完成：共 %d 个（成功 %d / 跳过 %d / 失败 %d）%s",
			actionLabel(action), s.Total, s.OK, s.Skipped, s.Failed, s.Aborted)
	}()

	for i, uid := range uids {
		if i > 0 && !p.chalSleep(chalGap(action), stop) {
			return
		}
		select {
		case <-stop:
			return
		default:
		}

		label := uid
		if st, _ := p.cfg.Pool.Status(uid); st.Nickname != "" {
			label = st.Nickname + " · " + uid
		}
		t.mu.Lock()
		t.st.Current = label
		t.st.CurrentAt = time.Now()
		t.mu.Unlock()

		okN, skipN, failedN, msg := p.runChallengeOne(action, uid)

		t.mu.Lock()
		t.st.Done++
		t.st.OK += okN
		t.st.Skipped += skipN
		t.st.Failed += failedN
		t.st.Last = label + "：" + msg
		if failedN > 0 {
			t.st.Error = label + "：" + msg
			// 记录失败：下次批量打卡自动只重试失败账号；风控号带冷却标记。
			// 不再「连续 N 个失败自动中止」：前 N 个恰好是风控死号时会卡死整轮。
			if t.failed == nil {
				t.failed = map[string]chalFail{}
			}
			t.failed[uid] = chalFail{At: time.Now(), RateLimited: isRateLimited(msg)}
		} else {
			delete(t.failed, uid) // 成功/跳过即出队，下次不再重试
		}
		t.mu.Unlock()

		if stop != nil {
			select {
			case <-stop:
				// 用户中止：已处理的号保留结果，未处理的号不再取
				return
			default:
			}
		}
	}
}

// runChallengeOne 处理单个账号，返回 (成功数, 跳过数, 失败数, 摘要)。
// 打卡对瞬时失败（503/超时/网络）自动重试一次；429/200109 风控不重试，
// 直接记入重试队列等冷却后再试，避免把限流窗口越撑越长。
func (p *Panel) runChallengeOne(action, uid string) (int, int, int, string) {
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return 0, 1, 0, "凭证不可用，跳过"
	}
	if action == "draw" {
		return p.runChallengeDraw(a)
	}
	res, err := p.cfg.Upstream.ChallengeCheckin(a)
	if err != nil {
		msg := "打卡失败：" + publicErr(err)
		if isRateLimited(msg) {
			return 0, 0, 1, msg
		}
		// 瞬时失败（503/超时/网络）：等 3 秒重试一次（可被中止打断）。
		if p.chalSleep(chalRetryDelay, p.chalStopCh()) {
			if res2, err2 := p.cfg.Upstream.ChallengeCheckin(a); err2 == nil {
				res = res2
			} else if rl := isRateLimited(publicErr(err2)); rl {
				return 0, 0, 1, "打卡失败（重试）：" + publicErr(err2)
			} else {
				return 0, 0, 1, "打卡失败（重试仍失败）：" + publicErr(err2)
			}
		} else {
			return 0, 0, 1, msg + "（已中止，未重试）"
		}
	}
	switch res.Status {
	case "already_checked":
		return 0, 1, 0, "今日已打卡，跳过"
	case "first_success", "already_done":
		return 1, 0, 0, "打卡成功" + receiptSuffix(res.ReceiptID)
	case "ineligible":
		// ineligible 是 turn 级判定（上游未把本次生成识别为有效打卡），不是账号资格问题：
		// 算「跳过」而不是「失败」——不进重试队列、不触发风控冷却。
		return 0, 1, 0, "上游未判定为有效打卡（ineligible），跳过" + orEmpty(res.Error)
	default:
		return 0, 0, 1, "打卡未成功（" + res.Status + "）" + orEmpty(res.Error)
	}
}

// runChallengeDraw 抽完该账号所有可用次数（单号最多 chalMaxDrawsPerAccount 次）。
func (p *Panel) runChallengeDraw(a *auth.Auth) (int, int, int, string) {
	assets, err := p.cfg.Upstream.ChallengeAssetsOf(a)
	if err != nil {
		return 0, 0, 1, "查询抽奖次数失败：" + publicErr(err)
	}
	left := int(assets.DrawCount)
	if left <= 0 {
		return 0, 1, 0, "无抽奖次数，跳过"
	}
	if left > chalMaxDrawsPerAccount {
		left = chalMaxDrawsPerAccount
	}
	okN, failed := 0, 0
	lastPrize := ""
	for i := 0; i < left; i++ {
		if i > 0 && !p.chalSleep(chalGap("draw"), p.chalStopCh()) {
			break
		}
		d, err := p.cfg.Upstream.ChallengeDraw(a, challengeRequestID())
		if err != nil {
			failed++
			return okN, 0, failed, "抽奖失败：" + publicErr(err)
		}
		okN++
		lastPrize = d.PrizeName
	}
	if okN == 0 {
		return 0, 0, failed, "抽奖失败"
	}
	return okN, 0, failed, "抽奖 " + itoa(okN) + " 次" + prizeSuffix(lastPrize)
}

// chalStopCh 返回本轮中止通道（可能为 nil，此时 select 只等 timer）。
func (p *Panel) chalStopCh() <-chan struct{} {
	t := &p.chalTask
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stop
}

// chalSleep 可被中止打断的等待。
func (p *Panel) chalSleep(d time.Duration, stop <-chan struct{}) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	if stop == nil {
		<-timer.C
		return true
	}
	select {
	case <-stop:
		return false
	case <-timer.C:
		return true
	}
}

func closedChan() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

func actionLabel(a string) string {
	if a == "draw" {
		return "抽奖"
	}
	return "打卡"
}

func receiptSuffix(id string) string {
	if id == "" {
		return ""
	}
	return "（凭证 " + id + "）"
}

func prizeSuffix(name string) string {
	if name == "" {
		return ""
	}
	return "，最近：" + name
}

func orEmpty(s string) string {
	if s == "" {
		return ""
	}
	return "：" + s
}

func itoa(n int) string {
	return strconv.Itoa(n)
}
