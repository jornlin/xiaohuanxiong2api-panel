package main

import (
	"encoding/json"
	"testing"
	"time"
)

// TestBalancePaceDefaults：老配置文件里没有 schedule.balance_refresh 段时，
// 读进来必须是「串行 + 1~2 秒」——也就是迁移前写死的行为。否则升级即变行为：
// 零值并发会被当成不限并发、零值间隔会被当成不等待，全池瞬间连打=风控。
func TestBalancePaceDefaults(t *testing.T) {
	base := Default()
	legacy := []byte(`{"schedule":{"balance_refresh_enabled":true,"balance_refresh_minutes":240}}`)
	c, err := ParseBody(base, legacy)
	if err != nil {
		t.Fatalf("解析老配置失败: %v", err)
	}
	b := c.Schedule.BalanceRefresh
	if b.Concurrency != 1 || b.GapMinSeconds != 1 || b.GapMaxSeconds != 2 {
		t.Fatalf("缺省节奏不对: %+v", b)
	}
	if c.BalanceRefreshInt != 4*time.Hour {
		t.Errorf("4 小时周期没生效: %v", c.BalanceRefreshInt)
	}
	if got := paceOf(c); got.Concurrency != 1 || got.GapMin != time.Second || got.GapMax != 2*time.Second {
		t.Errorf("paceOf 换算不对: %+v", got)
	}
}

// TestBalancePaceRoundTrip：面板提交的新字段要原样落到内存/JSON（面板 CFG_MAP 指向
// schedule.balance_refresh.*，键名写错就会静默保存不上）。
func TestBalancePaceRoundTrip(t *testing.T) {
	raw := []byte(`{"schedule":{"balance_refresh":{"concurrency":3,"gap_min_seconds":2.5,"gap_max_seconds":4}}}`)
	c, err := ParseBody(Default(), raw)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	b := c.Schedule.BalanceRefresh
	if b.Concurrency != 3 || b.GapMinSeconds != 2.5 || b.GapMaxSeconds != 4 {
		t.Fatalf("字段没读进来: %+v", b)
	}
	// 再序列化一次，键名必须还是面板读的那几个。
	out, _ := json.Marshal(c)
	var back struct {
		Schedule struct {
			BalanceRefresh map[string]any `json:"balance_refresh"`
		} `json:"schedule"`
	}
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"concurrency", "gap_min_seconds", "gap_max_seconds"} {
		if _, ok := back.Schedule.BalanceRefresh[k]; !ok {
			t.Errorf("序列化后缺少键 %s", k)
		}
	}
	if got := paceOf(c); got.GapMin != 2500*time.Millisecond {
		t.Errorf("小数秒换算丢了: %v", got.GapMin)
	}
}

// TestBalancePaceRejects：明显会招风控/让语义说不通的取值必须直接报错，
// 而不是悄悄兜底——用户改错了要知道。
func TestBalancePaceRejects(t *testing.T) {
	cases := map[string]string{
		"并发过大":   `{"schedule":{"balance_refresh":{"concurrency":50}}}`,
		"间隔上下颠倒": `{"schedule":{"balance_refresh":{"gap_min_seconds":5,"gap_max_seconds":1}}}`,
		"间隔过大":   `{"schedule":{"balance_refresh":{"gap_max_seconds":9999}}}`,
	}
	for name, body := range cases {
		if _, err := ParseBody(Default(), []byte(body)); err == nil {
			t.Errorf("%s：应当报错", name)
		}
	}
}
