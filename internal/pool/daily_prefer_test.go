package pool

import (
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// ApplyLimits 曾漏拷贝 PreferDaily / DailyTailPoints，导致面板「优先消耗每日/限时积分」
// 开关永远写不进内存（恒 false）。此测试锁死这两个字段必须生效。
func TestApplyLimitsAppliesPreferDaily(t *testing.T) {
	p := New("")
	if p.lim.PreferDaily {
		t.Fatal("基线：DefaultLimits 的 PreferDaily 应为 false")
	}
	p.ApplyLimits(Limits{PreferDaily: true, DailyTailPoints: 10})
	lim := p.Limits()
	if !lim.PreferDaily || lim.DailyTailPoints != 10 {
		t.Fatalf("ApplyLimits 应写入 PreferDaily/DailyTailPoints：PreferDaily=%v DailyTailPoints=%d",
			lim.PreferDaily, lim.DailyTailPoints)
	}
	p.ApplyLimits(Limits{PreferDaily: false, DailyTailPoints: 0})
	if lim = p.Limits(); lim.PreferDaily || lim.DailyTailPoints != 0 {
		t.Fatalf("ApplyLimits 应能关掉 PreferDaily：%+v", lim)
	}
}

// 每日积分优先：daily 越多的号权重应越高；daily 为 0 / 低于尾巴阈值的号不应拿到 daily 加分。
func TestWeightPrefersMoreDaily(t *testing.T) {
	p := New("")
	p.ApplyLimits(Limits{PreferDaily: true, DailyTailPoints: 10})
	p.Add(&auth.Auth{Data: auth.Data{UID: "rich"}})
	p.Add(&auth.Auth{Data: auth.Data{UID: "some"}})
	p.Add(&auth.Auth{Data: auth.Data{UID: "none"}})
	p.Add(&auth.Auth{Data: auth.Data{UID: "tail"}})
	p.SetBalance("rich", Balance{Remain: 8000, Daily: 300, Chargeable: 8000, ChargeableKnown: true}, 0)
	p.SetBalance("some", Balance{Remain: 8000, Daily: 100, Chargeable: 8000, ChargeableKnown: true}, 0)
	p.SetBalance("none", Balance{Remain: 17300, Daily: 0, Chargeable: 17300, ChargeableKnown: true}, 0)
	p.SetBalance("tail", Balance{Remain: 8000, Daily: 5, Chargeable: 8000, ChargeableKnown: true}, 0)

	now := time.Now()
	p.mu.RLock()
	wRich := p.weight(p.byUID["rich"], 17300, 300, now)
	wSome := p.weight(p.byUID["some"], 17300, 300, now)
	wNone := p.weight(p.byUID["none"], 17300, 300, now)
	wTail := p.weight(p.byUID["tail"], 17300, 300, now)
	p.mu.RUnlock()
	t.Logf("rich=%.2f some=%.2f none=%.2f tail=%.2f", wRich, wSome, wNone, wTail)
	if !(wRich > wSome && wSome > wNone) {
		t.Fatalf("daily 越多权重应越高：rich=%.2f some=%.2f none=%.2f", wRich, wSome, wNone)
	}
	// tail 阈值 10：daily=5 低于阈值，不应拿到 daily 加分，只靠 credits 项（8000/17300*10 → 10.62）。
	// none 的 credits 是 17300，所以它权重 16.00 是 credits 项，不是 daily 加分。
	if wTail >= 15 {
		t.Fatalf("daily=5 低于尾巴阈值不应被加 daily 权重：tail=%.2f（期望 ~10.62）", wTail)
	}
	// 关掉开关后 rich 的权重应回落到与 tail 相同的 credits 基线（两者 credits 都是 8000）。
	p.ApplyLimits(Limits{PreferDaily: false})
	p.mu.RLock()
	wRichOff := p.weight(p.byUID["rich"], 17300, 300, now)
	p.mu.RUnlock()
	if wRichOff != wTail {
		t.Fatalf("关闭 PreferDaily 后 rich 权重应等于同 credits 基线（与 tail 一致）：rich=%.2f tail=%.2f", wRichOff, wTail)
	}
}
