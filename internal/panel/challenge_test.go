package panel

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

// newChallengePanel 组装一个指向假社区接口 + 假上游的面板（单账号 uid=u-1）。
func newChallengePanel(t *testing.T) (*Panel, *upstream.Client) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/web/community/v1/activities/2026-winter":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"activity_code":"2026-winter","name":"21天打卡挑战","stage":"in_progress","start_time":"2026-12-14T00:00:00+08:00","end_time":"2027-02-28T23:59:59+08:00","can_submit":true}}`)
		case "/api/web/community/v1/winter/consent":
			if r.Method == http.MethodPost {
				_, _ = io.WriteString(w, `{"biz_code":"success","data":{"accepted":true}}`)
				return
			}
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"accepted":false}}`)
		case "/api/web/community/v1/activities/2026-winter/checkin/calendar":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"activity_status":"active","cycles":[{"cycle_index":1,"cycle_start":"2026-12-14","cycle_end":"2026-12-20","consecutive_days":1,"makeup_used":0,"makeup_limit":2,"days":[{"date":"`+bjToday()+`","status":"checked_auto"}]}]}}`)
		case "/api/web/community/v1/activities/2026-winter/me/assets":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"activity_code":"2026-winter","draw_count":1,"nut_balance":68,"remaining_checkin_count":0,"total_checkin_days":1,"current_cycle_consecutive_days":1,"remaining_makeup_quota":0,"total_activated_invitations":0}}`)
		case "/api/web/community/v1/winter/checkin/rewards":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":[{"id":34,"days":3,"prize_name":"10 元会员优惠券","prize_type":"virtual","available":false,"claimed":false,"sold_out":false},{"id":35,"days":7,"prize_name":"坚果 ×40","prize_type":"nut","available":true,"claimed":false,"sold_out":false}]}`)
		case "/api/web/community/v1/winter/checkin/rewards/public":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":[{"id":34,"days":3,"prize_name":"10 元会员优惠券","prize_type":"virtual","available":false,"claimed":false,"sold_out":false}]}`)
		case "/api/web/community/v1/winter/checkin/rewards/35/claim":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"reward_order_id":99001}}`)
		case "/api/web/community/v1/activities/2026-winter/lottery/draw":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"activity_code":"2026-winter","request_id":"r","sector_code":"nut_68","prize_code":"lottery_nut_68","prize_name":"坚果 ×68","prize_type":"nut","draw_count":0,"nut_balance":136,"reward_order_id":573405,"delivery_status":2}}`)
		case "/api/web/community/v1/activities/2026-winter/me/lottery-records":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"paging":{"offset":0,"limit":20,"total":1},"items":[{"prize_name":"坚果 ×68","created_at":"2026-12-16T11:52:11.000000+08:00"}]}}`)
		case "/api/web/community/v1/activities/2026-winter/me/reward-orders":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"paging":{"offset":0,"limit":20,"total":1},"items":[{"id":573404,"prize_name":"坚果 ×68","prize_type":"nut","source_type":"lottery","delivery_status":2,"obtained_at":"2026-12-16T11:52:11.003000+08:00","created_at":"2026-12-16T11:52:11.003000+08:00"}]}}`)
		case "/api/web/community/v1/activities/2026-winter/me/nut-flows":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"paging":{"offset":0,"limit":20,"total":1},"items":[{"change_amount":68,"prize_name":"坚果 ×68"}]}}`)
		case "/api/web/community/v1/activities/2026-winter/invitations/aggregation":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"activity_code":"2026-winter","invite_code":"ABC123","my_stats":{"total_activated":0,"total_invited":0}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	up.SetAPIHosts(srv.URL, srv.URL)
	up.SetCommunityBase(srv.URL + "/api/web/community/v1")

	p := pool.New("")
	p.Add(&auth.Auth{Data: auth.Data{
		AccessToken: "ch-token", RefreshToken: "ch-refresh",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		DeviceID:  "m-1", UID: "u-1", Nickname: "测试号",
	}})
	pn := New(Config{Pool: p, Upstream: up, AuthDir: t.TempDir(), Version: "test"})
	return pn, up
}

func TestChallengeCoolingAccountIncluded(t *testing.T) {
	pn, _ := newChallengePanel(t)
	pn.cfg.Pool.CooldownRisk("u-1")
	st, _ := pn.cfg.Pool.Status("u-1")
	if !st.Cooling || st.Reason != "risk_lock" {
		t.Fatalf("setup cooling = %+v", st)
	}
	code, body := call(t, pn, http.MethodGet, "/panel/api/challenge?force=1", "")
	if code != http.StatusOK {
		t.Fatalf("overview status = %d body=%v", code, body)
	}
	accounts := body["accounts"].([]any)
	if len(accounts) != 1 {
		t.Fatalf("accounts = %d", len(accounts))
	}
	row := accounts[0].(map[string]any)
	if row["error"] != nil && row["error"] != "" {
		t.Fatalf("冷却账号不应被排除出打卡概览: %v", row)
	}
	if row["today_status"] != "checked" {
		t.Errorf("today_status = %v", row["today_status"])
	}
	// 批量打卡候选不应因 risk_lock 冷却跳过该号（这里今日已打卡故 Total=0 也正常；
	// 关键是 Skipped 不把它当冷却排除，直接用任务候选逻辑验证）。
	job := pn.ChallengeTaskStart("checkin")
	if job.Total != 0 || job.Skipped < 1 {
		t.Fatalf("job = %+v", job)
	}
}

func TestChallengeOverview(t *testing.T) {
	pn, _ := newChallengePanel(t)
	code, body := call(t, pn, http.MethodGet, "/panel/api/challenge", "")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%v", code, body)
	}
	accounts := body["accounts"].([]any)
	if len(accounts) != 1 {
		t.Fatalf("accounts = %d", len(accounts))
	}
	row := accounts[0].(map[string]any)
	if row["today_status"] != "checked" {
		t.Errorf("today_status = %v", row["today_status"])
	}
	if row["rewards_available"].(float64) != 1 {
		t.Errorf("rewards_available = %v", row["rewards_available"])
	}
	if row["invite_code"] != "ABC123" {
		t.Errorf("invite_code = %v", row["invite_code"])
	}
	summary := body["summary"].(map[string]any)
	if summary["checked_today"].(float64) != 1 {
		t.Errorf("summary = %v", summary)
	}
	pub, _ := body["public_rewards"].([]any)
	if len(pub) != 1 {
		t.Errorf("public_rewards = %v", body["public_rewards"])
	}
}

func TestChallengeAccountDetail(t *testing.T) {
	pn, _ := newChallengePanel(t)
	code, body := call(t, pn, http.MethodGet, "/panel/api/accounts/u-1/challenge", "")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%v", code, body)
	}
	if body["today_status"] != "checked" || body["consent"] != false {
		t.Errorf("detail = %v", body)
	}
	if len(body["lottery_records"].([]any)) != 1 || len(body["reward_orders"].([]any)) != 1 {
		t.Errorf("records = %v", body)
	}
	if body["invitations"].(map[string]any)["invite_code"] != "ABC123" {
		t.Errorf("invitations = %v", body["invitations"])
	}
}

func TestChallengeConsentDrawClaim(t *testing.T) {
	pn, _ := newChallengePanel(t)
	// 同意规则
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/challenge/consent", "{}")
	if code != http.StatusOK || body["accepted"] != true {
		t.Fatalf("consent: %d %v", code, body)
	}
	// 抽奖
	code, body = call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/challenge/draw", "{}")
	if code != http.StatusOK {
		t.Fatalf("draw: %d %v", code, body)
	}
	draw := body["draw"].(map[string]any)
	if draw["prize_name"] != "坚果 ×68" {
		t.Errorf("draw = %v", draw)
	}
	// 领阶段奖励
	code, body = call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/challenge/claim-rewards", "{}")
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("claim: %d %v", code, body)
	}
	claimed := body["claimed"].([]any)
	if len(claimed) != 1 || claimed[0].(map[string]any)["days"].(float64) != 7 {
		t.Errorf("claimed = %v", claimed)
	}
}

func TestChallengeRecords(t *testing.T) {
	pn, _ := newChallengePanel(t)
	code, body := call(t, pn, http.MethodGet, "/panel/api/accounts/u-1/challenge/records", "")
	if code != http.StatusOK {
		t.Fatalf("records: %d %v", code, body)
	}
	if len(body["lottery_records"].([]any)) != 1 || len(body["nut_flows"].([]any)) != 1 {
		t.Errorf("records = %v", body)
	}
}

func TestChallengeCheckinEndpoint(t *testing.T) {
	pn, _ := newChallengePanel(t)
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/challenge/checkin", "{}")
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("checkin: %d %v", code, body)
	}
	res, _ := body["result"].(map[string]any)
	if res["status"] != "already_checked" {
		t.Errorf("result = %v", res)
	}
}

func TestChallengeTaskStartStatusStop(t *testing.T) {
	pn, _ := newChallengePanel(t)
	code, body := call(t, pn, http.MethodPost, "/panel/api/challenge/task/start", `{"action":"checkin"}`)
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("start: %d %v", code, body)
	}
	job, _ := body["job"].(map[string]any)
	if job["action"] != "checkin" {
		t.Errorf("job.action = %v", job["action"])
	}
	code, body = call(t, pn, http.MethodGet, "/panel/api/challenge/task/status", "")
	if code != http.StatusOK {
		t.Fatalf("status: %d", code)
	}
	code, body = call(t, pn, http.MethodPost, "/panel/api/challenge/task/stop", "{}")
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("stop: %d %v", code, body)
	}
	// 非法 action
	code, _ = call(t, pn, http.MethodPost, "/panel/api/challenge/task/start", `{"action":"nope"}`)
	if code != http.StatusBadRequest {
		t.Errorf("非法 action 应 400，实际 %d", code)
	}
}

func TestChalRetryQueue(t *testing.T) {
	// 1) 流水线失败账号记录 → 下次批量打卡只重试失败账号
	pn, _ := newChallengePanel(t)
	pn.chalTask.failed = map[string]chalFail{
		"u-1": {At: time.Now(), RateLimited: false},
		"u-2": {At: time.Now().Add(-4 * time.Hour), RateLimited: true}, // 冷却已过
		"u-3": {At: time.Now(), RateLimited: true},                     // 冷却中，不应重试
	}
	if got := pn.chalTask.retryCountLocked(); got != 2 {
		t.Errorf("retryCountLocked = %d, want 2", got)
	}
	if !isRateLimited("打卡失败：网关限流 HTTP 429 200109") || isRateLimited("小浣熊打卡生成失败（HTTP 503）") {
		t.Errorf("isRateLimited mismatch")
	}
	// 空队列 → 0
	pn.chalTask.failed = map[string]chalFail{}
	if pn.chalTask.retryCountLocked() != 0 {
		t.Errorf("retryCountLocked after clear = %d", pn.chalTask.retryCountLocked())
	}
}

func TestChalRetrySelectsOnlyFailedForCheckin(t *testing.T) {
	pn, _ := newChallengePanel(t)
	pn.chalTask.failed = map[string]chalFail{"u-1": {At: time.Now()}}
	// 单号 u-1 今日已打卡 → 重试模式也会跳过（概览快照 checked），Total 应为 0
	job := pn.ChallengeTaskStart("checkin")
	if job.PrevFailed != 1 {
		t.Errorf("PrevFailed = %d, want 1", job.PrevFailed)
	}
	if job.RetryMode != true {
		t.Errorf("RetryMode = false, want true（auto 模式下存在可重试队列应进入重试模式）")
	}
	if job.Total != 0 {
		t.Errorf("Total = %d, want 0 (已打卡跳过)", job.Total)
	}
}

// TestChalAllModeIgnoresRetryQueue：显式 all 模式必须全量扫描，即使存在失败队列。
func TestChalAllModeIgnoresRetryQueue(t *testing.T) {
	pn, _ := newChallengePanel(t)
	pn.chalTask.failed = map[string]chalFail{"u-1": {At: time.Now()}}
	job := pn.ChallengeTaskStartMode("checkin", "all")
	if job.RetryMode {
		t.Errorf("RetryMode = true，all 模式不应进入重试模式")
	}
	if job.Total != 0 {
		// u-1 今日已打卡 → 全量扫描也跳过，Total=0；关键在 RetryMode=false。
		t.Errorf("Total = %d, want 0 (已打卡跳过)", job.Total)
	}
}

// TestChalRetryModeEmptyQueue：retry 模式下队列为空（无可自动重试的号）→ 不跑任何号。
func TestChalRetryModeEmptyQueue(t *testing.T) {
	pn, _ := newChallengePanel(t)
	// 只有冷却中的风控号 → 无可自动重试
	pn.chalTask.failed = map[string]chalFail{"u-1": {At: time.Now(), RateLimited: true}}
	job := pn.ChallengeTaskStartMode("checkin", "retry")
	if job.RetryMode != true {
		t.Errorf("RetryMode = false, want true")
	}
	if job.Total != 0 {
		t.Errorf("Total = %d, want 0（队列无可自动重试的号）", job.Total)
	}
}

// TestChalStubbornExcludedFromAutoRetry：连续失败达阈值的号不再自动重试（锁死修复的核心）。
func TestChalStubbornExcludedFromAutoRetry(t *testing.T) {
	pn, _ := newChallengePanel(t)
	pn.chalTask.failed = map[string]chalFail{
		"u-1": {At: time.Now(), Streak: chalMaxAutoRetry, LastErr: "打卡未成功"},
	}
	if got := pn.chalTask.retryCountLocked(); got != 0 {
		t.Errorf("retryCountLocked = %d, want 0（顽固号不参与自动重试）", got)
	}
	job := pn.ChallengeTaskStart("checkin") // auto：无可重试 → 回落全量
	if job.RetryMode {
		t.Errorf("RetryMode = true，顽固号应排除后回落全量")
	}
	if job.RetryStubborn != 1 {
		t.Errorf("RetryStubborn = %d, want 1（快照应带出顽固号数）", job.RetryStubborn)
	}
	if len(job.Stubborn) != 1 || job.Stubborn[0].UID != "u-1" {
		t.Errorf("Stubborn = %+v, want 1 条 u-1", job.Stubborn)
	}
}

// TestChalRetryCooldownFallsBackToFullScan 冷却中的风控号不算可重试队列：
// 队列只剩冷却号时必须回落到全量扫描未打卡（否则下次批量打卡永远只跑这几个号）。

// TestRunChallengeOneIneligibleSkips 打卡返回 ineligible（turn 级状态，不是账号资格问题）
// 应算「跳过」而不是「失败」——否则进重试队列被当风控号处理。
func TestRunChallengeOneIneligibleSkips(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/web/office/v3/activity_cases":
			_, _ = io.WriteString(w, `{"biz_code":"OK","code":0,"data":{"cases":[{"date":"`+bjToday()+`","example_id":"ex-1","name":"今日任务","prompt":"prompt","available":true}]}}`)
		case "/api/web/office/v3/activity_cases/local_turns":
			_, _ = io.WriteString(w, `{"biz_code":"OK","code":0,"data":{}}`)
		case "/api/web/office/v3/activity_cases/local_turns/status":
			_, _ = io.WriteString(w, `{"biz_code":"OK","code":0,"data":{"checkin":{"status":"ineligible"}}}`)
		case "/api/web/llm/v2/chat/completions":
			_, _ = io.WriteString(w, `{"id":"resp_1","choices":[{"message":{"content":"ok"}}]}`)
		case "/api/web/community/v1/winter/consent":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"accepted":true}}`)
		case "/api/web/community/v1/activities/2026-winter/checkin/calendar":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"activity_status":"active","cycles":[{"cycle_index":1,"days":[{"date":"`+bjToday()+`","status":"today"}]}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL)
	up.SetAPIHosts(srv.URL, srv.URL)
	up.SetCommunityBase(srv.URL + "/api/web/community/v1")
	p := pool.New("")
	p.Add(&auth.Auth{Data: auth.Data{
		AccessToken: "t", RefreshToken: "r",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		DeviceID:  "d-1", UID: "u-1", Nickname: "测试号",
	}})
	pn := New(Config{Pool: p, Upstream: up, AuthDir: t.TempDir(), Version: "test"})
	okN, skipN, failedN, msg := pn.runChallengeOne("checkin", "u-1")
	if okN != 0 || skipN != 1 || failedN != 0 {
		t.Errorf("runChallengeOne ineligible = (%d,%d,%d) %q, want (0,1,0)", okN, skipN, failedN, msg)
	}
}

