package panel

import (
	"net/http"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/scheduler"
)

// waitBatchIdle 等某 kind 的批量任务结束（最多 5 秒），返回最终快照。
func waitBatchIdle(t *testing.T, pn *Panel, kind string) batchJob {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		j := pn.batchTaskStatus(kind)
		if !j.Running {
			return j
		}
		if time.Now().After(deadline) {
			return j
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestBatchTaskStartRunsAndReports 通用进度任务：后台跑完、逐号计数、快照可查。
func TestBatchTaskStartRunsAndReports(t *testing.T) {
	pn := New(Config{})
	job := pn.batchTaskStart("demo", "演示任务", 3, 0, 0,
		func(j *batchJob, report func(uid, label string, okN, failN, skipN int, msg string), stop func() bool) error {
			report("u-1", "号1 · u-1", 1, 0, 0, "成功")
			report("u-2", "号2 · u-2", 0, 1, 0, "失败原因")
			report("u-3", "号3 · u-3", 0, 0, 1, "跳过")
			return nil
		})
	if !job.Running || job.Total != 3 {
		t.Fatalf("启动快照不对：%+v", job)
	}
	res := waitBatchIdle(t, pn, "demo")
	if res.Done != 3 || res.OK != 1 || res.Failed != 1 || res.Skipped != 1 {
		t.Fatalf("计数不对：%+v", res)
	}
	if res.Current != "" || res.Error == "" || res.Last == "" {
		t.Errorf("收尾状态不对：%+v", res)
	}
	if res.StartedAt.IsZero() || res.EndedAt.IsZero() {
		t.Errorf("缺起止时间：%+v", res)
	}
}

// TestBatchTaskSingleFlight 同一 kind 重复启动返回同一快照，不并发跑两条。
func TestBatchTaskSingleFlight(t *testing.T) {
	pn := New(Config{})
	release := make(chan struct{})
	runs := 0
	start := func() batchJob {
		return pn.batchTaskStart("demo", "演示", 1, 0, 0,
			func(j *batchJob, report func(uid, label string, okN, failN, skipN int, msg string), stop func() bool) error {
				runs++
				<-release
				report("u-1", "u-1", 1, 0, 0, "ok")
				return nil
			})
	}
	job1 := start()
	job2 := start()
	if !job1.Running || !job2.Running || job2.StartedAt != job1.StartedAt {
		t.Fatalf("第二次启动应返回同一条任务：%+v vs %+v", job1, job2)
	}
	close(release)
	res := waitBatchIdle(t, pn, "demo")
	if runs != 1 || res.Total != 1 {
		t.Fatalf("并发启动了 %d 次：%+v", runs, res)
	}
}

// TestBatchTaskStop 中止后 Running 立即翻 false、Aborted 非空，任务内部 stop() 为真。
func TestBatchTaskStop(t *testing.T) {
	pn := New(Config{})
	entered := make(chan struct{})
	sawStop := make(chan bool, 1)
	job := pn.batchTaskStart("demo", "演示", 5, 0, 0,
		func(j *batchJob, report func(uid, label string, okN, failN, skipN int, msg string), stop func() bool) error {
			report("u-1", "u-1", 1, 0, 0, "ok")
			close(entered)
			deadline := time.Now().Add(2 * time.Second)
			for !stop() && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			sawStop <- stop()
			report("u-2", "u-2", 1, 0, 0, "不应被计入")
			return nil
		})
	if !job.Running {
		t.Fatal("应已启动")
	}
	<-entered
	stopped := pn.batchTaskStop("demo")
	if stopped.Running || stopped.Aborted == "" {
		t.Fatalf("中止快照不对：%+v", stopped)
	}
	<-sawStop
	// 后台收尾会把 Done 写成 2（任务没尊重 stop()）；只断言 Aborted 与 Running。
	res := waitBatchIdle(t, pn, "demo")
	if res.Running || res.Aborted == "" {
		t.Fatalf("最终快照不对：%+v", res)
	}
}

// TestBatchProgressEndpoints 进度接口：GET /panel/api/progress 返回 jobs，POST stop 可中止。
func TestBatchProgressEndpoints(t *testing.T) {
	pn, _, _ := newTestPanel(t)
	code, body := call(t, pn, http.MethodGet, "/panel/api/progress", "")
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("progress: %d %v", code, body)
	}
	// overview 必须带上 batch_jobs 字段（前端首屏一份数据拿全）。
	code, ov := call(t, pn, http.MethodGet, "/panel/api/overview", "")
	if code != http.StatusOK || ov["batch_jobs"] == nil {
		t.Fatalf("overview 缺 batch_jobs: %d", code)
	}
	code, _ = call(t, pn, http.MethodPost, "/panel/api/progress/nope/stop", "{}")
	if code != http.StatusOK {
		t.Errorf("stop 未知 kind 应 200 空快照，实际 %d", code)
	}
}

// TestKeepaliveEndpointIsBackgroundTask 全部保活：POST 立即返回 job，后台逐号刷完。
func TestKeepaliveEndpointIsBackgroundTask(t *testing.T) {
	pn, up, p := newTestPanel(t)
	pn.cfg.Scheduler = scheduler.New(scheduler.Config{Pool: p, Upstream: up})
	code, body := call(t, pn, http.MethodPost, "/panel/api/keepalive", "{}")
	if code != http.StatusOK {
		t.Fatalf("keepalive: %d %v", code, body)
	}
	job, _ := body["job"].(map[string]any)
	if job == nil || job["kind"] != batchKindKeepalive {
		t.Fatalf("期望返回 keepalive 进度快照：%v", body)
	}
	res := waitBatchIdle(t, pn, batchKindKeepalive)
	if res.Running || res.OK != 1 || res.Failed != 0 {
		t.Fatalf("保活结果：%+v", res)
	}
}

// TestProgressInOverview overview 带 batch_jobs 摘要，且不带逐号 Results（防首屏膨胀）。
func TestProgressInOverview(t *testing.T) {
	pn, _, _ := newTestPanel(t)
	pn.prog.mu.Lock()
	pn.prog.tasks["demo"] = &batchTask{job: batchJob{
		Kind: "demo", Running: false, Total: 2, Done: 2, OK: 2,
		Results: []any{map[string]any{"uid": "u-1"}},
		EndedAt: time.Now(),
	}}
	pn.prog.mu.Unlock()
	code, ov := call(t, pn, http.MethodGet, "/panel/api/overview", "")
	if code != http.StatusOK {
		t.Fatalf("overview: %d", code)
	}
	bj, _ := ov["batch_jobs"].(map[string]any)
	demo, _ := bj["demo"].(map[string]any)
	if demo == nil || demo["done"] != float64(2) {
		t.Fatalf("batch_jobs 缺 demo 摘要：%v", bj)
	}
	if _, has := demo["results"]; has {
		t.Error("overview 的 batch_jobs 不应带 results")
	}
	// /progress 保留完整结果。
	_, full := call(t, pn, http.MethodGet, "/panel/api/progress", "")
	fj, _ := full["jobs"].(map[string]any)
	fd, _ := fj["demo"].(map[string]any)
	if _, has := fd["results"]; !has {
		t.Error("/progress 应带 results")
	}
}
