package app

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"syscall"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/core/resource/peer"
)

// control 只列已知的控制请求，未知操作可能携带文件正文。
func operationTraffic(name string) string {
	switch name {
	case envelope.SyncPull, envelope.SyncSummary, envelope.SyncResync, envelope.SnapshotInspect, "workspace.list", "fs.stat", "fs.list", "op.status", "snapshot.list":
		return "control"
	case "fs.read", "fs.write", "fs.edit", "fs.excerpt", "fs.search":
		return "fetch"
	default:
		return "bulk"
	}
}

func blockedTraffic() error {
	return errs.New(errs.Unavailable, "traffic_route_unavailable", "当前线路不允许该类流量，请等待获准线路恢复")
}

func (p routePath) allows(class string) bool {
	return p.traffic == nil || slices.Contains(p.traffic, class)
}

func (m *nodeChannels) allowed(target, address, class string) bool {
	p, ok := m.paths[routeKey{target, address}]
	return !m.restricted[target] || ok && p.allows(class)
}

// 对端发起的请求也可能从本机拨出的连接返回。双向都按该套接字的实际线路检查。
func (m *nodeChannels) accepts(ctx context.Context, target, class string) bool {
	if !m.restricted[target] {
		return true
	}
	ch := peer.TransferChannel(ctx)
	if ch == nil {
		return false
	}
	socket := ch.SocketPath()
	if socket.Route != "" || m.allowed(target, "", class) {
		return m.allowed(target, socket.Route, class)
	}
	// 对端主动拨入 LAN 时仅接受已登记且同链路的源地址，不能据此主动复用回连。
	remote, err := netip.ParseAddrPort(socket.Remote)
	if err != nil || !remote.Addr().IsPrivate() {
		return false
	}
	local, err := netip.ParseAddrPort(socket.Local)
	if err != nil {
		return false
	}
	_, source, err := lanInterface(remote.Addr().Unmap())
	if err != nil || source != local.Addr().Unmap() {
		return false
	}
	for _, addr := range m.routes[target] {
		p := m.paths[routeKey{target, addr}]
		if p.kind != "lan" || !p.allows(class) {
			continue
		}
		for _, endpoint := range lanEndpoints(ctx, addr, localNetworks()) {
			u, _ := url.Parse(endpoint)
			if u.Hostname() == remote.Addr().Unmap().String() {
				return true
			}
		}
	}
	return false
}

type networkView struct {
	Interface    string `json:"interface"`
	LocalAddress string `json:"local_address"`
	Target       string `json:"target"`
	Proxy        string `json:"proxy,omitempty"`
	Egress       string `json:"egress"`
}

func (m *nodeChannels) networkView(ch *peer.Channel) *networkView {
	socket := ch.SocketPath()
	view := &networkView{Interface: "unknown", LocalAddress: socket.Local, Target: socket.Remote, Egress: "unknown"}
	if proxy := m.paths[routeKey{ch.Session().Node, socket.Route}].proxy; proxy != nil {
		view.Proxy = proxy.String()
		u, _ := url.Parse(socket.Route)
		view.Target = u.Host
	}
	if local, err := netip.ParseAddrPort(socket.Local); err == nil {
		if nic, ok := sourceInterface(local.Addr().Unmap(), netip.Addr{}); ok {
			view.Interface = nic.Name
		}
	}
	return view
}

// 诊断按已建立套接字的本地 IP 查找网卡；LAN 拨号另要求同网段、广播和非点对点。
func sourceInterface(source, target netip.Addr) (net.Interface, bool) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return net.Interface{}, false
	}
	for _, nic := range interfaces {
		if nic.Flags&net.FlagUp == 0 || target.IsValid() && (nic.Flags&net.FlagBroadcast == 0 || nic.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0) {
			continue
		}
		addrs, err := nic.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			p, err := netip.ParsePrefix(addr.String())
			if err == nil && p.Addr() == source && (!target.IsValid() || sameLAN(target, []netip.Prefix{p})) {
				return nic, true
			}
		}
	}
	return net.Interface{}, false
}

// UDP connect 只向内核查询源地址，不向对端发送探测数据。
func lanInterface(ip netip.Addr) (net.Interface, netip.Addr, error) {
	conn, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, 1)))
	if err != nil {
		return net.Interface{}, netip.Addr{}, errs.New(errs.Unavailable, "lan_route_unavailable", "无法确认目标的本地线路")
	}
	source := conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
	conn.Close()
	nic, ok := sourceInterface(source, ip)
	if !ok {
		return net.Interface{}, netip.Addr{}, errs.New(errs.Unavailable, "lan_interface_mismatch", "系统选择的网卡与目标不在同一局域网")
	}
	return nic, source, nil
}

func lanDialer(endpoint string) (*net.Dialer, error) {
	u, _ := url.Parse(endpoint)
	ip := netip.MustParseAddr(u.Hostname())
	nic, source, err := lanInterface(ip)
	if err != nil {
		return nil, err
	}
	return &net.Dialer{LocalAddr: &net.TCPAddr{IP: source.AsSlice()}, Control: func(_, _ string, raw syscall.RawConn) error {
		var bindErr error
		if err := raw.Control(func(fd uintptr) { bindErr = bindLAN(int(fd), nic, ip.Is6()) }); err != nil {
			return err
		}
		return bindErr
	}}, nil
}
