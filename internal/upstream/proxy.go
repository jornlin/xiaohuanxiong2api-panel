package upstream

import (
	"crypto/tls"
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

// ProxyRouter 账号 → 代理出口路由（internal/proxy.Pool 通过适配器实现）。
// 返回 nil = 直连。Record* 用于被动统计/摘除。
type ProxyRouter interface {
	PickForAccount(uid string) *ProxyExit
	// FallbackAllowed 代理池启用时，无可用 IP 是否允许回退直连；false 表示必须走代理。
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
func (c *Client) proxyHTTP(exit *ProxyExit, stream bool) *http.Client {
	if exit == nil || exit.Addr == "" {
		return nil
	}
	key := exit.Addr + "|" + exit.Username + "|" + exit.Password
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
		Proxy:                 http.ProxyURL(proxyURL),
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
	var cl *http.Client
	if stream {
		cl = &http.Client{Transport: tr}
	} else {
		cl = &http.Client{Timeout: 120 * time.Second, Transport: tr}
	}
	c.proxyClients[key] = cl
	return cl
}

// clientFor 返回账号出站 client 与所用代理地址（空 = 直连）。
func (c *Client) clientFor(a *auth.Auth, stream bool) (*http.Client, string) {
	uid := ""
	if a != nil {
		uid = a.UID
	}
	if r := c.ProxyRouter(); r != nil {
		if exit := r.PickForAccount(uid); exit != nil && exit.Addr != "" {
			if cl := c.proxyHTTP(exit, stream); cl != nil {
				return cl, exit.Addr
			}
		} else if !r.FallbackAllowed() {
			// 代理池启用且配置「不回退」：无可用 IP 时不走本机出口，返回 nil 由调用方报错。
			return nil, ""
		}
	}
	if stream {
		return c.streamClient(), ""
	}
	return c.httpClient(), ""
}

// ProxyAddrFor 返回账号当前应使用的代理地址（空 = 直连）。供 server 在请求成功后
// 回填补账（RecordSuccess）。
func (c *Client) ProxyAddrFor(uid string) string {
	if r := c.ProxyRouter(); r != nil {
		if exit := r.PickForAccount(uid); exit != nil {
			return exit.Addr
		}
		// 注意：fallback_direct=false 且无可用 IP 时这里仍返回空串；真正出站由
		// clientFor 返回 nil client 拦截，不会落到直连。
	}
	return ""
}
