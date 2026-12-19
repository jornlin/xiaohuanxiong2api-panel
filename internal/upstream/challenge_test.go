package upstream

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

func newChallengeAuth() *auth.Auth {
	return &auth.Auth{Data: auth.Data{AccessToken: "chal-token-abc", UID: "u-1"}}
}

// TestChallengeCalendar 校验日历路径 + Bearer + 解析。
func TestChallengeCalendar(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/web/community/v1/activities/2026-winter/checkin/calendar" {
			t.Errorf("日历路径错误: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer chal-token-abc" {
			t.Errorf("缺少 Bearer: %q", r.Header.Get("Authorization"))
		}
		_, _ = io.WriteString(w, `{"biz_code":"success","data":{"activity_status":"active","cycles":[{"cycle_index":1,"cycle_start":"2026-12-14","cycle_end":"2026-12-20","consecutive_days":1,"makeup_used":0,"makeup_limit":2,"days":[{"date":"2026-12-16","status":"checked_auto"}]}]}}`)
	}))
	defer srv.Close()

	up := New()
	up.SetCommunityBase(srv.URL + "/api/web/community/v1")
	cal, err := up.ChallengeCalendar(newChallengeAuth())
	if err != nil {
		t.Fatalf("calendar: %v", err)
	}
	if cal.ActivityStatus != "active" || len(cal.Cycles) != 1 || len(cal.Cycles[0].Days) != 1 {
		t.Fatalf("calendar 解析错误: %+v", cal)
	}
	if cal.Cycles[0].Days[0].Status != "checked_auto" || cal.Cycles[0].MakeupLimit != 2 {
		t.Fatalf("calendar 字段错误: %+v", cal.Cycles[0])
	}
}

// TestChallengeRewards 校验阶段奖励是**数组** data（communityCall 必须支持数组）。
func TestChallengeRewards(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/web/community/v1/winter/checkin/rewards" {
			t.Errorf("阶段奖励路径错误: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"biz_code":"success","data":[{"id":34,"days":3,"prize_name":"10 元会员优惠券","prize_type":"virtual","available":false,"claimed":false,"sold_out":false},{"id":35,"days":7,"prize_name":"坚果 ×40","prize_type":"nut","available":true,"claimed":false,"sold_out":false}]}`)
	}))
	defer srv.Close()

	up := New()
	up.SetCommunityBase(srv.URL + "/api/web/community/v1")
	rws, err := up.ChallengeRewards(newChallengeAuth())
	if err != nil {
		t.Fatalf("rewards: %v", err)
	}
	if len(rws) != 2 || rws[0].ID != 34 || rws[0].PrizeName != "10 元会员优惠券" {
		t.Fatalf("rewards 解析错误: %+v", rws)
	}
	if !rws[1].Available || rws[1].Days != 7 {
		t.Fatalf("rewards available 错误: %+v", rws[1])
	}
}

// TestChallengeDraw 校验抽奖 body（request_id）+ 结果解析。
func TestChallengeDraw(t *testing.T) {
	var seen map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/web/community/v1/activities/2026-winter/lottery/draw" {
			t.Errorf("抽奖请求错误: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&seen)
		_, _ = io.WriteString(w, `{"biz_code":"success","data":{"activity_code":"2026-winter","request_id":"req-1","sector_code":"nut_68","prize_code":"lottery_nut_68","prize_name":"坚果 ×68","prize_type":"nut","draw_count":0,"nut_balance":68,"reward_order_id":573404,"delivery_status":2}}`)
	}))
	defer srv.Close()

	up := New()
	up.SetCommunityBase(srv.URL + "/api/web/community/v1")
	got, err := up.ChallengeDraw(newChallengeAuth(), "req-1")
	if err != nil {
		t.Fatalf("draw: %v", err)
	}
	if seen["request_id"] != "req-1" {
		t.Fatalf("抽奖 body 缺 request_id: %v", seen)
	}
	if got.PrizeName != "坚果 ×68" || got.NutBalance != 68 || got.RewardOrderID != 573404 {
		t.Fatalf("draw 解析错误: %+v", got)
	}
}

