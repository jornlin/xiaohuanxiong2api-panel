package panel

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/scheduler"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// balTestPanel 三个账号 + 一个可由测试控制响应的假上游。
// handler 返回非 nil 就由它回包（用来制造失败），否则回一个正常余额。
func balTestPanel(t *testing.T, n int, handler func(w http.ResponseWriter, r *http.Request) bool) (*Panel, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var inflight, maxInflight atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inflight.Add(1)
		defer inflight.Add(-1)
		for {
			m := maxInflight.Load()
			if cur <= m || maxInflight.CompareAndSwap(m, cur) {
				break
			}
		}
		if handler != nil && handler(w, r) {
			return
		}
		switch r.URL.Path {
		case "/balance":
			_, _ = w.Write([]byte(`{"code":0,"data":{"available_points":120,"daily_points":0,
				"monthly_points":50,"reward_points":10,"topup_points":30}}`))
		case "/bills", "/v2/bills":
			_, _ = w.Write([]byte(`{"code":0,"data":{"items":[]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	up.SetAPIHosts(srv.URL, srv.URL)

	p := pool.New("")
	for i := 0; i < n; i++ {
		p.Add(&auth.Auth{Data: auth.Data{
			AccessToken: "dt-" + strconv.Itoa(i), RefreshToken: "drt-" + strconv.Itoa(i),
			ExpiresAt: time.Now().Add(48 * time.Hour).UnixMilli(),
			UID:       "u-" + strconv.Itoa(i), Nickname: "号" + strconv.Itoa(i),
		}})
	}
	pn := New(Config{Pool: p, Upstream: up, AuthDir: t.TempDir(), Version: "test"})
	return pn, &inflight, &maxInflight
}

// waitJob 等到任务停下（或超时），返回最终快照。
func waitJob(t *testing.T, pn *Panel, limit time.Duration) balanceJob {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if j := pn.BalanceStatus(false); !j.Running {
			return j
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("任务 %v 内没结束", limit)
	return balanceJob{}
}

// TestBalanceSerialNoOverlap：串行刷新的核心承诺——上游任何时刻最多只有 1 个在途请求。
// 并发（老 batchAll 的实现）会让余额接口按频率回 403，这正是要修的问题。
func TestBalanceSerialNoOverlap(t *testing.T) {
	pn, _, maxInflight := balTestPanel(t, 3, nil)
	pn.BalanceStart()
	j := waitJob(t, pn, 20*time.Second)
	if j.Done != 3 || j.OK != 3 || j.Failed != 0 {
		t.Fatalf("结果不对：%+v", j)
	}
	if got := maxInflight.Load(); got > 1 {
		t.Errorf("出现了并发请求：最大在途 %d", got)
	}
}

// TestBalanceStartIdempotent：任务在跑时再点一次，不能另起一条队列。
// 否则两条循环同时打上游 = 请求频率翻倍，比并发还糟（两条队列各自都「串行」）。
func TestBalanceStartIdempotent(t *testing.T) {
	pn, _, maxInflight := balTestPanel(t, 3, nil)
	first := pn.BalanceStart()
	second := pn.BalanceStart()
	if second.StartedAt != first.StartedAt {
		t.Error("第二次 Start 起了新任务：应当返回当前快照")
	}
	if !second.Running {
		t.Error("第二次 Start 应报告 running=true")
	}
	j := waitJob(t, pn, 20*time.Second)
	if j.Done != 3 {
		t.Errorf("Done=%d，两条队列叠起来会刷出 6", j.Done)
	}
	if got := maxInflight.Load(); got > 1 {
		t.Errorf("出现并发请求：最大在途 %d", got)
	}
}

// TestBalanceAbortsOnStreak：连续失败到阈值就提前停（不再继续打上游）。
// 阈值的意义是「已经触发风控了，继续打只会把窗口撑长」。
func TestBalanceAbortsOnStreak(t *testing.T) {
	// 账号数 > 阈值才可能触发；7 个号全失败 → 第 8 个不会开始。
	pn, _, _ := balTestPanel(t, balanceAbortStreak+3, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/balance" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":500,"msg":"boom"}`))
			return true
		}
		return false
	})
	pn.BalanceStart()
	j := waitJob(t, pn, 30*time.Second)
	if j.Aborted == "" {
		t.Fatalf("连续 %d 个失败后应中止，实际：%+v", balanceAbortStreak, j)
	}
	if j.Failed < balanceAbortStreak {
		t.Errorf("中止前应已记满失败数：%+v", j)
	}
	if j.Done >= j.Total {
		t.Errorf("中止后不该再继续刷完：Done=%d Total=%d", j.Done, j.Total)
	}
}

