package upstream

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// proxyHTTP 缓存有上限，超出时淘汰旧条目并关闭空闲连接。
func TestProxyHTTPCacheLimit(t *testing.T) {
	c := &Client{}
	for i := 0; i < maxProxyClients+10; i++ {
		cl := c.proxyHTTP(&ProxyExit{Addr: fmt.Sprintf("10.0.%d.%d:8080", i/250, i%250), Username: "u"}, true)
		if cl == nil {
			t.Fatal("client nil")
		}
	}
	if len(c.proxyClients) > maxProxyClients {
		t.Fatalf("缓存超上限: got %d want <= %d", len(c.proxyClients), maxProxyClients)
	}
}

// 代理出口超时应显著短于旧值 120s，避免卡死代理长时间占用槽位。
func TestProxyHTTPTimeouts(t *testing.T) {
	c := &Client{}
	stream := c.proxyHTTP(&ProxyExit{Addr: "10.0.0.1:8080"}, true)
	tr, ok := stream.Transport.(*http.Transport)
	if !ok {
		t.Fatal("transport not *http.Transport")
	}
	if tr.ResponseHeaderTimeout > 30*time.Second {
		t.Fatalf("ResponseHeaderTimeout 过长: %v", tr.ResponseHeaderTimeout)
	}
	if tr.DialContext == nil {
		t.Fatal("DialContext 未设置建连超时")
	}
	if _, ok := tr.TLSClientConfig, true; !ok || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatal("TLS 配置异常")
	}
	nonStream := c.proxyHTTP(&ProxyExit{Addr: "10.0.0.2:8080"}, false)
	if nonStream.Timeout <= 0 || nonStream.Timeout > 45*time.Second {
		t.Fatalf("非流式总超时异常: %v", nonStream.Timeout)
	}
}
