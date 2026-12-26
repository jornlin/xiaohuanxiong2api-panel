package panel

import (
	"context"
	"net/http"
	"testing"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/pool"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/proxy"
	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/upstream"
)

type panelFakeProvider struct{}

func (panelFakeProvider) Name() string                                              { return "fake" }
func (panelFakeProvider) Fetch(ctx context.Context, n int) ([]proxy.ProxyIP, error) { return nil, nil }
func (panelFakeProvider) CheckAlive(ctx context.Context, addrs []string) ([]string, error) {
	return addrs, nil
}
func (panelFakeProvider) ValidSeconds(ctx context.Context, addrs []string) (map[string]int64, error) {
	return nil, nil
}
func (panelFakeProvider) Balance(ctx context.Context) (int, error) { return 0, nil }
func (panelFakeProvider) BalanceDetail(ctx context.Context) (proxy.BalanceInfo, error) {
	return proxy.BalanceInfo{Remain: 0, Fetch: 0}, nil
}

// 面板人工释放接口：POST /panel/api/proxy/release 标记 released。
func TestProxyReleaseEndpoint(t *testing.T) {
	cfg := proxy.DefaultConfig()
	cfg.Enabled = true
	pp := proxy.NewPool(cfg, panelFakeProvider{}, "", "")
	defer pp.Close()
	pn := New(Config{Pool: pool.New(""), Upstream: upstream.New(), AuthDir: t.TempDir(), ProxyPool: pp, Version: "test"})
	// 通过 Acquire 拿不到 IP 时直接验证接口返回 ok=false 也不报错。
	code, body := call(t, pn, http.MethodPost, "/panel/api/proxy/release", `{"addr":"1.1.1.1:1"}`)
	if code != http.StatusOK || body["ok"] != false {
		t.Fatalf("release = %d %v", code, body)
	}
}
