package pool

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// 优先消耗：优先组里的号必须吃掉全部流量（即使其它号每日积分更多、积分更多、更闲置）。
func TestPreferredWinsOverDailyAndWeights(t *testing.T) {
	p := New("")
	p.ApplyLimits(Limits{PreferDaily: true, DailyTailPoints: 0})
	p.Add(&auth.Auth{Data: auth.Data{UID: "normal-daily"}})
	p.Add(&auth.Auth{Data: auth.Data{UID: "normal-rich"}})
	p.Add(&auth.Auth{Data: auth.Data{UID: "pref"}})
	p.SetBalance("normal-daily", Balance{Remain: 9000, Daily: 300, Chargeable: 9000, ChargeableKnown: true}, 0)
	p.SetBalance("normal-rich", Balance{Remain: 99999, Daily: 300, Chargeable: 99999, ChargeableKnown: true}, 0)
	p.SetBalance("pref", Balance{Remain: 100, Daily: 0, Chargeable: 100, ChargeableKnown: true}, 0)
	if !p.SetPreferred("pref", true) {
		t.Fatal("SetPreferred 失败")
	}

	// 连续选号 50 次：在途会累积，所以每次选完立即 Release；minPickGap 用 100ms，
	// 优先组只有一个号时会被「全刚用过 → LRU 兜底」选中，仍然只能选出它。
	for i := 0; i < 50; i++ {
		a := p.Pick()
		if a == nil || a.UID != "pref" {
			t.Fatalf("第 %d 次选中 %v，期望 pref", i, a)
		}
		p.Release("pref")
	}
}

// 优先组不可用（禁用/冷却/在途满/全被 tried）时自然回落到普通池策略。
func TestPreferredFallsBackWhenUnavailable(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{Data: auth.Data{UID: "pref"}})
	p.Add(&auth.Auth{Data: auth.Data{UID: "normal"}})
	p.SetPreferred("pref", true)

	if a := p.PickExcluding(map[string]bool{"pref": true}); a == nil || a.UID != "normal" {
		t.Fatalf("优先号被 tried 后应回落到 normal，得到 %v", a)
	}
	p.Release("normal")

	p.Cooldown("pref", CoolSoft, time.Minute, "429")
	if a := p.Pick(); a == nil || a.UID != "normal" {
		t.Fatalf("优先号冷却中应回落到 normal，得到 %v", a)
	}
	p.Release("normal")

	// 禁用同样回落。
	p.ClearCooldown("pref")
	p.Disable("pref", "test")
	if a := p.Pick(); a == nil || a.UID != "normal" {
		t.Fatalf("优先号禁用后应回落到 normal，得到 %v", a)
	}
	p.Release("normal")
}

// 优先标记持久化到 state.json：重启后不丢，「优先消耗」设置不会一次重启就静默失效。
func TestPreferredPersistsAcrossReload(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	p := New(fp)
	p.Add(&auth.Auth{Data: auth.Data{UID: "u-1"}})
	p.Add(&auth.Auth{Data: auth.Data{UID: "u-2"}})
	p.SetBalance("u-1", Balance{Remain: 500}, 0)
	p.SetPreferred("u-1", true)

	p2 := New(fp)
	st, ok := p2.Status("u-1")
	if !ok || !st.Preferred {
		t.Fatalf("重启后 preferred 丢失: %+v", st)
	}
	if st2, _ := p2.Status("u-2"); st2.Preferred {
		t.Errorf("u-2 不该被标成优先: %+v", st2)
	}
	if got := p2.PreferredUIDs(); len(got) != 1 || got[0] != "u-1" {
		t.Errorf("PreferredUIDs = %v, want [u-1]", got)
	}

	// 取消标记也要落盘。
	p2.SetPreferred("u-1", false)
	p3 := New(fp)
	if st, _ := p3.Status("u-1"); st.Preferred {
		t.Errorf("取消优先后重启又变回 preferred: %+v", st)
	}
}

// 同一优先组内有多个号时：组内仍走加权随机/防撞号，但不会把流量分摊给普通号。
func TestPreferredGroupExclusive(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{Data: auth.Data{UID: "pref-a"}})
	p.Add(&auth.Auth{Data: auth.Data{UID: "pref-b"}})
	p.Add(&auth.Auth{Data: auth.Data{UID: "normal"}})
	p.SetPreferred("pref-a", true)
	p.SetPreferred("pref-b", true)

	seen := map[string]int{}
	for i := 0; i < 100; i++ {
		a := p.Pick()
		if a == nil {
			t.Fatal("选不到号")
		}
		seen[a.UID]++
		p.Release(a.UID)
		time.Sleep(2 * time.Millisecond) // 让 minPickGap（100ms）不至于把 b 全挡掉
	}
	if seen["normal"] != 0 {
		t.Fatalf("普通号被打到了 %d 次，优先组不该外溢", seen["normal"])
	}
	if seen["pref-a"] == 0 || seen["pref-b"] == 0 {
		t.Fatalf("优先组内两个号应都能被选中: %v", seen)
	}
}
