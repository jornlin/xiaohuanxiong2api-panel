package pool

import (
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// 200109 风控锁：首次冷却 6h，窗口内重复命中不叠加，过期后再次命中升到 12h 封顶。
func TestCooldownRisk(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{Data: auth.Data{UID: "u-1"}})
	uid := "u-1"
	p.CooldownRisk(uid)
	st, ok := p.Status(uid)
	if !ok || !st.Cooling || st.Reason != "risk_lock" {
		t.Fatalf("风控冷却未生效：%+v", st)
	}
	left := time.Until(st.Until)
	if left < 5*time.Hour || left > 6*time.Hour+time.Minute {
		t.Fatalf("首次风控冷却应约 6h，实际剩余 %s", left)
	}
	// 同一窗口内再次命中：不改到期时间、不升档。
	until := st.Until
	p.CooldownRisk(uid)
	st, _ = p.Status(uid)
	if !st.Until.Equal(until) {
		t.Fatalf("同一风控窗口内重复命中不应延长冷却：%v → %v", until, st.Until)
	}
	// 模拟冷却过期后再次命中：退避到 12h 封顶。
	p.mu.Lock()
	p.byUID[uid].until = time.Now().Add(-time.Second)
	p.mu.Unlock()
	p.CooldownRisk(uid)
	st, _ = p.Status(uid)
	left = time.Until(st.Until)
	if left < 11*time.Hour || left > 12*time.Hour+time.Minute {
		t.Fatalf("第二次风控冷却应约 12h，实际剩余 %s", left)
	}
}

// 单账号 token 预算：超预算的号暂时不参选，流量摊到其它号；全池都超预算时软回退
// 仍能选到号（不中断服务）；回填后自动恢复参选。
func TestTokenBudgetSpreadsLoad(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{Data: auth.Data{UID: "u-1"}})
	p.Add(&auth.Auth{Data: auth.Data{UID: "u-2"}})
	p.ApplyLimits(Limits{TokensPerMin: 1000})

	p.ChargeTokens("u-1", 1500) // 桶打穿（-500）
	for i := 0; i < 5; i++ {
		a := p.PickExcluding(nil)
		if a == nil {
			t.Fatal("u-2 仍可用，不应选不到号")
		}
		if a.UID == "u-1" {
			t.Fatal("超预算的 u-1 仍被选中")
		}
		p.Release(a.UID)
	}

	p.ChargeTokens("u-2", 1500) // 全池都超预算
	a := p.PickExcluding(nil)
	if a == nil {
		t.Fatal("全池超预算应软回退放行，不能中断服务")
	}
	p.Release(a.UID)

	// 模拟 2 分钟回填：u-1 桶重新回满，排除 u-2 后应能选中 u-1。
	p.mu.Lock()
	p.byUID["u-1"].tokLast = time.Now().Add(-2 * time.Minute)
	p.mu.Unlock()
	a = p.PickExcluding(map[string]bool{"u-2": true})
	if a == nil || a.UID != "u-1" {
		t.Fatalf("回填后的 u-1 应恢复参选，得到 %+v", a)
	}
	p.Release(a.UID)
}

// suspicious 设备（device_session_mismatch）账号不可被选中，也不计入 HasHealthy。
func TestDeviceUntrustedSkipped(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{Data: auth.Data{UID: "u-1"}})
	p.Add(&auth.Auth{Data: auth.Data{UID: "u-2"}})
	p.SetDeviceUntrusted("u-1", true)
	if a := p.PickExcluding(nil); a == nil || a.UID != "u-2" {
		t.Fatalf("应只选中 u-2，得到 %+v", a)
	} else {
		p.Release(a.UID)
	}
	if _, ok := p.AcquireIfHealthy("u-1"); ok {
		t.Fatal("suspicious 账号不应被 AcquireIfHealthy 接受")
	}
	p.SetDeviceUntrusted("u-2", true)
	if p.HasHealthy("") {
		t.Fatal("全部 suspicious 时 HasHealthy 应为 false")
	}
	p.SetDeviceUntrusted("u-1", false)
	if !p.HasHealthy("") {
		t.Fatal("清除标记后应恢复可用")
	}
}
