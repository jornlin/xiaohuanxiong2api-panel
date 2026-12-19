// dailyclaim.go 每日积分领取状态（2026-12-09 起上游改为手动领取）。
//
// 每日 300 分需用户在官网手动领取（要过阿里云无痕验证，服务端无法自动化；面���只提供
// 「官网领积分 ↗」入口）。本文件只保留「查询领取状态」：GET {origin}/api/web/office/v3/
// setting_info → data.daily_point_claim = {enabled, status:"claimable"|"claimed", points,
// business_date_timestamp}，面板行上的「积分已领 / 可领积分」标签即来自它。
package upstream

// DailyPointClaim 是 setting_info.daily_point_claim 的解析结果。
type DailyPointClaim struct {
	Enabled               bool   `json:"enabled"`
	Status                string `json:"status"` // claimable | claimed | ...（上游原文）
	Points                int64  `json:"points"` // 今日可领/已领面额
	BusinessDateTimestamp int64  `json:"business_date_timestamp"`
}

// Claimable 今日是否还能领取。
func (d DailyPointClaim) Claimable() bool { return d.Enabled && d.Status == "claimable" }

// DailyPointClaimOf 从 setting_info 的 data 里解析 daily_point_claim（缺字段返回零值）。
func DailyPointClaimOf(data map[string]any) DailyPointClaim {
	raw, _ := data["daily_point_claim"].(map[string]any)
	if raw == nil {
		return DailyPointClaim{}
	}
	out := DailyPointClaim{
		Enabled: raw["enabled"] == true,
		Status:  text(raw, "status"),
		Points:  mustInt(raw["points"]),
	}
	if n, ok := asInt64(raw["business_date_timestamp"]); ok {
		out.BusinessDateTimestamp = n
	}
	return out
}
