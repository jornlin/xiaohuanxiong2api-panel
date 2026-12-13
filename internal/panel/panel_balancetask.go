package panel

import (
	"log"
	"math/rand/v2"
	"strconv"
	"sync"
	"time"
)

// 刷新全部积分：串行队列 + 进度。
//
// 为什么要后台任务而不是同步返回：全池串行 + 号间间隔时一条请求要跑几分钟
// （138 号 × (0.3s 请求 + 1.5s 间隔) ≈ 4 分钟）。同步返回的话前端只能干等，
// 用户不知道走到哪、还会以为卡死重复点击。
//
// 为什么必须串行：余额接口对同一出口发来的并发/高频请求会按频率拦成 403
// （实测 52 个号连查后 balance/setting_info 同时 403）。而 v1 balance 一旦 403，
// UserEntUsageDetail 会把**全池** 30 分钟切到 setting_info——每次刷新连带建一条更宽的
// 风控痕迹。所以节奏是「一个号跑完 + 随机间隔（默认 1~2s）」。
//
// 间隔取 1~2s 而不是固定 1.5s：固定节拍本身就是特征。浏览器 CDP 场景已实证固定间隔
// 更容易被识别，这里加 ±250ms 抖动。任务在重启后不恢复（状态只在内存，面板会显示空闲）。

const (
	// 号与号之间的随机间隔下限/上限。低于下限失去节奏，高于上限纯拖时间。
	balanceGapMin = time.Second
	balanceGapMax = 2 * time.Second
	// 连续失败到这个数就中止：403/500 连片出现说明已经触发风控，继续打只会把窗口越撑越长，
	// 而且异步任务不会自动「稍后再来」——用户看到中止后自己判断何时重试。
	balanceAbortStreak = 8
)

// 前端空轮询时的补发间隔：两次轮询之间「当前处理的那一个号」可能已经完成，
// 不补的话下一次轮询才知道它变成成功/失败。补发也要过间隔，不额外增加请求频率。
const balanceSettleHold = 800 * time.Millisecond

// balanceJob 是「刷新全部积分」任务的公开快照（JSON 直出给面板）。
type balanceJob struct {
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
	// Aborted 非空表示因连续失败提前中止（值是原因）。
	Aborted string `json:"aborted,omitempty"`
	// Error 是最近一次失败的账号与原因，任务结束后仍保留（用户能看见「为什么失败」）。
	Error string `json:"error,omitempty"`
}

// balTask 后台任务状态。整块由 mu 保护：调度器与面板回调都可能写。
type balTask struct {
	mu      sync.Mutex
	st      balanceJob
	running bool
	stop    chan struct{}
	wake    chan struct{}
	// settleTimer 前端轮询回调里的补发定时器句柄（用于 Stop 时取消）。
	settle *time.Timer
}

// BalanceStart 启动一轮「刷新全部积分」。已有任务在跑时返回 running=true 与当前快照，
// 不排队第二条——叠两条队列等于把请求频率翻倍，正是要避免的事。
func (p *Panel) BalanceStart() balanceJob {
	t := &p.bal
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running {
		s := t.st
		s.Running = true
		return s
	}
	// 名额：禁用的号不查（用户明确不要它了）；凭证不可用（Auth 为空）的跃过并计入 skipped。
	uids := make([]string, 0, 16)
	skipped := 0
	for _, st := range p.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		if p.cfg.Pool.AuthByUID(st.UID) == nil {
			skipped++
			continue
		}
		uids = append(uids, st.UID)
	}
	now := time.Now()
	t.running = true
	t.stop = make(chan struct{})
	t.wake = make(chan struct{}, 1)
	// 整块重建而不是在旧快照上累加：上一轮的 Done/OK/Failed/Aborted 一个都不能带过来。
	t.st = balanceJob{
		Running: true, Total: len(uids) + skipped, Skipped: skipped,
		StartedAt: now,
	}
	go p.runBalanceJob(uids)
	return t.st
}