// TestChallengeBizCodeError 校验 biz_code 非 success（如次数不足）返回业务错误。
func TestChallengeBizCodeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"biz_code":"insufficient_nuts","message":"次数不足","data":null}`)
	}))
	defer srv.Close()

	up := New()
	up.SetCommunityBase(srv.URL + "/api/web/community/v1")
	_, err := up.ChallengeDraw(newChallengeAuth(), "req-2")
	if err == nil {
		t.Fatal("期望业务错误")
	}
	biz, ok := err.(*BusinessError)
	if !ok || biz.Message == "" {
		t.Fatalf("应为 BusinessError: %T %v", err, err)
	}
}

// TestChallengeAcceptRules 校验同意规则 POST body.
func TestChallengeAcceptRules(t *testing.T) {
	var seen map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("同意规则应为 POST: %s", r.Method)
		}
		_ = json.NewDecoder(r.Body).Decode(&seen)
		_, _ = io.WriteString(w, `{"biz_code":"success","data":{"accepted":true}}`)
	}))
	defer srv.Close()

	up := New()
	up.SetCommunityBase(srv.URL + "/api/web/community/v1")
	ok, err := up.ChallengeAcceptRules(newChallengeAuth())
	if err != nil || !ok {
		t.Fatalf("accept: ok=%v err=%v", ok, err)
	}
	if seen["accepted"] != true {
		t.Fatalf("accept body 错误: %v", seen)
	}
}

// TestChallengeCheckinServerSide 校验服务端打卡三步：登记 turn → 带 X-RACCOON 头 chat → 轮询 status。
func TestChallengeCheckinServerSide(t *testing.T) {
	var chatHeaders http.Header
	var chatBody map[string]any
	// 用「今天（东八区）」做 mock 日期：写死 2026-12-16 会在次日就匹配不到今日案例。
	today := time.Now().In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/web/office/v3/activity_cases":
			_, _ = io.WriteString(w, fmt.Sprintf(`{"biz_code":"OK","code":0,"data":{"cases":[{"date":"%s","example_id":"ex-1","name":"今日任务","prompt":"今日任务的完整 prompt","available":true}]}}`, today))
		case "/api/web/office/v3/activity_cases/local_turns":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["activity_code"] != "2026-winter" || body["session_id"] == "" || body["turn_id"] == "" {
				t.Errorf("local_turns body 错误: %v", body)
			}
			_, _ = io.WriteString(w, `{"biz_code":"OK","code":0,"data":{}}`)
		case "/api/web/office/v3/activity_cases/local_turns/status":
			_, _ = io.WriteString(w, `{"biz_code":"OK","code":0,"data":{"checkin":{"status":"first_success","receipt_id":"r-1"}}}`)
		case "/api/web/llm/v2/chat/completions":
			chatHeaders = r.Header.Clone()
			_ = json.NewDecoder(r.Body).Decode(&chatBody)
			_, _ = io.WriteString(w, `{"id":"resp_1","choices":[{"message":{"content":"ok"}}]}`)
		case "/api/web/community/v1/winter/consent":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"accepted":true}}`)
		case "/api/web/community/v1/activities/2026-winter/checkin/calendar":
			_, _ = io.WriteString(w, fmt.Sprintf(`{"biz_code":"success","data":{"activity_status":"active","cycles":[{"cycle_index":1,"days":[{"date":"%s","status":"today"}]}]}}`, today))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	up := New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL)
	up.SetAPIHosts(srv.URL, srv.URL)
	up.SetCommunityBase(srv.URL + "/api/web/community/v1")

	res, err := up.ChallengeCheckin(newChallengeAuth())
	if err != nil {
		t.Fatalf("ChallengeCheckin: %v", err)
	}
	if res.Status != "first_success" || res.ReceiptID != "r-1" {
		t.Fatalf("res = %+v", res)
	}
	if chatHeaders.Get("X-RACCOON-Session-ID") != res.SessionID || chatHeaders.Get("X-RACCOON-Turn-ID") != res.TurnID {
		t.Errorf("chat 关联头错误: sess=%q turn=%q res=%+v",
			chatHeaders.Get("X-RACCOON-Session-ID"), chatHeaders.Get("X-RACCOON-Turn-ID"), res)
	}
	if !strings.Contains(chatBody["messages"].([]any)[0].(map[string]any)["content"].(string), "今日任务的完整 prompt") {
		t.Errorf("chat 未发今日案例 prompt: %v", chatBody)
	}
}
