package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo"
)

func menuText(items []*mygo.MenuItem) string {
	var out string
	for _, item := range items {
		out += item.Label + "\n" + item.Subtitle + "\n" + item.Badge + "\n" + menuText(item.Submenu)
	}
	return out
}

func TestStatusMenu(t *testing.T) {
	base := filepath.Join(t.TempDir(), "Demo Base")
	bin := filepath.Join(base, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
[ "$#" = 4 ] && [ "$1" = "--home" ] && [ "$2" = "$PWD/Home" ] && [ "$3" = invoke ] && [ "$4" = local.status ] || exit 2
test -s response && cat response
`
	if err := os.WriteFile(filepath.Join(bin, "unimi"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		response string
		want     []string
	}{
		{`{"data":{"node":"mac","peers":[{"node":"lab","online":true,"status":"ready","workspaces":[{"workspace":"docs","root":"/demo","writable":true}]},{"node":"edge","status":"offline","last_seen":"2026-11-03T12:34:56Z"}]}}`, []string{"远端  1/2 在线", "lab", "docs", "类型未知  ·  可写", "/demo", "离线", "上次联络"}},
		{`{"data":{"node":"mac","connected":["edge"]}}`, []string{"已连接  edge"}},
		{"", []string{"本机后端离线"}},
	} {
		if err := os.WriteFile(filepath.Join(base, "response"), []byte(tc.response), 0600); err != nil {
			t.Fatal(err)
		}
		menu := menuText((actions{}).rows(readStatus(t.Context(), base)))
		for _, want := range tc.want {
			if !strings.Contains(menu, want) {
				t.Errorf("菜单缺少 %q: %s", want, menu)
			}
		}
	}
}

func TestConnectionActions(t *testing.T) {
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
[ "$#" = 5 ] && [ "$1" = "--home" ] && [ "$2" = "$PWD/Home" ] && [ "$3" = invoke ] && [ "$4" = local.connect ] || exit 2
case "$5" in
'{"node":"node_lab"}') echo '{"data":{"node":"node_lab","online":true}}';;
'{"node":"node_edge"}') echo '{"error":{"reason":"node_tls_pin_mismatch","message":"secret"}}'; exit 1;;
*) exit 2;;
esac
`
	if err := os.WriteFile(filepath.Join(base, "bin", "unimi"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var results []string
	a := actions{start: func(node string) { results = append(results, connect(t.Context(), base, node)) }}
	zero := uint64(0)
	items := a.rows(status{Peers: []peer{
		{Node: "node_lab", Online: true, Status: "ready", Managed: true, Route: "lan", LatencyMS: &zero},
		{Node: "node_edge", Managed: true, Route: "proxy"},
		{Node: "node_other", LastError: "sensitive"},
	}}, "")
	menu := menuText(items)
	for _, item := range items[0].Submenu {
		if len(item.Submenu) > 0 && item.Submenu[0].Click != nil {
			item.Submenu[0].Click(item.Submenu[0], nil)
		}
	}
	if len(results) != 2 || results[0] != "" || results[1] != "节点证书不匹配" {
		t.Fatal(results)
	}
	if !strings.Contains(menu, "活动线路  局域网") || !strings.Contains(menu, "目录查询  0 ms") || strings.Contains(menu, "1 ms") || strings.Contains(menu, "sensitive") || !strings.Contains(menu, "检查线路") {
		t.Fatal(menu)
	}
}

func TestWorkspacePreviewAndRevocation(t *testing.T) {
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
[ "$4" = fs.list ] && [ "$5" = '{"path":"unimi://lab/data"}' ] && [ "$6" = --target ] && [ "$7" = node_lab ] || exit 2
echo '{"data":[{"path":"data/visible","is_dir":true}]}'
`
	if err := os.WriteFile(filepath.Join(base, "bin", "unimi"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	w := workspace{Workspace: "ws_remote", Label: strings.Repeat("超长名称", 20), Root: "unimi://lab/data", Kind: "hybrid"}
	s := status{Node: "mac", DefaultServer: "node_lab", Devices: []device{{Node: "mac", HomeSite: "上海", CurrentNetwork: "Guest"}, {Node: "node_lab", HomeSite: "香港", Role: "server"}}, Peers: []peer{{Node: "node_lab", Online: true, Managed: true, Status: "ready", Route: "lan", Network: &network{Interface: "en0", Egress: "unknown"}, Workspaces: []workspace{w}}}}
	a := actions{}
	a.open = func(target string, w workspace) {
		entries, msg := listRoot(t.Context(), base, target, w.Root)
		a.preview = &preview{target: target, workspace: w, entries: entries, message: msg}
	}
	for _, item := range a.rows(s, "") {
		if strings.Contains(item.Label, "…") {
			item.Submenu[0].Click(item.Submenu[0], nil)
		}
		if strings.Contains(item.Label, w.Root) || len([]rune(item.Label)) > 30 {
			t.Fatal(item.Label)
		}
	}
	menu := menuText(a.rows(s, ""))
	for _, value := range []string{"visible/", "混合", "只读", "当前网络  Guest", "常驻站点  上海", "香港", "网卡  en0", "出口  未知", "默认服务端  node_lab"} {
		if !strings.Contains(menu, value) {
			t.Fatalf("缺少 %s: %s", value, menu)
		}
	}
	for _, state := range []string{"denied", "offline", "unavailable", "ready"} {
		s.Peers[0].Status = state
		s.Peers[0].Online = state != "offline"
		if state == "ready" {
			s.Peers[0].Workspaces = nil
		}
		got := menuText(a.rows(s, ""))
		if s.visible("node_lab", w) || strings.Contains(got, "visible/") || strings.Contains(got, w.Root) {
			t.Fatal(got)
		}
	}
}

func TestCompactMenu(t *testing.T) {
	s := status{Node: "node_a", DefaultServer: "node_b", Devices: []device{{Node: "node_a", HomeSite: "上海"}},
		Workspaces: []workspace{{Label: "笔记", Kind: "plain"}, {Label: "影像", Kind: "hybrid"}},
		Peers:      []peer{{Node: "node_b", Label: "香港", Managed: true, Online: true, Status: "ready", Workspaces: []workspace{{Label: "源码", Kind: "git"}}}}}
	var clicked string
	a := actions{start: func(id string) { clicked = id }}
	items := a.menu(s, "", func() { clicked = "refresh" }, func() { clicked = "quit" })
	var rows []*mygo.MenuItem
	for _, item := range items {
		if item.Type == mygo.MenuItemSeparator {
			continue
		}
		if item.Subtitle != "" || item.Badge != "" || item.Icon == nil {
			t.Fatalf("首层应为图标与单行文字: %q", item.Label)
		}
		rows = append(rows, item)
	}
	if len(rows) != 6 || rows[0].Label != "上海  →  香港" || rows[0].Icon != readyIcon || rows[1].Icon != folderIcon || rows[2].Icon != hybridIcon || rows[3].Icon != gitIcon {
		t.Fatal(menuText(items))
	}
	for _, test := range []struct {
		item *mygo.MenuItem
		want string
	}{{rows[0].Submenu[0], "node_b"}, {rows[4], "refresh"}, {rows[5], "quit"}} {
		test.item.Click(test.item, nil)
		if clicked != test.want {
			t.Fatal(clicked)
		}
	}
	s.Peers[0].Online = false
	if got := a.rows(s, ""); got[0].Icon != offlineIcon || strings.Contains(menuText(got), "源码") {
		t.Fatal(menuText(got))
	}
}
