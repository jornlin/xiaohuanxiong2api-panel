package upstream

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestChallengeShopPublicItems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/web/community/v1/shop/public_items" {
			t.Errorf("路径错误: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "" {
			t.Errorf("公开商品表不应带 Bearer")
		}
		_, _ = io.WriteString(w, `{"biz_code":"success","data":{"items":[{"item_code":"makeup_card","name":"任务补卡卡 ×1","category":"tool","category_label":"功能道具","good_type":"virtual","image_url":"https://x/a.webp","nut_price":88,"per_user_limit":3,"sort_order":10,"stock_remaining":3000,"is_featured":true,"item_status":"login_required"},{"item_code":"winter_points_500","name":"500 积分","category":"virtual","category_label":"虚拟奖品","good_type":"virtual","nut_price":48,"per_user_limit":2,"sort_order":30,"stock_remaining":19997,"is_featured":true,"item_status":"login_required","point_amount":500}]}}`)
	}))
	defer srv.Close()
	up := New()
	up.SetCommunityBase(srv.URL + "/api/web/community/v1")
	items, err := up.ChallengeShopPublicItems()
	if err != nil {
		t.Fatalf("public_items: %v", err)
	}
	if len(items) != 2 || items[0].ItemCode != "makeup_card" || items[0].NutPrice != 88 || items[0].PerUserLimit != 3 {
		t.Fatalf("first item = %+v", items[0])
	}
	if items[1].PointAmount != 500 {
		t.Errorf("point_amount = %d", items[1].PointAmount)
	}
}

func TestChallengeShopItemsAndExchange(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/web/community/v1/shop/items":
			if r.URL.Query().Get("activity") != "2026-winter" {
				t.Errorf("activity = %q", r.URL.RawQuery)
			}
			if r.Header.Get("Authorization") != "Bearer chal-token-abc" {
				t.Errorf("缺少 Bearer")
			}
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"items":[{"item_code":"winter_coupon_65","name":"会员 6.5 折优惠券","category":"coupon","category_label":"会员优惠券","good_type":"virtual","nut_price":28,"per_user_limit":1,"sort_order":20,"stock_remaining":19987,"is_featured":true,"item_status":"available"}]}}`)
		case "/api/web/community/v1/activities/2026-winter/shop/exchanges":
			if r.Method != http.MethodPost {
				t.Errorf("method = %s", r.Method)
			}
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			_, _ = io.WriteString(w, `{"biz_code":"success","data":{"activity_code":"2026-winter","item_code":"winter_coupon_65","reward_order_id":123456,"delivery_status":2}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	up := New()
	up.SetCommunityBase(srv.URL + "/api/web/community/v1")
	a := newChallengeAuth()
	items, err := up.ChallengeShopItems(a)
	if err != nil || len(items) != 1 || items[0].ItemStatus != "available" {
		t.Fatalf("items = %+v err=%v", items, err)
	}
	res, err := up.ChallengeShopExchange(a, "winter_coupon_65", "rid-1")
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if res.RewardOrderID != 123456 || res.DeliveryStatus != 2 || res.ItemCode != "winter_coupon_65" {
		t.Errorf("res = %+v", res)
	}
	if gotBody == "" || !containsStr(gotBody, "winter_coupon_65") || !containsStr(gotBody, "rid-1") || !containsStr(gotBody, "item_code") {
		t.Errorf("body = %s", gotBody)
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
