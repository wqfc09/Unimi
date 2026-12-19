// Package egress 提供由调用者持有监听器的沙箱 HTTP 出口代理。
package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// Endpoint 是已获授权的精确主机和端口，不接受通配符、CIDR 或 URL。
type Endpoint struct {
	Host string
	Port uint16
}

// ParseEndpoint 读取显式 host:port 精确项；IPv6 地址必须使用方括号。
func ParseEndpoint(authority string) (Endpoint, error) { return parseAuthority(authority, 0) }

// Config 只表示内部策略；外部 NetSpec.Allow 的解析由调用方负责。
type Config struct {
	Policy         string
	Allow          []Endpoint
	UnimiEndpoints []Endpoint
}

type resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}
type dialer interface {
	DialContext(context.Context, string, string) (net.Conn, error)
}

type policy struct {
	kind         string
	allow, unimi map[Endpoint]bool
}

func makePolicy(c Config) (policy, error) {
	p := policy{kind: c.Policy, allow: map[Endpoint]bool{}, unimi: map[Endpoint]bool{}}
	switch c.Policy {
	case "none", "public_no_lan", "unimi_only":
	default:
		return p, errors.New("unsupported egress policy")
	}
	if c.Policy == "none" && (len(c.Allow) > 0 || len(c.UnimiEndpoints) > 0) {
		return p, errors.New("none cannot contain allowed endpoints")
	}
	if c.Policy == "unimi_only" && len(c.Allow) > 0 {
		return p, errors.New("unimi_only requires UnimiEndpoints, not Allow")
	}
	for _, list := range []struct {
		items []Endpoint
		dst   map[Endpoint]bool
	}{{c.Allow, p.allow}, {c.UnimiEndpoints, p.unimi}} {
		for _, ep := range list.items {
			host, err := canonicalHost(ep.Host)
			if err != nil || ep.Port == 0 {
				return p, errors.New("invalid allowed endpoint")
			}
			list.dst[Endpoint{host, ep.Port}] = true
		}
	}
	return p, nil
}

func canonicalHost(host string) (string, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return "", errors.New("scoped address is unsupported")
		}
		return ip.Unmap().String(), nil
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if len(host) == 0 || len(host) > 253 {
		return "", errors.New("invalid hostname")
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("invalid hostname label")
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return "", errors.New("invalid hostname character")
			}
		}
	}
	return host, nil
}

func parseAuthority(raw string, defaultPort uint16) (Endpoint, error) {
	var ep Endpoint
	if raw == "" || strings.ContainsAny(raw, "@/\\?#% \t\r\n") {
		return ep, errors.New("invalid authority")
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		if defaultPort == 0 {
			return ep, errors.New("explicit target port required")
		}
		switch {
		case strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]"):
			host = raw[1 : len(raw)-1]
			ip, e := netip.ParseAddr(host)
			if e != nil || !ip.Is6() {
				return ep, errors.New("invalid bracketed address")
			}
		case !strings.ContainsAny(raw, ":[]"):
			host = raw
		default:
			return ep, errors.New("invalid authority")
		}
		ep.Port = defaultPort
	} else {
		if port == "" {
			return ep, errors.New("empty target port")
		}
		for _, c := range port {
			if c < '0' || c > '9' {
				return ep, errors.New("invalid target port")
			}
		}
		n, e := strconv.ParseUint(port, 10, 16)
		if e != nil || n == 0 {
			return ep, errors.New("invalid target port")
		}
		ep.Port = uint16(n)
		if strings.HasPrefix(raw, "[") {
			ip, e := netip.ParseAddr(host)
			if e != nil || !ip.Is6() {
				return ep, errors.New("invalid bracketed address")
			}
		}
	}
	ep.Host, err = canonicalHost(host)
	return ep, err
}

// 保守排除特殊用途地址；IPv6 只接纳当前全球单播分配范围。
var special = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.31.196.0/24"), netip.MustParsePrefix("192.52.193.0/24"), netip.MustParsePrefix("192.175.48.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("224.0.0.0/4"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("2620:4f:8000::/48"), netip.MustParsePrefix("3fff::/20"),
}
var globalV6 = netip.MustParsePrefix("2000::/3")

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.Is6() && !globalV6.Contains(ip) {
		return false
	}
	for _, prefix := range special {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

var errDenied = errors.New("egress denied")

func (p policy) resolve(ctx context.Context, r resolver, ep Endpoint) ([]netip.Addr, error) {
	if p.kind == "none" {
		return nil, errDenied
	}
	explicit := p.unimi[ep] || p.kind == "public_no_lan" && p.allow[ep]
	if p.kind == "unimi_only" && !explicit {
		return nil, errDenied
	}
	var addresses []netip.Addr
	if ip, err := netip.ParseAddr(ep.Host); err == nil {
		addresses = []netip.Addr{ip}
	} else {
		var err error
		addresses, err = r.LookupNetIP(ctx, "ip", ep.Host)
		if err != nil {
			return nil, fmt.Errorf("resolve target: %w", err)
		}
	}
	if len(addresses) == 0 {
		return nil, errors.New("target has no addresses")
	}
	for i, ip := range addresses {
		if !ip.IsValid() || ip.Zone() != "" {
			return nil, errDenied
		}
		addresses[i] = ip.Unmap()
		if !explicit && !publicIP(ip) {
			return nil, errDenied
		}
	}
	return addresses, nil
}
