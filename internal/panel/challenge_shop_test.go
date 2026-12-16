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

// newShopPanel 假社区接口：shop 公开表 + 带鉴权表 + 兑换 + 资产。
func newShopPanel(t *testing.T, itemStatus string) (*Panel, *int) {
	t.Helper()
	exchanges := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/web/community/v1/shop/public_items":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"items":[{"item_code":"winter_coupon_65","name":"会员 6.5 折优惠券","category":"coupon","category_label":"会员优惠券","good_type":"virtual","nut_price":28,"per_user_limit":1,"sort_order":20,"stock_remaining":19987,"is_featured":true,"item_status":"login_required"}]}}`)
		case "/api/web/community/v1/shop/items":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"items":[{"item_code":"winter_coupon_65","name":"会员 6.5 折优惠券","category":"coupon","category_label":"会员优惠券","good_type":"virtual","nut_price":28,"per_user_limit":1,"sort_order":20,"stock_remaining":19987,"is_featured":true,"item_status":"`+itemStatus+`"}]}}`)
		case "/api/web/community/v1/activities/2026-winter":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"activity_code":"2026-winter","name":"21天打卡挑战","stage":"in_progress"}}`)
		case "/api/web/community/v1/activities/2026-winter/checkin/calendar":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"activity_status":"active","cycles":[]}}`)
		case "/api/web/community/v1/activities/2026-winter/me/assets":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"activity_code":"2026-winter","draw_count":0,"nut_balance":68}}`)
		case "/api/web/community/v1/winter/checkin/rewards":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":[]}`)
		case "/api/web/community/v1/winter/consent":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"accepted":true}}`)
		case "/api/web/community/v1/activities/2026-winter/me/lottery-records":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"paging":{"total":0},"items":[]}}`)
		case "/api/web/community/v1/activities/2026-winter/invitations/aggregation":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"invite_code":"X"}}`)
		case "/api/web/community/v1/activities/2026-winter/shop/exchanges":
			exchanges++
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"activity_code":"2026-winter","item_code":"winter_coupon_65","reward_order_id":9901,"delivery_status":2}}`)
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
		AccessToken: "t", RefreshToken: "r",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		DeviceID:  "d-1", UID: "u-1", Nickname: "测试号",
	}})
	pn := New(Config{Pool: p, Upstream: up, AuthDir: t.TempDir(), Version: "test"})
	return pn, &exchanges
}

func TestShopOverviewAvailable(t *testing.T) {
	pn, _ := newShopPanel(t, "available")
	code, body := call(t, pn, http.MethodGet, "/panel/api/challenge/shop?force=1", "")
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("shop: %d %v", code, body)
	}
	items := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %d", len(items))
	}
	it := items[0].(map[string]any)
	if it["item_code"] != "winter_coupon_65" || it["nut_price"].(float64) != 28 || it["per_user_limit"].(float64) != 1 {
		t.Errorf("item = %v", it)
	}
	if it["available_accounts"].(float64) != 1 {
		t.Errorf("available_accounts = %v", it["available_accounts"])
	}
	rows := it["accounts"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["item_status"] != "available" {
		t.Errorf("accounts = %v", rows)
	}
}

func TestShopExchangeChecksStatus(t *testing.T) {
	// 坚果不足：不调用兑换接口，返回错误原因。
	pn, ex := newShopPanel(t, "insufficient_nuts")
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/challenge/shop/exchange", `{"item_code":"winter_coupon_65"}`)
	if code != http.StatusOK {
		t.Fatalf("exchange: %d %v", code, body)
	}
	if body["ok"] != false {
		t.Errorf("ok = %v, error=%v", body["ok"], body["error"])
	}
	if *ex != 0 {
		t.Errorf("不可兑换时不应掉用兑换接口，exchanges=%d", *ex)
	}
}

func TestShopExchangeOK(t *testing.T) {
	pn, ex := newShopPanel(t, "available")
	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/challenge/shop/exchange", `{"item_code":"winter_coupon_65"}`)
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("exchange: %d %v", code, body)
	}
	if body["exchanged"].(float64) != 1 || *ex != 1 {
		t.Errorf("exchanged=%v calls=%d", body["exchanged"], *ex)
	}
	orders := body["orders"].([]any)
	if len(orders) != 1 || orders[0].(float64) != 9901 {
		t.Errorf("orders = %v", orders)
	}
}

func TestShopBatchTaskSkipsUnavailable(t *testing.T) {
	// item_status=insufficient_nuts：全池预筛 → Total=0、不调用兑换。
	pn, ex := newShopPanel(t, "insufficient_nuts")
	code, body := call(t, pn, http.MethodPost, "/panel/api/challenge/shop/task/start", `{"item_code":"winter_coupon_65"}`)
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("task: %d %v", code, body)
	}
	job := body["job"].(map[string]any)
	if job["total"].(float64) != 0 || job["action"] != "shop:winter_coupon_65" {
		t.Errorf("job = %v", job)
	}
	if *ex != 0 {
		t.Errorf("exchanges = %d, want 0", *ex)
	}
}

// TestShopRedeemCodePendingTreatedAsSuccess 兑换响应 shop_redeem_code_pending（兑换成功、
// 兑换码发放中）应视为成功，而不是失败/跳过。
func TestShopRedeemCodePendingTreatedAsSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/web/community/v1/shop/items":
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"items":[{"item_code":"winter_coupon_65","name":"会员 6.5 折优惠券","nut_price":28,"per_user_limit":1,"item_status":"available"}]}}`)
		case "/api/web/community/v1/activities/2026-winter/shop/exchanges":
			_, _ = io.WriteString(w, `{"biz_code":"shop_redeem_code_pending","message":"兑换码发放中"}`)
		default:
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"items":[]}}`)
		}
	}))
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	up.SetAPIHosts(srv.URL, srv.URL)
	up.SetCommunityBase(srv.URL + "/api/web/community/v1")
	p := pool.New("")
	p.Add(&auth.Auth{Data: auth.Data{
		AccessToken: "t", RefreshToken: "r",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		DeviceID:  "d-1", UID: "u-1",
	}})
	pn := New(Config{Pool: p, Upstream: up, AuthDir: t.TempDir(), Version: "test"})
	_, body := call(t, pn, http.MethodPost, "/panel/api/accounts/u-1/challenge/shop/exchange", `{"item_code":"winter_coupon_65"}`)
	if body["ok"] != true {
		t.Fatalf("ok = %v, want true (兑换码发放中应算成功): %v", body["ok"], body)
	}
	if body["last_message"] != "兑换成功（兑换码发放中）" {
		t.Errorf("last_message = %v", body["last_message"])
	}
}
