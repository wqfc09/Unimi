package main

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/egoist/mygo"
)

type actions struct {
	pending map[string]bool
	errors  map[string]string
	start   func(string)
	open    func(string, workspace)
	preview *preview
}

type preview struct {
	target    string
	workspace workspace
	entries   []entry
	message   string
}

func (s status) visible(target string, w workspace) bool {
	if target == "" {
		return slices.Contains(s.Workspaces, w)
	}
	for _, p := range s.Peers {
		if p.Node == target {
			return p.Online && p.Status == "ready" && slices.Contains(p.Workspaces, w)
		}
	}
	return false
}

func short(value string, limit int) string {
	r := []rune(strings.Join(strings.Fields(value), " "))
	if len(r) > limit {
		return string(r[:limit-limit/3-1]) + "…" + string(r[len(r)-limit/3:])
	}
	return string(r)
}

func detail(label, value string) *mygo.MenuItem {
	return &mygo.MenuItem{Label: label + "  " + short(value, 32), ToolTip: value, Disabled: true}
}

func (a actions) directory(target, source string, w workspace) *mygo.MenuItem {
	if v := a.preview; v != nil && v.target == target && v.workspace == w && v.message == "无访问权限" {
		return &mygo.MenuItem{Label: "无访问权限", Icon: warningIcon, Disabled: true}
	}
	access := "只读"
	if w.Writable {
		access = "可写"
	}
	kind := cmp.Or(map[string]string{"plain": "快照", "git": "Git", "hybrid": "混合"}[w.Kind], "类型未知")
	title := cmp.Or(w.Label, w.Workspace)
	symbol := folderIcon
	switch w.Kind {
	case "git":
		symbol = gitIcon
	case "hybrid":
		symbol = hybridIcon
	}
	info := short(source, 15) + "  ·  " + kind + "  ·  " + access
	item := &mygo.MenuItem{Label: short(title, 14), ToolTip: title + " — " + info, Icon: symbol}
	item.Submenu = []*mygo.MenuItem{
		{Label: "打开根目录", Icon: folderIcon, Subtitle: info, Click: func(*mygo.MenuItem, *mygo.Window) { a.open(target, w) }},
		detail("地址", w.Root), detail("工作区", w.Workspace),
	}
	if v := a.preview; v != nil && v.target == target && v.workspace == w {
		item.Submenu = append(item.Submenu, mygo.Separator())
		if v.message != "" {
			if v.message == "正在读取…" {
				item.Badge = "…"
			} else {
				item.Icon = warningIcon
			}
			item.Submenu = append(item.Submenu, &mygo.MenuItem{Label: v.message, Disabled: true})
		} else {
			item.Submenu = append(item.Submenu, &mygo.MenuItem{Label: fmt.Sprintf("根目录  ·  %d 项", len(v.entries)), Disabled: true})
			for _, f := range v.entries[:min(len(v.entries), 20)] {
				name := path.Base(f.Path)
				if f.IsDir {
					name += "/"
				}
				item.Submenu = append(item.Submenu, &mygo.MenuItem{Label: short(name, 32), ToolTip: name, Disabled: true})
			}
			if len(v.entries) > 20 {
				item.Submenu = append(item.Submenu, &mygo.MenuItem{Label: "仅显示前 20 项", Disabled: true})
			}
		}
	}
	return item
}

func (a actions) menu(s status, message string, refresh, quit func()) []*mygo.MenuItem {
	return append(a.rows(s, message), mygo.Separator(),
		&mygo.MenuItem{Label: "刷新", Icon: refreshIcon, Click: func(*mygo.MenuItem, *mygo.Window) { refresh() }},
		&mygo.MenuItem{Label: "退出 Unimi", Icon: powerIcon, Click: func(*mygo.MenuItem, *mygo.Window) { quit() }},
	)
}

func (a actions) rows(s status, message string) []*mygo.MenuItem {
	if message != "" {
		symbol := warningIcon
		if message == "正在查询…" {
			symbol = refreshIcon
		}
		return []*mygo.MenuItem{{Label: message, Icon: symbol, Disabled: true}}
	}
	items := []*mygo.MenuItem{a.networkMenu(s), mygo.Separator()}
	var dirs []*mygo.MenuItem
	for _, w := range s.Workspaces {
		dirs = append(dirs, a.directory("", "本机", w))
	}
	for _, p := range s.Peers {
		if a.pending[p.Node] || !p.Online || p.Status != "ready" {
			continue
		}
		for _, w := range p.Workspaces {
			dirs = append(dirs, a.directory(p.Node, cmp.Or(p.Label, p.Node), w))
		}
	}
	if len(dirs) == 0 {
		return append(items, &mygo.MenuItem{Label: "暂无工作区", Icon: folderIcon, Disabled: true})
	}
	const limit = 4
	items = append(items, dirs[:min(len(dirs), limit)]...)
	if len(dirs) > limit {
		items = append(items, &mygo.MenuItem{Label: "更多工作区", Icon: moreIcon, Submenu: dirs[limit:]})
	}
	return items
}

