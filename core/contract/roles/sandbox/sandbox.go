// Package sandbox 定义 sandbox.backend@1 角色；此包不包含实现。
package sandbox

import (
	"context"
	"time"
)

// Role 是 Manifest 中的角色名称。
const Role = "sandbox.backend"

// Version 是角色主版本。
const Version = "1"

// Backend 启动、停止并观察原生沙箱。
type Backend interface {
	// Kind 返回沙箱实现类型。
	Kind() string // "seatbelt" | "bwrap" | "container"
	// Probe 无副作用探测本机能力；探测依赖失败返回 unavailable。
	Probe(ctx context.Context) (Status, error) // 本机是否可用；无副作用
	// Create 启动沙箱守护进程；前提不足返回 precondition。
	Create(ctx context.Context, spec Spec) (Handle, error) // 启动 unimi-sandbox，返回守护进程信息
	// Start 启动沙箱内进程；沙箱已退出返回 precondition。
	Start(ctx context.Context, h Handle, argv []string, env map[string]string) (ProcRef, error)
	// Stop 请求结束整个进程树；超时结果无法确认时返回 unknown_outcome。
	Stop(ctx context.Context, h Handle, grace time.Duration) error // 结束整棵进程树
	// Inspect 观察实际进程树；无法查询返回 unavailable。
	Inspect(ctx context.Context, h Handle) (Observed, error) // 对账：守护进程与进程树是否还在
}

// Spec 描述本机路径视图、网络与资源限制。
type Spec struct {
	View      View     `json:"view"`    // 本机视图：各层路径与权限（agents-sandbox.md"本机视图"）
	Network   NetSpec  `json:"network"` // policy + allow 清单 + 代理地址
	Limits    Limits   `json:"limits"`
	PathCheck []string `json:"path_check"` // 路径检查前缀
}

// Status 是无副作用探测得到的可用性。
type Status struct {
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
}

// View 是允许沙箱观察的本机路径集合，其余路径由后端隔离。
type View struct {
	ReadOnly  []string `json:"read_only"`
	ReadWrite []string `json:"read_write"`
	Hidden    []string `json:"hidden"`
	Workdir   string   `json:"workdir"`
}

// NetSpec 规定出网策略、允许目标与本机出网代理。
type NetSpec struct {
	Policy string   `json:"policy"`
	Allow  []string `json:"allow"`
	Proxy  string   `json:"proxy"`
}

// Limits 规定内存字节数、进程数与 CPU 时间秒数；零值代表未设置。
type Limits struct {
	MemoryBytes int64 `json:"memory_bytes"`
	Processes   int   `json:"processes"`
	CPUSeconds  int64 `json:"cpu_seconds"`
}

// Handle 是守护进程与沙箱的稳定引用。
type Handle struct {
	ID     string `json:"id"`
	PID    int    `json:"pid"`
	Socket string `json:"socket"`
}

// ProcRef 标识沙箱内启动的一个进程。
type ProcRef struct {
	PID int `json:"pid"`
}

// Observed 是对账时看到的守护进程与进程树状态。
type Observed struct {
	Alive     bool      `json:"alive"`
	Processes []ProcRef `json:"processes"`
}
