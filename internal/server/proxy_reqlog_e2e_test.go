package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/proxy"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/reqlog"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

type e2eProvider struct{ addr string }

func (p *e2eProvider) Name() string { return "fake" }
func (p *e2eProvider) Fetch(ctx context.Context, n int) ([]proxy.ProxyIP, error) {
	now := time.Now()
	return []proxy.ProxyIP{{Addr: p.addr, AcquiredAt: now, ExpiresAt: now.Add(time.Hour)}}, nil
}
func (p *e2eProvider) CheckAlive(ctx context.Context, addrs []string) ([]string, error) {
	return addrs, nil
}
func (p *e2eProvider) ValidSeconds(ctx context.Context, addrs []string) (map[string]int64, error) {
	return nil, nil
}
func (p *e2eProvider) Balance(ctx context.Context) (int, error) { return 0, nil }
func (p *e2eProvider) BalanceDetail(ctx context.Context) (proxy.BalanceInfo, error) {
	return proxy.BalanceInfo{}, nil
}

type e2eRouter struct{ p *proxy.Pool }

func (r *e2eRouter) Acquire(uid string) (*upstream.ProxyLease, error) {
	l, err := r.p.Acquire(uid)
	if err != nil {
		return nil, err
	}
	var exit *upstream.ProxyExit
	if l != nil && l.Exit != nil {
		exit = &upstream.ProxyExit{Addr: l.Exit.Addr}
	}
	return &upstream.ProxyLease{Exit: exit, OnRelease: l.Release}, nil
}
func (r *e2eRouter) FallbackAllowed() bool             { return r.p.FallbackAllowed() }
func (r *e2eRouter) RecordSuccess(a string, t int64)   { r.p.RecordSuccess(a, t) }
func (r *e2eRouter) RecordFailure(a string, err error) { r.p.RecordFailure(a, err) }
func (r *e2eRouter) RecordRisk(a string)               { r.p.RecordRisk(a) }

func TestReqLogRecordsProxyAddrE2E(t *testing.T) {
	// 假上游：复用 fakeRaccoon（含 /model_catalog 与 /chat/completions）
	up := httptest.NewServer((&fakeRaccoon{}).handler())
	defer up.Close()
	// 假代理：把收到的请求转发给上游（绝对 URI 的 HTTP 代理语义）
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var target string
		if r.URL.IsAbs() {
			target = r.URL.String()
		} else {
			target = up.URL + r.URL.Path
		}
		req, _ := http.NewRequest(r.Method, target, r.Body)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	}))
	defer proxySrv.Close()
	addr := strings.TrimPrefix(proxySrv.URL, "http://")

	cfg := proxy.DefaultConfig()
	cfg.Enabled = true
	cfg.DirectMaxConcurrency = 0 // 并发 >0 即需要 IP
	cfg.IPCapacityConcurrency = 2
	pp := proxy.NewPool(cfg, &e2eProvider{addr: addr}, "", "")
	t.Cleanup(pp.Close)
	// 触发一次扩容：BeginRequest 超过直连阈值(0) 会异步 ensureCapacity。
	// 保持 inflight=1（不 EndRequest）让 ensureCapacity 看到并发 > 阈值。
	pp.BeginRequest()
	// ensureCapacity 是异步 goroutine，等待 IP 拉取完成
	deadline := time.Now().Add(3 * time.Second)
	var activeIPs []*proxy.ProxyIP
	for time.Now().Before(deadline) {
		snap := pp.Snapshot()
		if ips, ok := snap["ips"].([]*proxy.ProxyIP); ok && len(ips) > 0 {
			activeIPs = ips
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(activeIPs) == 0 {
		t.Fatalf("代理池未拉取到 IP: snapshot=%+v", pp.Snapshot())
	}
	t.Logf("active IPs=%v", activeIPs[0].Addr)

	client := upstream.New()
	client.SetAgentHosts(up.URL, up.URL)
	client.SetAPIHosts(up.URL, up.URL)
	client.SetProxyRouter(&e2eRouter{p: pp})

	pl := pool.New("")
	pl.Add(&auth.Auth{Data: auth.Data{
		AccessToken: "access-1", RefreshToken: "refresh-1", UID: "u-1", Nickname: "测试号",
		ExpiresAt: time.Now().Add(48 * time.Hour).UnixMilli(),
	}})
	rl := reqlog.New(reqlog.Config{})
	h := NewHandler(Config{Pool: pl, Upstream: client, APIKey: "", MaxRotate: 1,
		RefreshSkew: 5 * time.Minute, DefaultModel: upstream.DefaultConfigName, RequestLog: rl,
		ProxyPool: pp})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"raccoon-chat-ml-5-5","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	snap := rl.Snapshot()
	if len(snap.Recent) == 0 {
		t.Fatal("no recent entries")
	}
	e := snap.Recent[0]
	if !e.Proxied || e.Proxy != addr {
		t.Fatalf("expected proxied=true proxy=%s, got proxied=%v proxy=%q", addr, e.Proxied, e.Proxy)
	}
	if len(e.Trail) == 0 || e.Trail[0].Proxy != addr {
		t.Fatalf("尝试轨迹应记录实际代理地址: %+v", e.Trail)
	}
	if !(reqlog.Filter{Proxied: "yes"}).Match(e) {
		t.Fatal("proxied=yes 筛选应命中")
	}
	if (reqlog.Filter{Proxied: "no"}).Match(e) {
		t.Fatal("proxied=no 筛选不应命中走代理请求")
	}
}