// TestBalanceStop：中止后当前号跑完就停，任务回到空闲，并留下已完成的部分结果。
func TestBalanceStop(t *testing.T) {
	pn, _, _ := balTestPanel(t, 6, nil)
	pn.BalanceStart()
	// 等第一个号结束再停，确保至少完成 1 个。
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && pn.BalanceStatus(false).Done == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	pn.BalanceStop()
	j := waitJob(t, pn, 15*time.Second)
	if j.Done >= j.Total {
		t.Errorf("中止后不应刷完全部：%+v", j)
	}
	if j.OK == 0 {
		t.Errorf("中止不应丢掉已完成的结果：%+v", j)
	}
}

// TestBalanceRestartResetsSnapshot：第二轮必须从头计数，不能把上一轮的 OK/Failed 带过来。
func TestBalanceRestartResetsSnapshot(t *testing.T) {
	pn, _, _ := balTestPanel(t, 2, nil)
	pn.BalanceStart()
	first := waitJob(t, pn, 20*time.Second)
	if first.OK != 2 {
		t.Fatalf("第一轮：%+v", first)
	}
	pn.BalanceStart()
	second := pn.BalanceStart()
	if second.OK != 0 || second.Done != 0 {
		t.Errorf("第二轮起始快照带上了上一轮的计数：%+v", second)
	}
	waitJob(t, pn, 20*time.Second)
}

// TestBalanceStatusSettleOnlyWhileRunning：settle（轮询补发）只在任务运行中才排定时器，
// 结束后不应留定时器在后台唤醒一个已经死掉的通道。
func TestBalanceStatusSettleOnlyWhileRunning(t *testing.T) {
	pn, _, _ := balTestPanel(t, 1, nil)
	pn.BalanceStart()
	waitJob(t, pn, 20*time.Second)
	pn.BalanceStatus(true) // 空闲时带 settle：不能 panic，也不应留下定时器
	pn.bal.mu.Lock()
	left := pn.bal.settle
	pn.bal.mu.Unlock()
	if left != nil {
		t.Error("空闲任务不应排补发定时器")
	}
}

// TestPaceGapJitter：间隔必须在 [1s, 2s] 内且不是恒定值（固定节拍本身就是特征）。
// 节奏定义在 scheduler.Pace，周期刷新与面板队列共用同一份。
func TestPaceGapJitter(t *testing.T) {
	pace := scheduler.Pace{Concurrency: 1, GapMin: time.Second, GapMax: 2 * time.Second}.Normalize()
	seen := map[time.Duration]bool{}
	for i := 0; i < 200; i++ {
		g := pace.Gap()
		if g < pace.GapMin || g > pace.GapMax {
			t.Fatalf("间隔越界：%v", g)
		}
		seen[g/time.Millisecond] = true
	}
	if len(seen) < 100 {
		t.Errorf("间隔几乎没抖动（只有 %d 种取值）", len(seen))
	}
	// 零值/非法值必须兜底成最保守的形状，而不是「并发 0」「间隔负数」。
	z := scheduler.Pace{}.Normalize()
	if z.Concurrency != 1 || z.GapMin < 0 || z.GapMax < z.GapMin {
		t.Errorf("零值 Pace 没有兜底：%+v", z)
	}
	if fixed := (scheduler.Pace{Concurrency: 1, GapMin: 3 * time.Second, GapMax: 3 * time.Second}).Normalize(); fixed.Gap() != 3*time.Second {
		t.Errorf("上下限相等时应是固定间隔：%v", fixed.Gap())
	}
}

