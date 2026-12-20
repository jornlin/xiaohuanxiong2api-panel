package server

import (
	"context"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/session"
)

// 优先消耗组压过会话粘性：即使会话原本粘在普通号上，只要有可用优先号，选中优先号；
// 优先号不可用（试过/禁用）时才回落到粘住的普通号。
func TestPreferredBeatsSessionSticky(t *testing.T) {
	p := pool.New("")
	p.Add(&auth.Auth{Data: auth.Data{UID: "sticky"}})
	p.Add(&auth.Auth{Data: auth.Data{UID: "pref"}})
	p.SetPreferred("pref", true)
	sess := session.New(session.Config{Enabled: true, TTL: time.Minute})
	defer sess.Stop()
	sess.Bind("s1", "sticky")
	h := NewHandler(Config{Pool: p, Session: sess})

	a, release := h.acquireAccount(context.Background(), map[string]bool{}, "s1", "")
	if a == nil || a.UID != "pref" {
		t.Fatalf("有优先号时应收优先号，得到 %v", a)
	}
	release()

	// 优先号本轮已试过（tried）→ 回落粘性绑定的普通号。
	a, release = h.acquireAccount(context.Background(), map[string]bool{"pref": true}, "s1", "")
	if a == nil || a.UID != "sticky" {
		t.Fatalf("优先号被 tried 后应回落粘性号，得到 %v", a)
	}
	release()

	// 优先号禁用 → 回落普通号。
	p.Disable("pref", "test")
	a, release = h.acquireAccount(context.Background(), map[string]bool{}, "s1", "")
	if a == nil || a.UID != "sticky" {
		t.Fatalf("优先号禁用后应回落粘性号，得到 %v", a)
	}
	release()
}
