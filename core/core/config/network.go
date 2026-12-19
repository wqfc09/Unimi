package config

import (
	"encoding/hex"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
)

// 0097 的默认端口：非常见端口，避开 Linux 临时端口范围（32768 起）。
const (
	DefaultPeerListen   = "127.0.0.1:17420"
	DefaultClientListen = "127.0.0.1:17430"
)

// Listen 是节点面与客户端面的监听地址（0097 决定 2）；空字符串表示关闭。
// 管理面固定为 Home/run/unimi.sock，不在这里配置。
type Listen struct {
	Peer      string `json:"peer"`
	Client    string `json:"client"`
	PublicURL string `json:"public_url"`
}

// PeerRoute 是持久化的对端路线，取代进程内的 --peer。
type PeerRoute struct {
	Node     string `json:"node" toml:"node"`
	Route    string `json:"route" toml:"route"`
	URL      string `json:"url" toml:"url"`
	Priority int    `json:"priority" toml:"priority"`
}

// MCPClient 登记聊天客户端的精确回调和可选密钥摘要。权限由授权用户决定。
type MCPClient struct {
	ID                string   `toml:"id" json:"id"`
	Label             string   `toml:"label" json:"label"`
	RedirectURIs      []string `toml:"redirect_uris" json:"redirect_uris"`
	SecretSHA256      string   `toml:"secret_sha256" json:"secret_sha256,omitempty"`
	AllowRegistration bool     `json:"allow_registration,omitempty" toml:"allow_registration"`
}

// network 是 store_config_revision.network_json 的持久化形状。
type network struct {
	Listen     Listen      `json:"listen"`
	Peers      []PeerRoute `json:"peers"`
	MCPClients []MCPClient `json:"mcp_clients,omitempty"`
}

// rawListen 区分“没写 [listen]”与“写了但省略某项”：前者全部关闭（保持旧 Home 行为），
// 后者对省略项取默认端口，显式 "" 关闭。
type rawListen struct {
	Peer      *string `toml:"peer"`
	Client    *string `toml:"client"`
	PublicURL string  `toml:"public_url"`
}

func (r *rawListen) values() Listen {
	if r == nil {
		return Listen{}
	}
	out := Listen{Peer: DefaultPeerListen, Client: DefaultClientListen, PublicURL: r.PublicURL}
	if r.Peer != nil {
		out.Peer = *r.Peer
	}
	if r.Client != nil {
		out.Client = *r.Client
	}
	return out
}

func checkListenAddress(address string, loopbackOnly bool) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 0 || number > 65535 {
		return false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" {
		return false
	}
	return !loopbackOnly || ip.IsLoopback()
}

func checkNetwork(node string, listen Listen, peers []PeerRoute) error {
	invalid := func(field, reason, message string) error {
		return errs.New(errs.InvalidInput, reason, message).With("field", field)
	}
	if listen.Peer != "" && !checkListenAddress(listen.Peer, false) {
		return invalid("listen.peer", "invalid_listen_address", "节点面监听须为 IP:端口")
	}
	// 客户端面不在 Unimi 内终结 TLS，只听回环；对外由 nginx 或 Cloudflare 终结 HTTPS。
	if listen.Client != "" && !checkListenAddress(listen.Client, true) {
		return invalid("listen.client", "client_loopback_required", "客户端面只能监听回环地址，对外由 nginx 或 Cloudflare 终结 HTTPS")
	}
	if listen.PublicURL != "" {
		parsed, err := url.Parse(listen.PublicURL)
		if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
			return invalid("listen.public_url", "invalid_public_url", "public_url 须为不含路径、查询与凭据的站点地址")
		}
		loopback := false
		if ip, err := netip.ParseAddr(parsed.Hostname()); err == nil {
			loopback = ip.IsLoopback()
		}
		if parsed.Scheme != "https" && (parsed.Scheme != "http" || !loopback) {
			return invalid("listen.public_url", "invalid_public_url", "public_url 须为 https（回环地址可用 http）")
		}
	}
	seen := map[string]bool{}
	for i, peer := range peers {
		field := "peers[" + strconv.Itoa(i) + "]"
		if kind, _, err := ids.Parse(peer.Node); err != nil || kind != ids.KindNode {
			return invalid(field+".node", "invalid_config_value", "对端须为合法 node_ 标识")
		}
		if peer.Node == node {
			return invalid(field+".node", "invalid_config_value", "对端不能是本节点")
		}
		switch peer.Route {
		case "direct":
		case "tailscale", "cloudflare":
			return errs.New(errs.InvalidInput, "unsupported_config_value", "该传输插件尚未实现，当前只支持 direct").With("field", field+".route")
		default:
			return invalid(field+".route", "invalid_config_value", "route 须为 direct、tailscale 或 cloudflare")
		}
		parsed, err := url.Parse(peer.URL)
		if err != nil || parsed.Scheme != "wss" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || !strings.HasSuffix(parsed.Path, "/node") {
			return invalid(field+".url", "invalid_config_value", "对端地址须为 wss://主机:端口/node")
		}
		if peer.Priority < 0 {
			return invalid(field+".priority", "invalid_config_value", "priority 不能为负")
		}
		key := peer.Node + " " + peer.URL
		if seen[key] {
			return invalid(field, "invalid_config_value", "同一对端地址重复登记")
		}
		seen[key] = true
	}
	return nil
}

// PeerCandidates 按节点分组、按 priority 升序（同优先级保持书写顺序）给出候选地址。
func (v Values) PeerCandidates() map[string][]string {
	sorted := slices.Clone(v.Peers)
	slices.SortStableFunc(sorted, func(a, b PeerRoute) int { return a.Priority - b.Priority })
	out := map[string][]string{}
	for _, peer := range sorted {
		out[peer.Node] = append(out[peer.Node], peer.URL)
	}
	return out
}

func checkMCPClients(clients []MCPClient) error {
	seen := map[string]bool{}
	for _, c := range clients {
		reviewGemini := c.ID == "gemini" && c.AllowRegistration && c.SecretSHA256 == ""
		if len(c.RedirectURIs) == 0 && !reviewGemini {
			return errs.New(errs.InvalidInput, "oauth_redirect_uri_required", "客户端需要至少一个精确回调")
		}
		for _, uri := range c.RedirectURIs {
			u, err := url.Parse(uri)
			if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.Contains(uri, "*") ||
				(u.Scheme != "https" && (u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback())) {
				return errs.New(errs.InvalidInput, "oauth_redirect_uri_invalid", "客户端回调需要精确 HTTPS 地址，测试可用回环 HTTP")
			}
		}
		if c.ID == "" || c.ID != strings.TrimSpace(c.ID) || strings.ContainsAny(c.ID, " \r\n\t:") || seen[c.ID] {
			return errs.New(errs.InvalidInput, "oauth_client_invalid", "客户端 ID 需要非空且唯一")
		}
		seen[c.ID] = true
		if c.SecretSHA256 != "" {
			raw, err := hex.DecodeString(c.SecretSHA256)
			if err != nil || len(raw) != 32 {
				return errs.New(errs.InvalidInput, "oauth_client_hash_invalid", "客户端密钥需要 SHA-256 的十六进制摘要")
			}
		}
	}
	return nil
}