func TestChalRetryCooldownFallsBackToFullScan(t *testing.T) {
	pn, _ := newChallengePanel(t)
	pn.chalTask.failed = map[string]chalFail{
		"u-1": {At: time.Now(), RateLimited: true}, // 风控冷却中
	}
	job := pn.ChallengeTaskStart("checkin")
	if job.PrevFailed != 0 {
		t.Errorf("PrevFailed = %d, want 0（冷却号不算可重试，应全量扫描）", job.PrevFailed)
	}
	// u-1 今日已打卡 → 全量扫描也应跳过它（Total=0，Skipped>=1）。
	if job.Total != 0 {
		t.Errorf("Total = %d, want 0（已打卡跳过）", job.Total)
	}
}

// TestChalClaimNoRewardsSkipped：无可领阶段奖励的号在批量领奖里跳过（ineligible 不算失败）。
func TestChalClaimNoRewardsSkipped(t *testing.T) {
	pn, _ := newChallengePanel(t)
	// u-1 的阶段奖励接口返回 34 不可领、35 可领 → 应算 1 个成功档位。
	okN, skipN, failedN, msg := pn.runChallengeClaim(pn.cfg.Pool.AuthByUID("u-1"))
	if okN != 1 || skipN != 0 || failedN != 0 {
		t.Errorf("runChallengeClaim = (%d,%d,%d) %q, want (1,0,0)", okN, skipN, failedN, msg)
	}
}