func (a actions) networkMenu(s status) *mygo.MenuItem {
	devices := map[string]device{}
	for _, d := range s.Devices {
		devices[d.Node] = d
	}
	local := devices[s.Node]
	header := &mygo.MenuItem{Label: short(cmp.Or(local.HomeSite, "本机"), 9), Icon: deviceIcon}
	self := &mygo.MenuItem{Label: "本机", Icon: deviceIcon, Badge: short(local.CurrentNetwork, 10), Submenu: deviceDetails(s.Node, local)}
	peers := slices.Clone(s.Peers)
	slices.SortStableFunc(peers, func(x, y peer) int { return cmp.Compare(devices[x.Node].HomeSite, devices[y.Node].HomeSite) })
	var nodes []*mygo.MenuItem
	online := 0
	site := ""
	server := s.DefaultServer
	if server != "" && server == s.Node {
		server = "本机"
		header.Icon = readyIcon
	}
	for _, p := range peers {
		d := devices[p.Node]
		if p.Online {
			online++
		}
		group := cmp.Or(d.HomeSite, "其他")
		if group != site {
			site = group
			nodes = append(nodes, &mygo.MenuItem{Label: short(site, 18), Disabled: true, ToolTip: site})
		}
		node := a.node(p, d)
		if p.Node == s.DefaultServer {
			server = cmp.Or(p.Label, p.Node)
			header.Icon = node.Icon
			header.ToolTip = "默认服务端 · " + server + " · " + node.Badge
			if p.Managed {
				header.Submenu = append(header.Submenu, a.connectionAction(p), mygo.Separator())
			}
		}
		nodes = append(nodes, node)
	}
	if server != "" && s.DefaultServer != s.Node {
		header.Label += "  →  " + short(server, 12)
	}
	self.Submenu = append(self.Submenu, detail("默认服务端", cmp.Or(server, "未设置")))
	header.ToolTip = cmp.Or(header.ToolTip, "设备与线路")
	header.Submenu = append(header.Submenu, self)
	if len(peers) > 0 {
		self.Submenu = append(self.Submenu, detail("远端", fmt.Sprintf("%d/%d 在线", online, len(peers))))
		header.Submenu = append(header.Submenu, mygo.Separator())
		header.Submenu = append(header.Submenu, nodes...)
	} else if s.Peers == nil && len(s.Connected) > 0 {
		header.Submenu = append(header.Submenu, mygo.Separator())
		for _, node := range s.Connected {
			header.Submenu = append(header.Submenu, detail("已连接", node))
		}
	}
	return header
}

func deviceDetails(node string, d device) []*mygo.MenuItem {
	role := cmp.Or(map[string]string{"server": "服务端", "worker": "工作节点", "client": "客户端"}[d.Role], "角色未知")
	if d.Mobile {
		role += "  ·  移动设备"
	}
	return []*mygo.MenuItem{detail("节点", node), detail("角色", role), detail("常驻站点", cmp.Or(d.HomeSite, "未设置")), detail("当前网络", cmp.Or(d.CurrentNetwork, "未知"))}
}

func (a actions) node(p peer, d device) *mygo.MenuItem {
	state := "离线"
	symbol := offlineIcon
	details := deviceDetails(p.Node, d)
	if p.Online {
		route := cmp.Or(map[string]string{"direct": "直连", "lan": "局域网", "reverse": "回连", "proxy": "代理", "mesh": "网状网络"}[p.Route], "线路未知")
		symbol = warningIcon
		switch p.Status {
		case "denied":
			state = "无权限"
		case "ready":
			state = route
			symbol = readyIcon
		default:
			state = "目录不可用"
		}
		details = append(details, mygo.Separator(), detail("活动线路", route))
		if p.LatencyMS != nil && p.Status == "ready" {
			state = fmt.Sprintf("%d ms", *p.LatencyMS)
			details = append(details, detail("目录查询", state))
		}
		if n := p.Network; n != nil {
			known := func(value string) string {
				if value == "" || value == "unknown" {
					return "未知"
				}
				return value
			}
			details = append(details, detail("网卡", known(n.Interface)), detail("本地地址", known(n.LocalAddress)), detail("目标", known(n.Target)))
			if n.Proxy != "" {
				details = append(details, detail("代理", n.Proxy))
			}
			details = append(details, detail("出口", known(n.Egress)))
		}
	} else if !p.LastSeen.IsZero() {
		details = append(details, detail("上次联络", p.LastSeen.Local().Format("2006-01-02 15:04")))
	}
	reason := a.errors[p.Node]
	if reason == "" && p.LastError != "" {
		reason = failure(p.LastError)
	}
	if a.pending[p.Node] {
		state, reason = "处理中…", ""
		symbol = refreshIcon
	}
	if reason != "" {
		state = "异常"
		details = append(details, detail("原因", reason))
		symbol = warningIcon
	}
	if p.Managed {
		details = append([]*mygo.MenuItem{a.connectionAction(p), mygo.Separator()}, details...)
	}
	name := cmp.Or(p.Label, p.Node)
	return &mygo.MenuItem{Label: short(name, 23), ToolTip: name, Icon: symbol, Badge: state, Submenu: details}
}

func (a actions) connectionAction(p peer) *mygo.MenuItem {
	label := "连接"
	if p.Online {
		label = "检查线路"
	}
	return &mygo.MenuItem{Label: label, Icon: refreshIcon, Disabled: a.pending[p.Node], Click: func(*mygo.MenuItem, *mygo.Window) { a.start(p.Node) }}
}
