package sandbox

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

// Capabilities 区分已实现的规则规划与尚未兑现的执行能力。
type Capabilities struct {
	SeatbeltRules     bool `json:"seatbelt_rules"`
	BubblewrapPlan    bool `json:"bubblewrap_plan"`
	DurableSupervisor bool `json:"durable_supervisor"`
	WholeTreeStop     bool `json:"whole_tree_stop"`
	ResourceLimits    bool `json:"resource_limits"`
	ProxyOnlyNetwork  bool `json:"proxy_only_network"`
	AgentExecution    bool `json:"agent_execution"`
}

// Implemented 返回实现状态，规则规划不代表目标操作系统已验收。
func Implemented() Capabilities {
	return Capabilities{SeatbeltRules: true, BubblewrapPlan: true}
}

// Evidence 只记录探测到的依赖，不把文件存在当作隔离已生效。
type Evidence struct {
	Platform         string `json:"platform"`
	Executable       string `json:"executable,omitempty"`
	UserNamespace    bool   `json:"user_namespace"`
	NetworkNamespace bool   `json:"network_namespace"`
	PIDNamespace     bool   `json:"pid_namespace"`
	CgroupV2         bool   `json:"cgroup_v2"`
	LandlockVerified bool   `json:"landlock_verified"`
	SeccompVerified  bool   `json:"seccomp_verified"`
}

// ProbeHost 只查询平台、可执行文件与内核接口；不启动命令、不建会话、不联网、不写文件。
func ProbeHost(ctx context.Context) (Evidence, error) {
	e := Evidence{Platform: runtime.GOOS}
	if err := ctx.Err(); err != nil {
		return e, err
	}
	switch runtime.GOOS {
	case "darwin":
		e.Executable = "/usr/bin/sandbox-exec"
	case "linux":
		e.UserNamespace = exists("/proc/self/ns/user")
		e.NetworkNamespace = exists("/proc/self/ns/net")
		e.PIDNamespace = exists("/proc/self/ns/pid")
		e.CgroupV2 = exists("/sys/fs/cgroup/cgroup.controllers")
		var err error
		e.Executable, err = exec.LookPath("bwrap")
		if err != nil {
			return e, errs.Wrap(err, errs.Unavailable, "bwrap_missing", "未找到 bubblewrap")
		}
	default:
		return e, errs.New(errs.Unavailable, "platform_unsupported", "原生规则组件仅支持 macOS 与 Linux")
	}
	info, err := os.Stat(e.Executable)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return e, errs.New(errs.Unavailable, "sandbox_executable_unavailable", "原生沙箱程序不可执行")
	}
	return e, nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Backend 是未配置的默认入口；可信装配层须显式选择配置后的平台后端。
type Backend struct{}

var _ role.Backend = (*Backend)(nil)

func (b *Backend) Kind() string {
	if runtime.GOOS == "linux" {
		return "bwrap"
	}
	return "seatbelt"
}

func (b *Backend) Probe(ctx context.Context) (role.Status, error) {
	if err := ctx.Err(); err != nil {
		return role.Status{Ready: false, Reason: "probe_cancelled"}, err
	}
	return role.Status{Ready: false, Reason: "trusted_assembly_missing"}, nil
}

func (b *Backend) Create(ctx context.Context, spec role.Spec) (role.Handle, error) {
	if _, err := validate(spec); err != nil {
		return role.Handle{}, err
	}
	if err := ctx.Err(); err != nil {
		return role.Handle{}, err
	}
	return role.Handle{}, blocked()
}

func (b *Backend) Start(context.Context, role.Handle, []string, map[string]string) (role.ProcRef, error) {
	return role.ProcRef{}, blocked()
}

func (b *Backend) Stop(context.Context, role.Handle, time.Duration) error {
	return blocked()
}

func (b *Backend) Inspect(context.Context, role.Handle) (role.Observed, error) {
	return role.Observed{}, errs.New(errs.Unavailable, "trusted_assembly_missing", "未配置可信平台后端，无法查询沙箱")
}

func blocked() error {
	return errs.New(errs.Precondition, "trusted_assembly_missing", "未配置可信平台后端，拒绝启动 Agent")
}
