package main

import (
	"cmp"
	"embed"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/egoist/mygo"
)

//go:embed icons/*.png
var artwork embed.FS

func iconData(name string) []byte {
	data, err := artwork.ReadFile("icons/" + name + ".png")
	if err != nil {
		panic(err)
	}
	return data
}

var icons = map[string]*mygo.MenuIcon{}

func init() {
	for _, name := range []string{"device", "refresh", "power", "plain", "git", "hybrid", "online", "offline", "warning"} {
		icon, err := mygo.NewMenuIcon(iconData(name), name == "device" || name == "refresh" || name == "power")
		if err != nil {
			panic(err)
		}
		icons[name] = icon
	}
}

func decodeWSL(out []byte) (status, string) {
	var reply struct {
		Data  status
		Error *struct{}
	}
	if json.Unmarshal(out, &reply) != nil || reply.Error != nil || reply.Data.Node == "" {
		return status{}, "WSL 状态数据无效"
	}
	return reply.Data, ""
}

func label(text string, limit int) string {
	r := []rune(strings.Join(strings.Fields(text), " "))
	if len(r) > limit {
		r = append(append(r[:limit-limit/3-1], '…'), r[len(r)-limit/3:]...)
	}
	// Windows 原生菜单把单个 & 解释成助记键。
	return strings.ReplaceAll(string(r), "&", "&&")
}

func detail(key, value string) *mygo.MenuItem {
	if value == "" || value == "unknown" {
		value = "未知"
	}
	return &mygo.MenuItem{Label: key + "  " + label(value, 36), Disabled: true}
}

func rows(s status, message string) []*mygo.MenuItem {
	if message != "" {
		symbol := "warning"
		if message == "正在查询 WSL…" {
			symbol = "refresh"
		}
		return []*mygo.MenuItem{{Label: message, Disabled: true, Icon: icons[symbol]}}
	}
	devices := map[string]device{}
	for _, d := range s.Devices {
		devices[d.Node] = d
	}
	local := devices[s.Node]
	server := cmp.Or(s.DefaultServer, "未设置")
	if s.DefaultServer == s.Node {
		server = "本机"
	}
	var nodes, dirs []*mygo.MenuItem
	add := func(source string, ws []workspace) {
		for _, w := range ws {
			kind := cmp.Or(map[string]string{"plain": "快照", "git": "Git", "hybrid": "混合"}[w.Kind], "类型未知")
			access := "只读"
			if w.Writable {
				access = "可写"
			}
			image := icons["plain"]
			if w.Kind == "git" || w.Kind == "hybrid" {
				image = icons[w.Kind]
			}
			dirs = append(dirs, &mygo.MenuItem{Label: label(cmp.Or(w.Label, w.Workspace), 18) + "  ·  " + access, Icon: image,
				Submenu: []*mygo.MenuItem{detail("来源", source), detail("类型", kind), detail("工作区", w.Workspace), detail("地址", w.Root)}})
		}
	}
	add("本机", s.Workspaces)
	for _, p := range s.Peers {
		name := cmp.Or(p.Label, p.Node)
		if p.Node == s.DefaultServer {
			server = name
		}
		d := devices[p.Node]
		details := []*mygo.MenuItem{detail("节点", p.Node), detail("常驻站点", d.HomeSite), detail("当前网络", d.CurrentNetwork)}
		state, symbol := "离线", "offline"
		if p.Online {
			route := cmp.Or(map[string]string{"direct": "直连", "lan": "局域网", "reverse": "回连", "proxy": "代理", "mesh": "网状网络"}[p.Route], "线路未知")
			details = append(details, detail("活动线路", route))
			state, symbol = "目录不可用", "warning"
			switch p.Status {
			case "denied":
				state = "拒绝访问"
			case "ready":
				state, symbol = route, "online"
				add(name, p.Workspaces)
				if p.LatencyMS != nil {
					details = append(details, detail("目录查询", fmt.Sprintf("%d ms", *p.LatencyMS)))
				}
			}
			if n := p.Network; n != nil {
				details = append(details, detail("网卡", n.Interface), detail("本地地址", n.LocalAddress), detail("目标", n.Target))
				if n.Proxy != "" {
					details = append(details, detail("代理", n.Proxy))
				}
				details = append(details, detail("出口", n.Egress))
			}
		}
		if p.LastError != "" {
			details = append(details, detail("原因", failure(p.LastError)))
		}
		nodes = append(nodes, &mygo.MenuItem{Label: label(name, 18) + "  ·  " + state, Icon: icons[symbol], Submenu: details})
	}
	if s.Peers == nil {
		for _, id := range s.Connected {
			nodes = append(nodes, detail("已连接", id))
		}
	}
	localRows := []*mygo.MenuItem{detail("本机", s.Node), detail("当前网络", local.CurrentNetwork), detail("默认服务端", server)}
	if len(nodes) > 0 {
		localRows = append(localRows, mygo.Separator())
		localRows = append(localRows, nodes...)
	}
	header := &mygo.MenuItem{Label: label(cmp.Or(local.HomeSite, "本机"), 12), Icon: icons["device"], Submenu: localRows}
	switch {
	case s.DefaultServer != "":
		header.Label += "  →  " + label(server, 15)
	case len(s.Peers) == 1:
		p := s.Peers[0]
		header.Label += "  ·  " + label(cmp.Or(p.Label, p.Node), 15)
		header.Icon = nodes[0].Icon
	case s.Peers == nil && len(s.Connected) == 1:
		header.Label += "  ·  " + label(s.Connected[0], 15)
		header.Icon = icons["online"]
	}
	items := []*mygo.MenuItem{header, mygo.Separator()}
	if len(dirs) == 0 {
		return append(items, &mygo.MenuItem{Label: "暂无可用工作区", Disabled: true})
	}
	items = append(items, dirs[:min(5, len(dirs))]...)
	if len(dirs) > 5 {
		items = append(items, &mygo.MenuItem{Label: "更多工作区", Submenu: dirs[5:]})
	}
	return items
}
