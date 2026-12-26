package panel

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

func TestAccountsProbeRecoversCooling(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat/completions" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"x\",\"choices\":[{\"delta\":{\"content\":\"pong\"}}]}\n\ndata: [DONE]\n\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	up := upstream.New()
	up.SetAgentHosts(srv.URL, srv.URL)
	p := pool.New("")
	p.Add(&auth.Auth{Data: auth.Data{
		AccessToken: "tok", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		DeviceID: "d-1", UID: "u-1", Nickname: "测试号",
	}})
	p.CooldownRisk("u-1")
	pn := New(Config{Pool: p, Upstream: up, AuthDir: t.TempDir(), Version: "test"})

	code, body := call(t, pn, http.MethodPost, "/panel/api/accounts/probe", "{}")
	if code != http.StatusOK {
		t.Fatalf("probe status = %d body=%v", code, body)
	}
	waitBatchIdle(t, pn, batchKindProbe)
	st, _ := p.Status("u-1")
	if st.Cooling || st.RiskStreak != 0 {
		t.Fatalf("测活成功后应解除冷却: %+v", st)
	}
}
