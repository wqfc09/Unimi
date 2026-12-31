package peer

import (
	"net"
	"net/http"
	"net/url"
	"time"
)

// 节点链路默认不读取进程代理。每次握手使用独立传输，钉扎和双向证书由调用方指定。
func nodeTransport(proxy *url.URL) *http.Transport {
	t := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 10 * time.Second,
	}
	if proxy != nil {
		t.Proxy = http.ProxyURL(proxy)
	}
	return t
}
