// challenge_shop.go 兑换商店（2026-winter 坚果商店）。
//
// 接口（community/v1）：
//   - GET  /shop/public_items           公开商品表（无需登录）
//   - GET  /shop/items?activity=...     带鉴权商品表（含 item_status：available / insufficient_nuts /
//     limit_reached / sold_out / login_required / ended）
//   - POST /activities/{code}/shop/exchanges  兑换 {item_code, request_id}
//     → {activity_code, item_code, reward_order_id, delivery_status}
//   - GET  /user/latest-shipping-address       最近收货地址（实物）
//   - PUT  /reward-orders/{id}/address         填/改奖励单收货地址
//
// 幂等：request_id 是幂等键（同一 item_code 重试必须复用同一个 request_id），
// 成功兑换扣坚果不可撤销；错误码 biz_code：shop_nut_not_enough / shop_item_limit_reached /
// shop_item_sold_out / shop_item_offline / shop_exchange_ended / shop_redeem_code_pending。
package upstream

import (
	"fmt"
	"net/http"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// ShopItem 商店商品（公开表或带鉴权表解析出来的字段）。
type ShopItem struct {
	ItemCode       string `json:"item_code"`
	Name           string `json:"name"`
	Category       string `json:"category"`
	CategoryLabel  string `json:"category_label"`
	GoodType       string `json:"good_type"` // virtual / physical
	ImageURL       string `json:"image_url"`
	NutPrice       int64  `json:"nut_price"`
	PerUserLimit   int64  `json:"per_user_limit"`
	SortOrder      int64  `json:"sort_order"`
	StockRemaining int64  `json:"stock_remaining"`
	IsFeatured     bool   `json:"is_featured"`
	ItemStatus     string `json:"item_status"` // available / insufficient_nuts / limit_reached / sold_out / login_required / ended
	PointAmount    int64  `json:"point_amount,omitempty"`
}

func parseShopItems(raw any) []ShopItem {
	out := []ShopItem{}
	for _, it := range asSlice(asMap(raw)["items"]) {
		obj := asMap(it)
		if obj == nil {
			continue
		}
		out = append(out, ShopItem{
			ItemCode:       text(obj, "item_code"),
			Name:           text(obj, "name"),
			Category:       text(obj, "category"),
			CategoryLabel:  text(obj, "category_label"),
			GoodType:       text(obj, "good_type"),
			ImageURL:       text(obj, "image_url"),
			NutPrice:       nonNegative(obj["nut_price"]),
			PerUserLimit:   nonNegative(obj["per_user_limit"]),
			SortOrder:      nonNegative(obj["sort_order"]),
			StockRemaining: nonNegative(obj["stock_remaining"]),
			IsFeatured:     boolOf(obj["is_featured"]),
			ItemStatus:     text(obj, "item_status"),
			PointAmount:    nonNegative(obj["point_amount"]),
		})
	}
	return out
}

// ChallengeShopPublicItems 公开商品表（无需登录，GET /shop/public_items）。
func (c *Client) ChallengeShopPublicItems() ([]ShopItem, error) {
	raw, err := c.communityCall(http.MethodGet, "/shop/public_items", nil, nil)
	if err != nil {
		return nil, err
	}
	return parseShopItems(raw), nil
}

// ChallengeShopItems 带鉴权商品表（GET /shop/items?activity=2026-winter），含该号的 item_status。
func (c *Client) ChallengeShopItems(a *auth.Auth) ([]ShopItem, error) {
	raw, err := c.communityCall(http.MethodGet, "/shop/items?activity="+WinterActivityCode, a, nil)
	if err != nil {
		return nil, err
	}
	return parseShopItems(raw), nil
}

// ShopExchange 是一次兑换的结果。
type ShopExchange struct {
	ActivityCode   string `json:"activity_code"`
	ItemCode       string `json:"item_code"`
	RewardOrderID  int64  `json:"reward_order_id"`
	DeliveryStatus int64  `json:"delivery_status"` // 1 待发放 / 2 已发放 / 3 已过期
}

// ChallengeShopExchange 兑换一次（POST /activities/2026-winter/shop/exchanges {item_code, request_id}）。
// requestID 是幂等键；重试必须复用同一个 requestID。
func (c *Client) ChallengeShopExchange(a *auth.Auth, itemCode, requestID string) (ShopExchange, error) {
	raw, err := c.communityCall(http.MethodPost, "/activities/"+WinterActivityCode+"/shop/exchanges", a,
		map[string]any{"item_code": itemCode, "request_id": requestID})
	if err != nil {
		return ShopExchange{}, err
	}
	data := asMap(raw)
	return ShopExchange{
		ActivityCode:   text(data, "activity_code"),
		ItemCode:       text(data, "item_code"),
		RewardOrderID:  nonNegative(data["reward_order_id"]),
		DeliveryStatus: nonNegative(data["delivery_status"]),
	}, nil
}

// ChallengeLatestShippingAddress 最近收货地址（GET /user/latest-shipping-address）。
func (c *Client) ChallengeLatestShippingAddress(a *auth.Auth) (map[string]any, error) {
	raw, err := c.communityCall(http.MethodGet, "/user/latest-shipping-address", a, nil)
	if err != nil {
		return nil, err
	}
	return asMap(raw), nil
}

// ChallengeUpdateRewardAddress 填/改奖励单收货地址（PUT /reward-orders/{id}/address）。
// body 结构由上游定义（收货人/电话/地区/详细地址），这里原样透传。
func (c *Client) ChallengeUpdateRewardAddress(a *auth.Auth, orderID int64, body map[string]any) error {
	_, err := c.communityCall(http.MethodPut, fmt.Sprintf("/reward-orders/%d/address", orderID), a, body)
	return err
}
