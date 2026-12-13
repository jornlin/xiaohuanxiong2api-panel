package scheduler

import (
	"testing"
	"time"
)

// TestBalanceEpochRestartsOnForce：用户改了余额刷新设置（force=true）时，epoch 必须前进，
// 余额循环才会把计时器归零——否则「4 小时改成 10 分钟」还要等满剩余的老周期才生效。
func TestBalanceEpochRestartsOnForce(t *testing.T) {
	s := New(Config{})
	before := s.balanceEpoch.Load()
	s.ApplySchedule(false, nil, false, nil, time.Hour, Pace{}, true)
	if s.balanceEpoch.Load() == before {
		t.Fatal("force=true 时 epoch 没有前进：改了间隔不会立即重算")
	}
	// 只是改签到时点（force=false 且余额周期不变）：不能把余额刷新的时钟重置掉，
	// 否则签到时点一保存，余额刷新就被无限推迟。
	mid := s.balanceEpoch.Load()
	s.ApplySchedule(true, []int{9}, false, nil, time.Hour, Pace{}, false)
	if s.balanceEpoch.Load() != mid {
		t.Error("无关保存不应重置余额刷新时钟")
	}
	// 余额周期本身变了（即使 force=false）也要重算。
	s.ApplySchedule(true, []int{9}, false, nil, 2*time.Hour, Pace{}, false)
	if s.balanceEpoch.Load() == mid {
		t.Error("周期变化时 epoch 应前进")
	}
}

// TestPaceHotUpdate：节奏是热项，ApplySchedule 之后 Pace() 立即反映新值并做了兜底。
func TestPaceHotUpdate(t *testing.T) {
	s := New(Config{})
	s.ApplySchedule(false, nil, false, nil, 0, Pace{Concurrency: 3, GapMin: 2 * time.Second, GapMax: time.Second}, false)
	p := s.Pace()
	if p.Concurrency != 3 || p.GapMin != 2*time.Second || p.GapMax != 2*time.Second {
		t.Fatalf("节奏没热生效或没兜底（上限<下限应抬到下限）: %+v", p)
	}
}

// TestBalanceLockShared：面板队列占锁时，周期刷新那一轮必须直接跳过，
// 而不是排队等着（排队会把「面板刷完」和「周期再刷一遍」连成一次持续的高频打击）。
func TestBalanceLockShared(t *testing.T) {
	s := New(Config{})
	s.LockBalanceRefresh()
	done := make(chan struct{})
	go func() { s.runBalanceRefreshCycle(); close(done) }()
	select {
	case <-done:
		// 正确：TryLock 失败立即返回，没有执行刷新
	case <-time.After(500 * time.Millisecond):
		t.Fatal("周期刷新在锁被占用时应立即跳过，而不是阻塞等待")
	}
	s.UnlockBalanceRefresh()
}
