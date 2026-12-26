package pool

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// 200109 风控锁：递增冷却 3h→6h→12h，同一窗口内重复命中不叠加，
// 连续命中才升档，成功清空档位。
func TestCooldownRisk(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{Data: auth.Data{UID: "u-1"}})
	uid := "u-1"
	want := []time.Duration{3 * time.Hour, 6 * time.Hour, 12 * time.Hour, 12 * time.Hour}
	if steps := RiskCooldownSteps(); len(steps) != 3 || steps[0] != 3*time.Hour || steps[2] != 12*time.Hour {
		t.Fatalf("冷却阶梯不符：%v", steps)
	}
	for i, d := range want {
		p.CooldownRisk(uid)
		st, ok := p.Status(uid)
		if !ok || !st.Cooling || st.Reason != "risk_lock" {
			t.Fatalf("第 %d 次风控冷却未生效：%+v", i+1, st)
		}
		left := time.Until(st.Until)
		if left < d-time.Minute || left > d+time.Minute {
			t.Fatalf("第 %d 次风控冷却应约 %s，实际剩余 %s", i+1, d, left)
		}
		// 同一窗口内再次命中：不改到期时间、不升档。
		until := st.Until
		p.CooldownRisk(uid)
		st, _ = p.Status(uid)
		if !st.Until.Equal(until) {
			t.Fatalf("第 %d 档窗口内重复命中不应延长冷却：%v → %v", i+1, until, st.Until)
		}
		// 模拟冷却过期后再次命中，进入下一档。
		p.mu.Lock()
		p.byUID[uid].until = time.Now().Add(-time.Second)
		p.mu.Unlock()
	}
	// 到期后一次成功：档位清零，下次重新从 3h 开始。
	p.NoteSuccess(uid)
	if st, _ := p.Status(uid); st.Cooling {
		t.Fatalf("成功后不应仍在冷却：%+v", st)
	}
	p.CooldownRisk(uid)
	st, _ := p.Status(uid)
	if left := time.Until(st.Until); left > 3*time.Hour+time.Minute || left < 3*time.Hour-time.Minute {
		t.Fatalf("成功后再次命中应回到 3h，实际剩余 %s", left)
	}
}

// 200114 模型服务受限：首次 6h 冷却，连续第 2 次自动禁用。
func TestCooldownModelRestrictedDisablesAfterTwo(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{Data: auth.Data{UID: "u-1"}})
	if disabled := p.CooldownModelRestricted("u-1"); disabled {
		t.Fatal("首次 200114 不应直接禁用")
	}
	st, _ := p.Status("u-1")
	if !st.Cooling || st.Reason != "model_restricted" {
		t.Fatalf("首次 200114 应冷却 6h: %+v", st)
	}
	// 模拟冷却到期后再次命中 200114。
	p.mu.Lock()
	p.byUID["u-1"].until = time.Now().Add(-time.Second)
	p.mu.Unlock()
	if disabled := p.CooldownModelRestricted("u-1"); !disabled {
		t.Fatal("连续第 2 次 200114 应自动禁用")
	}
	st, _ = p.Status("u-1")
	if !st.Disabled || st.Cooling {
		t.Fatalf("第 2 次 200114 后应禁用: %+v", st)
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

// 主动测活：冷却期内失败不升档，成功后解除冷却；200114 连续两次自动禁用。
func TestApplyProbeResult(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{Data: auth.Data{UID: "u-1"}})
	p.CooldownRisk("u-1")
	st, _ := p.Status("u-1")
	before := st.Until
	p.ApplyProbeResult("u-1", "risk_lock")
	st, _ = p.Status("u-1")
	if !st.Until.Equal(before) || st.RiskStreak != 1 {
		t.Fatalf("冷却期内测活失败不应升档: %+v", st)
	}
	p.ApplyProbeResult("u-1", "ok")
	st, _ = p.Status("u-1")
	if st.Cooling || st.RiskStreak != 0 {
		t.Fatalf("测活成功应解除冷却: %+v", st)
	}

	p2 := New("")
	p2.Add(&auth.Auth{Data: auth.Data{UID: "u-2"}})
	p2.ApplyProbeResult("u-2", "model_restricted")
	st, _ = p2.Status("u-2")
	if !st.Cooling || st.Reason != "model_restricted" || st.RestrictedStreak != 1 {
		t.Fatalf("首次 200114 测活应冷却: %+v", st)
	}
	// 冷却到期后再命中 200114 → 自动禁用。
	p2.mu.Lock()
	p2.byUID["u-2"].until = time.Now().Add(-time.Second)
	p2.mu.Unlock()
	if disabled := p2.ApplyProbeResult("u-2", "model_restricted"); !disabled {
		t.Fatal("第二次 200114 应自动禁用")
	}
}

// 旧版存量 risk_lock 冷却（短阶梯把档位推到 9、锁 12h）在启动加载时回到新阶梯首档（3h），
// 避免升级后旧状态继续把整池锁到 10 小时后。
func TestLoadClampsLegacyRiskCooldown(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	until := time.Now().Add(12 * time.Hour).Format(time.RFC3339Nano)
	raw := `{"accounts":{"u-1":{"disabled":false,"reason":"risk_lock","until":"` + until + `","risk_streak":9,"credits":1}}}`
	if err := os.WriteFile(fp, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	p := New(fp)
	st, ok := p.Status("u-1")
	if !ok || !st.Cooling || st.Reason != "risk_lock" {
		t.Fatalf("加载后状态不对：%+v", st)
	}
	if left := time.Until(st.Until); left > 3*time.Hour+time.Minute || left < 3*time.Hour-time.Minute {
		t.Fatalf("旧 12h 冷却应回到第 1 档(3h)，实际剩余 %s", left)
	}
}