// TestBalancePaceFromConfig：面板队列的节奏必须取自调度器（与周期刷新同源），
// 不是面板自己写死的一对常量。
func TestBalancePaceFromConfig(t *testing.T) {
	// 假上游每次请求睡 200ms：真实接口也要 0.3s 左右，太快的话前一个请求在下一次
	// 发号之前就返回了，并发数根本考不出来（会把「测试环境太快」误判成「并发没生效」）。
	pn, _, maxInflight := balTestPanel(t, 6, func(w http.ResponseWriter, r *http.Request) bool {
		time.Sleep(200 * time.Millisecond)
		return false
	})
	pn.cfg.Scheduler = scheduler.New(scheduler.Config{
		Pool: pn.cfg.Pool, Upstream: pn.cfg.Upstream,
		BalancePace: scheduler.Pace{Concurrency: 3, GapMin: 0, GapMax: 0},
	})
	j := pn.BalanceStart()
	if j.Concurrency != 3 {
		t.Fatalf("快照里的并发数应来自配置：%+v", j)
	}
	waitJob(t, pn, 30*time.Second)
	// 并发 3 时必须真的并行过（否则配置只是显示、没生效）。
	if maxInflight.Load() < 2 {
		t.Errorf("配置并发 3，但观测到的最大在途只有 %d", maxInflight.Load())
	}
}

// TestBalanceHandlerResponseShape：POST /balance 返回 job 快照（前端按它画进度条），
// GET /balance/status 同形状。
func TestBalanceHandlerResponseShape(t *testing.T) {
	pn, _, _ := balTestPanel(t, 1, nil)
	code, body := call(t, pn, http.MethodPost, "/panel/api/balance", "{}")
	if code != http.StatusOK {
		t.Fatalf("POST /balance = %d: %v", code, body)
	}
	job, ok := body["job"].(map[string]any)
	if !ok {
		t.Fatalf("响应里没有 job：%v", body)
	}
	if job["running"] != true || job["total"] == nil {
		t.Errorf("job 形状不对：%v", job)
	}
	waitJob(t, pn, 20*time.Second)
	code, body = call(t, pn, http.MethodGet, "/panel/api/balance/status?settle=1", "")
	if code != http.StatusOK {
		t.Fatalf("GET status = %d", code)
	}
	job, _ = body["job"].(map[string]any)
	if job["running"] != false || job["done"] == nil {
		t.Errorf("结束后 status 形状不对：%v", job)
	}
}

// TestBalanceTagUsesHeaderIndex：进度条要标在「刷新中」的那一行上，标签必须插进
// 「状态」列。曾经按下标 tr.children[3] 取单元格，而账号表首列是隐藏色条、
// 下标整体偏移，标签跑到了「积分」列（2026-12-13 实测）。
func TestBalanceTagUsesHeaderIndex(t *testing.T) {
	html := string(indexHTMLRaw)
	if !strings.Contains(html, `<th data-sort="status">状态</th>`) {
		t.Fatal("账号表头里找不到「状态」列，balStatusCell 依赖这段文字定位")
	}
	// 用 go:embed 进来的同一份 appJS，而不是 os.ReadFile("app.js")：
	// 后者依赖当前工作目录，`go test -c` 产出的二进制换目录跑就必然失败
	// （看起来像测试挂了，其实读的是别处的文件）。
	src := string(appJS)
	if strings.Contains(src, "tr.children[3]") {
		t.Error("balMarkRow 又按固定下标取单元格了")
	}
	if !strings.Contains(src, "balStatusCell(tr)") {
		t.Error("balMarkRow 应通过 balStatusCell 按表头文字定位状态列")
	}
	if !strings.Contains(src, "(th.textContent || '').trim() === '状态'") {
		t.Error("balStatusCell 应按「状态」文字匹配表头")
	}
}

