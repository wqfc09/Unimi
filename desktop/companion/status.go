package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

type workspace struct {
	Workspace, Label, Root, Kind string
	Writable                     bool
}

type device struct {
	Node, Role     string
	HomeSite       string `json:"home_site"`
	CurrentNetwork string `json:"current_network"`
	Mobile         bool
}

type network struct {
	Interface, Target, Proxy, Egress string
	LocalAddress                     string `json:"local_address"`
}

type peer struct {
	Network             *network
	Node, Label, Status string
	Online, Managed     bool
	Route               string
	LatencyMS           *uint64   `json:"latency_ms"`
	LastError           string    `json:"last_error"`
	LastSeen            time.Time `json:"last_seen"`
	Workspaces          []workspace
}

type status struct {
	DefaultServer string `json:"default_server"`
	Devices       []device
	Node          string
	Workspaces    []workspace
	Connected     []string
	Peers         []peer
}

func readStatus(ctx context.Context, base string) (status, string) {
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(base, "bin", "unimi"), "--home", filepath.Join(base, "Home"), "invoke", "local.status")
	cmd.Dir = base
	out, err := cmd.Output()
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return status{}, "查询超时"
	case errors.Is(err, os.ErrNotExist):
		return status{}, "未找到本机客户端"
	case err != nil:
		return status{}, "本机后端离线或不可用"
	}
	var result struct{ Data status }
	if json.Unmarshal(out, &result) != nil || result.Data.Node == "" {
		return status{}, "状态数据无效"
	}
	return result.Data, ""
}

func failure(reason string) string {
	switch reason {
	case "peer_route_missing":
		return "未配置线路"
	case "reverse_peer_offline":
		return "反向节点离线"
	case "node_tls_pin_mismatch":
		return "节点证书不匹配"
	case "traffic_route_unavailable":
		return "线路不允许此类流量"
	case "lan_interface_mismatch":
		return "当前网卡与目标不在同一局域网"
	case "route_unavailable", "lan_route_unavailable", "node_channel_lost", "channel_closed":
		return "线路不可用"
	case "timeout", "deadline_exceeded":
		return "连接超时"
	default:
		return "连接失败"
	}
}

func connect(ctx context.Context, base, node string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	payload, _ := json.Marshal(map[string]string{"node": node})
	cmd := exec.CommandContext(ctx, filepath.Join(base, "bin", "unimi"), "--home", filepath.Join(base, "Home"), "invoke", "local.connect", string(payload))
	cmd.Dir = base
	out, err := cmd.Output()
	if ctx.Err() == context.DeadlineExceeded {
		return "连接超时"
	}
	var result struct {
		Data  peer
		Error *struct{ Reason string }
	}
	if json.Unmarshal(out, &result) != nil {
		return "连接失败"
	}
	if result.Error != nil {
		return failure(result.Error.Reason)
	}
	if err != nil || result.Data.Node != node || !result.Data.Online {
		return failure(result.Data.LastError)
	}
	return ""
}

type entry struct {
	Path  string
	IsDir bool `json:"is_dir"`
}

// 目录地址由源节点解释，不能交给本机 Finder 或其他 URL 处理器。
func listRoot(ctx context.Context, base, target, root string) ([]entry, string) {
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	payload, _ := json.Marshal(map[string]string{"path": root})
	args := []string{"--home", filepath.Join(base, "Home"), "invoke", "fs.list", string(payload)}
	if target != "" {
		args = append(args, "--target", target)
	}
	cmd := exec.CommandContext(ctx, filepath.Join(base, "bin", "unimi"), args...)
	cmd.Dir = base
	out, err := cmd.Output()
	var result struct {
		Data  []entry
		Error *struct{ Code string }
	}
	if json.Unmarshal(out, &result) != nil {
		return nil, "目录不可用"
	}
	if result.Error != nil && result.Error.Code == "permission_denied" {
		return nil, "无访问权限"
	}
	if err != nil || result.Error != nil || result.Data == nil {
		return nil, "目录不可用"
	}
	return result.Data, ""
}