// BalanceStatus 返回任务快照。settleAll=true 时（来自前端轮询）顺带安排一次短补发：
// 见 balanceSettleHold。
func (p *Panel) BalanceStatus(settle bool) balanceJob {
	t := &p.bal
	t.mu.Lock()
	defer t.mu.Unlock()
	if settle && t.running && t.settle == nil && t.st.Current != "" {
		// 回调里要重新确认任务还在跑：定时器可能恰好在任务结束后才触发，
		// 那时 t.wake 是已结束那一轮留下的旧通道，往里发没意义。
		t.settle = time.AfterFunc(balanceSettleHold, func() {
			t.mu.Lock()
			t.settle = nil
			w := t.wake
			running := t.running
			t.mu.Unlock()
			if !running || w == nil {
				return
			}
			select {
			case w <- struct{}{}:
			default:
			}
		})
	}
	s := t.st
	s.Running = t.running
	return s
}

// BalanceStop 请求中止。当前这个号的请求会跑完，之后不再取下一个。
//
// 运行态在点击的瞬间就翻成 false，**不等后台收尾**：余额请求的上游超时是 120 秒，
// 当当前号正卡在一个慢请求上时，若等它返回才改状态，用户在界面上会看到「正在刷新」
// 一直不动（实测等了 35 秒），自然以为中止没生效。剩下的这个号的结果照常计入统计
// （由后台在收尾时写回），只是界面提前显示为停止。
func (p *Panel) BalanceStop() balanceJob {
	t := &p.bal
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
	// 用时按「用户点中止的时刻」算，不是按后台真正退出的时刻：卡在慢请求上时
	// 两者能差到一两分钟，界面上的「用时」要贴近用户的感受。
	if t.st.EndedAt.IsZero() {
		t.st.EndedAt = time.Now()
	}
	return t.st
}

// runBalanceJob 串行刷一遍，中间按 balanceGapMin~Max 的随机间隔等。
func (p *Panel) runBalanceJob(uids []string) {
	t := &p.bal
	defer func() {
		t.mu.Lock()
		if t.settle != nil {
			t.settle.Stop()
			t.settle = nil
		}
		t.running = false
		t.st.Running = false
		t.st.Current = ""
		t.st.CurrentAt = time.Time{}
		if t.st.EndedAt.IsZero() {
			t.st.EndedAt = time.Now()
		}
		s := t.st
		t.mu.Unlock()
		log.Printf("[balance] 刷新全部完成：共 %d 个（成功 %d / 失败 %d / 跳过 %d）%s",
			s.Total, s.OK, s.Failed, s.Skipped, s.Aborted)
	}()

	streak := 0
	for i, uid := range uids {
		if !p.balancedSleep(gapOf(i)) {
			return // 用户点了中止
		}
		st, _ := p.cfg.Pool.Status(uid)
		label := uid
		if st.Nickname != "" {
			label = st.Nickname + " · " + uid
		}
		t.mu.Lock()
		t.st.Current = label
		t.st.CurrentAt = time.Now()
		t.mu.Unlock()

		err := p.refreshBalance(uid)
		t.mu.Lock()
		t.st.Done++
		if err != nil {
			t.st.Failed++
			streak++
			t.st.Error = label + "：" + publicErr(err)
			if streak >= balanceAbortStreak && i < len(uids)-1 {
				t.st.Aborted = "连续 " + strconv.Itoa(streak) + " 个账号刷新失败（疑似触发上游频率风控），已提前停止"
				t.mu.Unlock()
				return
			}
		} else {
			t.st.OK++
			streak = 0
		}
		snap := t.st
		t.mu.Unlock()
		if err != nil {
			log.Printf("[balance] %s 刷新失败：%v（%d/%d）", uid, err, snap.Done, snap.Total)
		}
	}
}

// balancedSleep 等 d，但可被 Stop 打断（返回 false 表示被中止）。
// 定时器跑一半时又收到补发唤醒（前端轮询发现当前号已完成）就提前结束。
func (p *Panel) balancedSleep(d time.Duration) bool {
	t := &p.bal
	t.mu.Lock()
	stop, wake := t.stop, t.wake
	t.mu.Unlock()
	if stop == nil {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-stop:
		return false
	case <-timer.C:
		return true
	case <-wake:
		// 补发：当前号已完成 → 前端的「进行中」标记该变了，不必再等满间隔。
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		return true
	}
}

// gapOf 第 i 个号之前的间隔：首个不等；之后 1~2s 随机（见 balanceGapMin/Max）。
func gapOf(i int) time.Duration {
	if i == 0 {
		return 0
	}
	span := int64(balanceGapMax - balanceGapMin)
	return balanceGapMin + time.Duration(rand.Int64N(span+1))
}
