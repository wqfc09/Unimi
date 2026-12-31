package config

import (
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
)

// Topology 只描述管理者登记的设备位置，不参与身份验证或权限决策。
type Topology struct {
	DefaultServer string   `json:"default_server" toml:"default_server"`
	Devices       []Device `json:"devices" toml:"devices"`
}

type Device struct {
	Node           string `json:"node" toml:"node"`
	Role           string `json:"role" toml:"role"`
	HomeSite       string `json:"home_site" toml:"home_site"`
	CurrentNetwork string `json:"current_network" toml:"current_network"`
	Mobile         bool   `json:"mobile" toml:"mobile"`
}

func (t Topology) check() error {
	roles := map[string]string{}
	for _, d := range t.Devices {
		if kind, _, err := ids.Parse(d.Node); err != nil || kind != ids.KindNode || roles[d.Node] != "" {
			return errs.New(errs.InvalidInput, "invalid_device_node", "设备需要唯一的 node_ 标识")
		}
		switch d.Role {
		case "server", "worker", "client":
		default:
			return errs.New(errs.InvalidInput, "invalid_device_role", "设备角色须为 server、worker 或 client")
		}
		if d.HomeSite == "" || strings.TrimSpace(d.HomeSite) != d.HomeSite || strings.TrimSpace(d.CurrentNetwork) != d.CurrentNetwork {
			return errs.New(errs.InvalidInput, "invalid_device_site", "常驻站点必填，站点和当前网络不能带首尾空白")
		}
		roles[d.Node] = d.Role
	}
	if t.DefaultServer != "" && roles[t.DefaultServer] != "server" {
		return errs.New(errs.InvalidInput, "invalid_default_server", "默认服务端须为已登记的 server 设备")
	}
	return nil
}
