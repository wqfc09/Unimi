package app

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/resource/peer"
)

type routeKey struct{ node, address string }
type routePath struct {
	traffic   []string
	proxyOnly bool
	kind      string
	proxy     *url.URL
}
type routeTable map[routeKey]routePath

func configuredPaths(peers []config.PeerRoute) routeTable {
	paths := routeTable{}
	for _, r := range peers {
		p := routePath{kind: r.Route, traffic: r.Traffic, proxyOnly: r.ProxyOnly}
		if r.Proxy != "" {
			// 加载配置时已经验证，代理仅用于这一条链路。
			p.proxy, _ = url.Parse(r.Proxy)
			p.kind = "proxy"
		}
		paths[routeKey{r.Node, r.URL}] = p
	}
	return paths
}

// LAN 只接纳本机启用的广播网卡同网段私网地址，排除点对点和回环设备。
func localNetworks() []netip.Prefix {
	var networks []netip.Prefix
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, nic := range interfaces {
		if nic.Flags&net.FlagUp == 0 || nic.Flags&net.FlagBroadcast == 0 || nic.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		addrs, err := nic.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if p, err := netip.ParsePrefix(addr.String()); err == nil && p.Addr().IsPrivate() {
				networks = append(networks, p)
			}
		}
	}
	return networks
}

func sameLAN(ip netip.Addr, networks []netip.Prefix) bool {
	return ip.IsPrivate() && slices.ContainsFunc(networks, func(p netip.Prefix) bool { return p.Contains(ip) && p.Addr() != ip })
}

func lanEndpoints(ctx context.Context, address string, networks []netip.Prefix) []string {
	u, err := url.Parse(address)
	if err != nil || len(networks) == 0 {
		return nil
	}
	host, port := u.Hostname(), u.Port()
	if port == "" {
		port = "443"
	}
	ip, err := netip.ParseAddr(host)
	ips := []netip.Addr{ip}
	if err != nil {
		if !strings.HasSuffix(strings.TrimSuffix(strings.ToLower(host), "."), ".local") {
			return nil
		}
		// .local 解析交给操作系统，拨号固定到本次筛选过的地址。
		ips, err = net.DefaultResolver.LookupNetIP(ctx, "ip", strings.TrimSuffix(host, ".")+".")
		if err != nil {
			return nil
		}
	}
	var out []string
	for _, ip := range ips {
		ip = ip.Unmap()
		if sameLAN(ip, networks) {
			u.Host = net.JoinHostPort(ip.String(), port)
			out = append(out, u.String())
		}
	}
	return out
}

// 首个通过真实节点握手的候选直接用于业务，避免额外 TCP 探测绕过代理或重复拨号。
func (m *nodeChannels) dialDirect(ctx context.Context, target string, addresses []string, hasFallback bool) (*peer.Channel, string, error) {
	var selected *peer.Channel
	var kind string
	var lastErr error
	candidates := make([]transportrole.RouteCandidate, 0, len(addresses))
	for i, addr := range addresses {
		path := m.paths[routeKey{target, addr}]
		if path.kind == "" {
			path.kind = "direct"
		}
		priority := i
		if path.kind == "lan" {
			priority -= len(addresses)
		}
		provider := peerRouteTransport{probe: func(ctx context.Context, endpoint transportrole.Endpoint) (transportrole.Quality, error) {
			start := time.Now()
			budget := 10 * time.Second
			if path.kind == "lan" || i+1 < len(addresses) {
				budget = 2 * time.Second
				if end, ok := ctx.Deadline(); ok {
					budget = min(budget, time.Until(end)/2)
				}
			}
			if hasFallback {
				total := time.Second
				if end, ok := ctx.Deadline(); ok {
					total = min(total, time.Until(end)/2)
				}
				budget = total / time.Duration(len(addresses))
			}
			attempt, cancel := context.WithTimeout(ctx, budget)
			defer cancel()
			targets := []string{endpoint.Address}
			if path.kind == "lan" {
				targets = lanEndpoints(attempt, endpoint.Address, localNetworks())
				if len(targets) == 0 {
					lastErr = errs.New(errs.Unavailable, "lan_not_found", "本地网络未找到已配对节点")
				}
			}
			for _, address := range targets {
				var dialer *net.Dialer
				if path.kind == "lan" {
					dialer, lastErr = lanDialer(address)
					if lastErr != nil {
						continue
					}
				}
				selected, lastErr = m.hub.DialEndpoint(attempt, m.ctx, address, target, path.proxy, endpoint.Address, dialer)
				if lastErr != nil && path.proxy != nil && errs.Normalize(lastErr).Reason == "channel_connect_failed" {
					lastErr = errs.New(errs.Unavailable, "proxy_channel_failed", "显式代理线路未能建立节点连接")
				}
				if lastErr == nil {
					kind = path.kind
					return transportrole.Quality{Reachable: true, RTT: time.Since(start)}, nil
				}
			}
			return transportrole.Quality{}, lastErr
		}}
		candidates = append(candidates, transportrole.RouteCandidate{Provider: provider, Endpoint: transportrole.Endpoint{Scheme: provider.Scheme(), Address: addr, Node: target}, Priority: priority})
	}
	if _, err := transportrole.SelectRoute(ctx, candidates); err != nil {
		if lastErr != nil {
			return nil, "", lastErr
		}
		return nil, "", errs.New(errs.Unavailable, "route_unavailable", "无可用节点线路")
	}
	return selected, kind, nil
}

// 已连接的节点也定期复查 LAN。成功后新请求切换到 LAN，原通道仍可完成 SSH 与在途调用。
func (m *nodeChannels) monitorLAN() {
	defer m.workers.Done()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
		}
		for target, addresses := range m.routes {
			var local []string
			for _, address := range addresses {
				if p := m.paths[routeKey{target, address}]; p.kind == "lan" && p.allows("control") {
					local = append(local, address)
				}
			}
			if len(local) == 0 {
				continue
			}
			m.preferLAN(target, local)
		}
	}
}

func (m *nodeChannels) preferLAN(target string, local []string) {
	m.mu.Lock()
	current := m.outbound[target]
	online := current != nil
	if !online && m.reverse[target] {
		for ch := range m.active {
			if ch.Session().Node == target {
				online = true
				break
			}
		}
	}
	skip := !online || m.routeKinds[current] == "lan"
	m.mu.Unlock()
	if skip {
		return
	}
	ch, kind, err := m.dialDirect(m.ctx, target, local, true)
	if err != nil {
		return
	}
	m.mu.Lock()
	if m.outbound[target] != current || m.trustedLocked(ch) != nil {
		m.mu.Unlock()
		_ = ch.Close()
		return
	}
	m.active[ch] = struct{}{}
	m.outbound[target] = ch
	m.routeKinds[ch] = kind
	delete(m.lastFailures, target)
	delete(m.directRetryAfter, target)
	m.mu.Unlock()
	m.watch(ch)
}
