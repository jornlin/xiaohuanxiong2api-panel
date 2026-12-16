package panel

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestChallengeRewardsOverview(t *testing.T) {
	pn, _ := newChallengePanel(t)
	code, body := call(t, pn, http.MethodGet, "/panel/api/challenge/rewards", "")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%v", code, body)
	}
	if body["ok"] != true {
		t.Fatalf("ok = %v", body["ok"])
	}
	items := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %d", len(items))
	}
	it := items[0].(map[string]any)
	if it["prize_name"] != "坚果 ×68" || it["source"] != "lottery" {
		t.Errorf("item = %v", it)
	}
	if it["nickname"] != "测试号" || it["uid"] != "u-1" {
		t.Errorf("who = %v", it)
	}
	prizes := body["prizes"].([]any)
	if len(prizes) != 1 || prizes[0].(map[string]any)["count"].(float64) != 1 {
		t.Errorf("prizes = %v", prizes)
	}
	sum := body["summary"].(map[string]any)
	if sum["total_count"].(float64) != 1 || sum["lottery_count"].(float64) != 1 {
		t.Errorf("summary = %v", sum)
	}
	if sum["nut_total"].(float64) != 68 {
		t.Errorf("nut_total = %v", sum["nut_total"])
	}
}

func TestChallengeRewardsAggregate(t *testing.T) {
	items := []chalRewardDetail{
		{PrizeName: "坚果 ×68", PrizeType: "nut", Source: "lottery", SourceLabel: "抽奖获得", UID: "u-1", ObtainedAt: "2026-12-16T10:00:00+08:00", RedeemCode: "CODE1"},
		{PrizeName: "坚果 ×68", PrizeType: "nut", Source: "lottery", SourceLabel: "抽奖获得", UID: "u-2", ObtainedAt: "2026-12-16T11:00:00+08:00"},
		{PrizeName: "5 元会员立减券", PrizeType: "virtual", Source: "lottery", SourceLabel: "抽奖获得", UID: "u-1", ObtainedAt: "2026-12-16T12:00:00+08:00", RedeemCode: "C2", RedeemExpireAt: "2027-01-24T23:59:59+08:00"},
		{PrizeName: "坚果 ×40", PrizeType: "nut", Source: "checkin", SourceLabel: "阶段奖励", Days: 7, UID: "u-2", ObtainedAt: "2026-12-15T09:00:00+08:00"},
	}
	prizes := aggregatePrizes(items, map[string]string{"坚果 ×68": "http://img/x.png"})
	if len(prizes) != 3 {
		t.Fatalf("prizes = %d", len(prizes))
	}
	if prizes[0].PrizeName != "坚果 ×68" || prizes[0].Count != 2 || prizes[0].Accounts != 2 || prizes[0].NutTotal != 136 {
		t.Errorf("top prize = %+v", prizes[0])
	}
	if prizes[0].ImageURL != "http://img/x.png" || prizes[0].SampleCode != "CODE1" {
		t.Errorf("top prize meta = %+v", prizes[0])
	}
	// 阶段奖励计入 StageCount
	var stage *chalPrizeAgg
	for i := range prizes {
		if prizes[i].PrizeName == "坚果 ×40" {
			stage = &prizes[i]
		}
	}
	if stage == nil || stage.StageCount != 1 || stage.LotteryCount != 0 {
		t.Errorf("stage prize = %+v", stage)
	}
	sum := aggregateSummary(3, 1, items)
	if sum.Accounts != 2 || sum.TotalCount != 3 || sum.StageCount != 1 || sum.VirtualCount != 1 || sum.RedeemLeft != 1 {
		t.Errorf("summary = %+v", sum)
	}
}

func TestChallengeRewardsInfer(t *testing.T) {
	if got := stageDaysOfPrize("坚果 ×40"); got != 7 {
		t.Errorf("stageDays 40 = %d", got)
	}
	if got := stageDaysOfPrize("小浣熊盲盒"); got != 21 {
		t.Errorf("stageDays 盲盒 = %d", got)
	}
	if got := nutCountOfName("坚果 ×100"); got != 100 {
		t.Errorf("nutCount = %d", got)
	}
	if got := inferPrizeType("5 元会员立减券"); got != "virtual" {
		t.Errorf("infer = %s", got)
	}
	if got := prizeTypeLabel("physical"); got != "实物" {
		t.Errorf("label = %s", got)
	}
}

func TestChalNumJSONNumber(t *testing.T) {
	m := map[string]any{"id": json.Number("590786"), "nut_amount": json.Number("8"), "days": "7"}
	if got := chalNum(m, "id"); got != 590786 {
		t.Errorf("id = %d", got)
	}
	if got := chalNum(m, "nut_amount"); got != 8 {
		t.Errorf("nut = %d", got)
	}
	if got := chalNum(m, "days"); got != 7 {
		t.Errorf("days = %d", got)
	}
}
