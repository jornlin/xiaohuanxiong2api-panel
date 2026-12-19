package upstream

import "testing"

func TestDailyPointClaimOf(t *testing.T) {
	data := map[string]any{
		"daily_point_claim": map[string]any{
			"enabled": true, "status": "claimable", "points": float64(300),
			"business_date_timestamp": float64(1797004800000),
		},
	}
	got := DailyPointClaimOf(data)
	if !got.Claimable() || got.Points != 300 || got.BusinessDateTimestamp != 1797004800000 {
		t.Fatalf("解析错误: %+v", got)
	}
	if DailyPointClaimOf(map[string]any{}).Claimable() {
		t.Fatalf("缺字段不应判为可领")
	}
}
