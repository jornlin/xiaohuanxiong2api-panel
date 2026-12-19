package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/scheduler"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// newGrantsPanel 组装一个带调度器的面板：新手礼包端点要真走 scheduler（领取逻辑只有一份）。
func newGrantsPanel(t *testing.T) (*Panel, *pool.Pool) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tasks":
			_, _ = io.WriteString(w, `{"code":0,"data":{"invite":{"invite_code":"inv-1",
				"register_reward_points":1500,"remaining_reward_invitees":20},
				"new_user_task_states":[{"key":"register_pack","status":"completed"},
					{"key":"desktop_login","status":"completed"},
					{"key":"mobile_login","status":"unfinished"}],
				"invitee_task_states":[]}}`)
		case "/api/web/desktop/v1/login/points/grant":
			_, _ = io.WriteString(w, `{"code":0,"data":{"granted":false,"popup":null}}`)
		case "/api/web/mobile/v1/login/points/grant":
			_, _ = io.WriteString(w, `{"code":0,"data":{"granted":true,"popup":{"points":3000}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	up := upstream.New()
	up.SetAPIHosts(srv.URL, srv.URL)
	up.SetAgentHosts(srv.URL, srv.URL)

	p := pool.New("")
	p.Add(&auth.Auth{Data: auth.Data{
		AccessToken: "dt-1", RefreshToken: "drt-1",
		ExpiresAt: time.Now().Add(48 * time.Hour).UnixMilli(),
		DeviceID: "m-1", UID: "u-1", Nickname: "测试号",
	}})
	sch := scheduler.New(scheduler.Config{Pool: p, Upstream: up, CheckinEnabled: true, KeepaliveEnabled: true})
	pn := New(Config{
		Pool: p, Upstream: up, Scheduler: sch, AuthDir: t.TempDir(), Version: "test",
		Models: func() []map[string]any { return []map[string]any{} },
	})
	return pn, p
}

// TestPanelGrantsClaim 全池/单号领新手礼包：如实回报每笔的 granted，并带上账号池快照。
// 2026-12-19 起「全池领礼包」POST /panel/api/grants 改为后台进度任务：立即返回 job，
// 逐号结果在任务结束后体现（快照里按号计数：成功/跳过/失败）。
func TestPanelGrantsClaim(t *testing.T) {
	pn, _ := newGrantsPanel(t)

	code, body := call(t, pn, http.MethodPost, "/panel/api/grants", "{}")
	if code != http.StatusOK {
		t.Fatalf("POST /panel/api/grants = %d (%v)", code, body)
	}
	job, _ := body["job"].(map[string]any)
	if job == nil || job["kind"] != batchKindGrants {
		t.Fatalf("期望返回 grants 进度任务快照：%v", body)
	}
	res := waitBatchIdle(t, pn, batchKindGrants)
	// 逐号一行：桌面端 granted=false（已领过）不计失败，移动端 granted=true 计成功；
	// 该号有实际到账 → ok=1（按号计，不按笔）。
	if res.Running {
		t.Fatal("礼包任务没有在超时内结束")
	}
	if res.OK != 1 || res.Failed != 0 {
		t.Fatalf("全池领取计数不对：ok=%d skipped=%d failed=%d（期望 1/0/0）", res.OK, res.Skipped, res.Failed)
	}

	code, body = call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/grants", "{}")
	if code != http.StatusOK {
		t.Fatalf("单号领取 = %d (%v)", code, body)
	}
	grants, _ := body["grants"].([]any)
	if len(grants) != 2 {
		t.Fatalf("单号领取返回 %d 笔，期望 2 笔（手动领取每次都真问上游）: %v", len(grants), body)
	}

	// 未知 uid：404，不是一个空结果。
	if code, _ := call(t, pn, http.MethodPost, "/panel/api/accounts/u-nope/grants", "{}"); code != http.StatusNotFound {
		t.Errorf("未知 uid = %d，期望 404", code)
	}
}

// TestPanelTasksStatus 任务状态只读透传：带上分值表，失败项按号回报 error。
// 2026-12-19 起改为后台进度任务：POST /panel/api/tasks 立即返回 job，逐号行在
// 快照 Results 里（完成后取）。
func TestPanelTasksStatus(t *testing.T) {
	pn, _ := newGrantsPanel(t)

	code, body := call(t, pn, http.MethodGet, "/panel/api/tasks", "")
	if code != http.StatusOK {
		t.Fatalf("GET /panel/api/tasks = %d (%v)", code, body)
	}
	job, _ := body["job"].(map[string]any)
	if job == nil || job["kind"] != batchKindTasks {
		t.Fatalf("期望返回 tasks 进度任务快照：%v", body)
	}
	res := waitBatchIdle(t, pn, batchKindTasks)
	// Results 里是 Go struct（[]any），模拟前端拿到的是 JSON：先序列化再解析。
	rb, _ := json.Marshal(res.Results)
	var results []map[string]any
	if err := json.Unmarshal(rb, &results); err != nil || len(results) != 1 {
		t.Fatalf("results = %s (err=%v)", rb, err)
	}
	row := results[0]
	if row["uid"] != "u-1" {
		t.Errorf("uid = %v", row["uid"])
	}
	tasks, _ := row["new_user_tasks"].([]any)
	if len(tasks) != 3 {
		t.Fatalf("新人任务 %d 项，期望 3 项: %v", len(tasks), tasks)
	}
	last, _ := tasks[2].(map[string]any)
	if last["key"] != "mobile_login" || last["status"] != "unfinished" || last["points"] != float64(3000) {
		t.Errorf("移动端礼包状态应如实透传（含本地分值）: %v", last)
	}
	inv, _ := row["invite"].(map[string]any)
	if inv["code"] != "inv-1" {
		t.Errorf("邀请码没透传: %v", inv)
	}
}
