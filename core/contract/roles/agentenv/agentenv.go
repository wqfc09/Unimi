// Package agentenv 定义 agent.env@1 角色；此包不包含实现。
package agentenv

import (
	"context"

	"github.com/wqfc09/unimi/core/contract/roles/runtime"
)

// Role 是 Manifest 中的角色名称。
const Role = "agent.env"

// Version 是角色主版本。
const Version = "1"

// Env 为运行生成只读环境清单并回收临时资源。
type Env interface {
	// Compose 生成运行清单；驱动或配置不可用返回 precondition 或 unavailable。
	Compose(ctx context.Context, req ComposeRequest) (EnvSpec, error)
	// Release 作废令牌并回收配置目录；依赖故障返回 unavailable。
	Release(ctx context.Context, run string) error // 作废令牌、回收只读配置目录
}

// ComposeRequest 指定身份、驱动、路由与可用 Workspace。
type ComposeRequest struct {
	Run        string   `json:"run"`      // thr_
	Identity   string   `json:"identity"` // agt_
	Node       string   `json:"node"`
	Driver     string   `json:"driver"` // "claude" | "codex" | "opencode" | "pi"
	Route      string   `json:"route"`  // 路由组或 "default"
	Workspaces []string `json:"workspaces"`
}

// EnvSpec 是配置、MCP、Skill、Hook 与环境变量的运行清单。
type EnvSpec struct {
	EnvVersion string            `json:"env_version"` // 环境包版本
	Home       string            `json:"home"`        // 本次运行的私有 Home，由 Runtime 直接绑定
	Paths      []PathSpec        `json:"paths"`       // Runtime 需要看到的目录及其权限模式
	Driver     DriverConfig      `json:"driver"`      // 驱动配置文件与环境变量（不含明文秘密，只含临时令牌）
	MCP        []MCPServer       `json:"mcp"`         // 第一项永远是本线程专用的 Unimi 入口
	Skills     []string          `json:"skills"`      // 放进只读 Skill 目录的 Skill ID
	Hooks      []string          `json:"hooks"`       // 如 "path_check"
	Env        map[string]string `json:"env"`         // UNIMI_WS_ROOT 由 sandbox 在建墙后补上
	Hash       string            `json:"hash"`        // 清单哈希，记入运行记录
}

// PathMode 是 Runtime 挂载目录时使用的权限模式。
type PathMode string

const (
	PathReadOnly  PathMode = "read_only"
	PathReadWrite PathMode = "read_write"
)

// PathSpec 由环境提供者声明，Core 不需要知道任何 SDK 的目录命名。
type PathSpec struct {
	Path string   `json:"path"`
	Mode PathMode `json:"mode"`
}

// DriverConfig 是写入只读目录的驱动配置与临时令牌环境，不得写日志。
type DriverConfig struct {
	Files map[string]string `json:"files"`
	Env   map[string]string `json:"env"`
}

// MCPServer 与运行时使用同一种服务器描述。
type MCPServer = runtime.MCPServer
