package main

import (
	"strings"
	"testing"

	"github.com/egoist/mygo"
)

func TestWSLReadOnlyMenu(t *testing.T) {
	var inspect func([]*mygo.MenuItem) string
	inspect = func(items []*mygo.MenuItem) string {
		var text string
		for _, item := range items {
			if item.Click != nil || strings.ContainsAny(item.Label, "\t\r\n") {
				t.Fatalf("状态行应只读且保持单行 %q", item.Label)
			}
			text += item.Label + "\n" + inspect(item.Submenu)
		}
		return text
	}
	data := []byte(`{"data":{"node":"node_local","default_server":"node_hk","devices":[{"node":"node_local","home_site":"上海"}],"peers":[{"node":"node_hk","label":"A&B","online":true,"route":"lan","network":{"interface":"en0","egress":"unknown"},"latency_ms":0,"status":"ready","workspaces":[{"workspace":"ws_docs","label":"长名称\n第二行","kind":"git","root":"unimi://hk/docs"}]}]}}`)
	s, msg := decodeWSL(data)
	got := inspect(rows(s, msg))
	for _, want := range []string{"上海  →  A&&B", "长名称 第二行", "只读", "Git", "局域网", "0 ms", "en0", "出口  未知"} {
		if !strings.Contains(got, want) {
			t.Fatalf("缺少 %s: %s", want, got)
		}
	}
	for _, state := range []string{"offline", "denied", "unavailable"} {
		s.Peers[0].Status = state
		s.Peers[0].Online = state != "offline"
		if text := inspect(rows(s, "")); strings.Contains(text, "ws_docs") || strings.Contains(text, "unimi://") {
			t.Fatal(text)
		}
	}
	if text := inspect(rows(decodeWSL([]byte(`{"data":{"node":"old"},"error":{"message":"private"}}`)))); text != "WSL 状态数据无效\n" {
		t.Fatal(text)
	}
}

func TestWSLPairHeader(t *testing.T) {
	s := status{Node: "node_wsl", Devices: []device{{Node: "node_wsl", HomeSite: "LAN"}}}
	if got := rows(s, "")[0].Label; got != "LAN" {
		t.Fatal(got)
	}
	for state, icon := range map[string]string{"ready": "online", "denied": "warning", "offline": "offline"} {
		s.Peers = []peer{{Node: "node_mac", Label: "Mac", Online: state != "offline", Status: state}}
		header := rows(s, "")[0]
		if header.Label != "LAN  ·  Mac" || header.Icon != icons[icon] {
			t.Fatalf("%s: %s", state, header.Label)
		}
	}
}
