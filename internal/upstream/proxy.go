package upstream

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/misakano7545/xiaohuanxiong2api-panel/internal/auth"
)

// ProxyExit 一个代理出口（由外部 Router 返回）。
type ProxyExit struct {
	Addr     string
	Username string
	Password string
}

// ProxyLease 一次请求占用的代理出口槽位，Release 幂等；Exit==nil 表示直连。
type ProxyLease struct {
	Exit *ProxyExit
	// OnRelease 由路由适配器注入（幂等）；Release 调用后清空避免重复。
	OnRelease func()
}

// Release 释放槽位（幂等，可重复调用）。
func (l *ProxyLease) Release() {
	if l != nil && l.OnRelease != nil {
		fn := l.OnRelease
		l.OnRelease = nil
		fn()
	}
}

// ProxyRouter 代理出口槽位路由（internal/proxy.Pool 通过适配器实现）。
// Acquire 为一次上游请求申请槽位；Record* 只记统计，不因此释放 IP。
type ProxyRouter interface {
	Acquire(uid string) (*ProxyLease, error)
	// FallbackAllowed 代理池启用时，无可用槽位是否允许回退直连；false 表示必须走代理。
	FallbackAllowed() bool
	RecordSuccess(addr string, tokens int64)
	RecordFailure(addr string, err error)
	RecordRisk(addr string)
}

// SetProxyRouter 注入代理路由（nil = 关闭代理，全部直连）。
func (c *Client) SetProxyRouter(r ProxyRouter) {
	c.proxyMu.Lock()
	c.proxyRouter = r
	c.proxyMu.Unlock()
}

// ProxyRouter 取当前路由器（nil = 未启用）。
func (c *Client) ProxyRouter() ProxyRouter {
	c.proxyMu.RLock()
	defer c.proxyMu.RUnlock()
	return c.proxyRouter
}

// proxyHTTP 按出口返回缓存的 *http.Client（每出口独立连接池）。
// 缓存上限 maxProxyClients：代理 IP 轮换较多时淘汰最旧条目并关闭其空闲连接，避免内存/连接泄漏。
const maxProxyClients = 32

func (c *Client) proxyHTTP(exit *ProxyExit, stream bool) *http.Client {
	if exit == nil || exit.Addr == "" {
		return nil
	}
	key := exit.Addr + "|" + exit.Username + "|" + exit.Password
	if stream {
		key = "s|" + key
	} else {
		key = "h|" + key
	}
	c.proxyMu.Lock()
	defer c.proxyMu.Unlock()
	if c.proxyClients == nil {
		c.proxyClients = map[string]*http.Client{}
	}
	if cl, ok := c.proxyClients[key]; ok {
		return cl
	}
	var proxyURL *url.URL
	if exit.Username != "" {
		proxyURL, _ = url.Parse("http://" + url.QueryEscape(exit.Username) + ":" + url.QueryEscape(exit.Password) + "@" + exit.Addr)
	} else {
		proxyURL, _ = url.Parse("http://" + exit.Addr)
	}
	tr := &http.Transport{
		Proxy:               http.ProxyURL(proxyURL),
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
		// 代理出口超时缩短到 30s：卡死的代理快速失败，避免挂满槽位（原 120s 导致
		// 单次失败长达 2 分钟、拖垮并发）。流式对话后续 SSE 无总超时，不受此影响。
		ResponseHeaderTimeout: 30 * time.Second,
		// 连接代理/建连超时 8s：坏代理在连接阶段就应尽快暴露。
		DialContext:     (&net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	}
	var cl *http.Client
	if stream {
		cl = &http.Client{Transport: tr}
	} else {
		cl = &http.Client{Timeout: 45 * time.Second, Transport: tr}
	}
	if len(c.proxyClients) >= maxProxyClients {
		for k, old := range c.proxyClients {
			if tr, ok := old.Transport.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
			delete(c.proxyClients, k)
			break
		}
	}
	c.proxyClients[key] = cl
	return cl
}

// acquireLease 为一次出站请求申请代理槽位（可能返回直连租约）。返回的 lease 必须由
// 调用方在请求/响应体结束后 Release；返回 error 表示禁止回退直连且无可用槽位。
func (c *Client) acquireLease(a *auth.Auth) (*ProxyLease, error) {
	if r := c.ProxyRouter(); r != nil {
		uid := ""
		if a != nil {
			uid = a.UID
		}
		lease, err := r.Acquire(uid)
		if err != nil {
			return nil, err
		}
		return lease, nil
	}
	return &ProxyLease{}, nil
}

// leaseClient 由代理租约生成出站 client 与代理地址（空 = 直连）。
func (c *Client) leaseClient(lease *ProxyLease, stream bool) (*http.Client, string) {
	if lease != nil && lease.Exit != nil && lease.Exit.Addr != "" {
		if cl := c.proxyHTTP(lease.Exit, stream); cl != nil {
			return cl, lease.Exit.Addr
		}
	}
	if stream {
		return c.streamClient(), ""
	}
	return c.httpClient(), ""
}

// leaseReadCloser 响应体关闭/读完时释放槽位（幂等）。
type leaseReadCloser struct {
	rc    io.ReadCloser
	lease *ProxyLease
}

func (l *leaseReadCloser) Read(p []byte) (int, error) { return l.rc.Read(p) }
func (l *leaseReadCloser) Close() error {
	err := l.rc.Close()
	l.lease.Release()
	return err
}