// TestBalanceStopFlipsImmediately：点中止后，快照必须**立刻** running=false，
// 不能等当前号的上游请求返回（余额请求超时上限 120 秒，界面会长时间卡在「正在刷新」）。
func TestBalanceStopFlipsImmediately(t *testing.T) {
	release := make(chan struct{})
	pn, _, _ := balTestPanel(t, 2, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/balance" {
			<-release // 卡住当前号，模拟慢请求
			return false
		}
		return false
	})
	pn.BalanceStart()
	// 等第一个号确实进到请求里。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && pn.BalanceStatus(false).Current == "" {
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	j := pn.BalanceStop()
	if j.Running {
		t.Error("BalanceStop 返回的快照仍为 running=true")
	}
	if again := pn.BalanceStatus(false); again.Running {
		t.Error("停止后立刻查询仍为 running=true：界面会卡在「正在刷新」")
	}
	if time.Since(start) > time.Second {
		t.Errorf("BalanceStop 不应阻塞等上游返回，耗时 %v", time.Since(start))
	}
	close(release) // 放行卡住的请求，让后台收尾
	waitJob(t, pn, 10*time.Second)
}

// TestStartDoesNotBlockOnStuckJob：上一轮被中止后，如果它的某个请求正卡在
// 上游 120 秒超时里，下一轮 BalanceStart 必须**立刻**返回——不能先抢 refreshLock
// 再在持 t.mu 的状态下等锁（那会让 Status/Stop 全部挂住、界面假死）。
func TestStartDoesNotBlockOnStuckJob(t *testing.T) {
	release := make(chan struct{})
	pn, _, _ := balTestPanel(t, 4, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/balance" {
			<-release // 模拟卡住的慢请求
			return false
		}
		return false
	})
	pn.BalanceStart()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && pn.BalanceStatus(false).Current == "" {
		time.Sleep(10 * time.Millisecond)
	}
	pn.BalanceStop() // 用户中止

	done := make(chan balanceJob, 1)
	go func() { done <- pn.BalanceStart() }()
	select {
	case <-done:
		// 期望：立刻返回，不被旧任务的卡住请求阻塞
	case <-time.After(2 * time.Second):
		t.Fatal("BalanceStart 被上一轮卡住的请求阻塞了")
	}

	// 第二轮启动后，状态查询也不能被卡住
	statusDone := make(chan struct{})
	go func() { pn.BalanceStatus(false); close(statusDone) }()
	select {
	case <-statusDone:
	case <-time.After(2 * time.Second):
		t.Fatal("BalanceStatus 被阻塞：前端轮询会挂住")
	}
	close(release)
}

// TestStartReturnsImmediatelyWhenCycleRunning：周期刷新正在跑时点按钮，
// 接口必须**立即返回**（进度条能显示），而真正的等待在后台 goroutine 里——
// 否则 HTTP 请求会挂住几分钟，前端只看到「请求无响应」。
func TestStartReturnsImmediatelyWhenCycleRunning(t *testing.T) {
	held := make(chan struct{})
	pn, _, _ := balTestPanel(t, 3, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/balance" {
			<-held
			return false
		}
		return false
	})
	// balTestPanel 不装配 Scheduler（默认测试不需要），这里补上一个，才能模拟锁占用
	sch := scheduler.New(scheduler.Config{Pool: pn.cfg.Pool, Upstream: pn.cfg.Upstream})
	pn.cfg.Scheduler = sch
	sch.LockBalanceRefresh() // 模拟周期刷新在跑

	done := make(chan balanceJob, 1)
	go func() { done <- pn.BalanceStart() }()
	select {
	case <-done:
		// 期望：接口立即返回，不等周期刷新
	case <-time.After(2 * time.Second):
		t.Fatal("周期刷新在跑时，BalanceStart 接口不应阻塞")
	}
	// 放行周期那轮，让面板任务最终能跑起来
	close(held)
	sch.UnlockBalanceRefresh()
	waitJob(t, pn, 30*time.Second)
}
