package sandbox

import (
	"context"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	"github.com/wqfc09/unimi/plugins/sandbox/egress"
)

// LinuxBackend 由可信装配层显式提供监督器路径与已委派的 cgroup 父级。
// Handle 可跨 Core 重启重附着；Backend 本身不持有进程或会话注册表。
type LinuxBackend struct{ config LinuxSupervisorConfig }

var _ role.Backend = (*LinuxBackend)(nil)

func NewLinuxBackend(cfg LinuxSupervisorConfig) *LinuxBackend {
	cfg.UnimiEndpoints = append([]egress.Endpoint(nil), cfg.UnimiEndpoints...)
	return &LinuxBackend{config: cfg}
}

func (*LinuxBackend) Kind() string { return "bwrap" }

// Probe 只观察配置与内核前提；实际安装隔离仍由 Start 路径逐项确认。
func (b *LinuxBackend) Probe(ctx context.Context) (role.Status, error) {
	if err := ctx.Err(); err != nil {
		return role.Status{Reason: "probe_cancelled"}, err
	}
	if err := probeConfiguredLinux(b.config); err != nil {
		return role.Status{Reason: errs.Normalize(err).Reason}, err
	}
	return role.Status{Ready: true}, nil
}

func (b *LinuxBackend) Create(ctx context.Context, spec role.Spec) (role.Handle, error) {
	if _, err := b.Probe(ctx); err != nil {
		return role.Handle{}, errs.Wrap(err, errs.Precondition, "linux_backend_not_ready", "Linux 沙箱配置前提尚未满足")
	}
	return CreateLinuxSupervisor(ctx, b.config, spec)
}

func (*LinuxBackend) Start(ctx context.Context, h role.Handle, argv []string, env map[string]string) (role.ProcRef, error) {
	return StartLinuxSupervisor(ctx, h, argv, env)
}

func (*LinuxBackend) Stop(ctx context.Context, h role.Handle, grace time.Duration) error {
	return StopLinuxSupervisor(ctx, h, grace)
}

func (*LinuxBackend) Inspect(ctx context.Context, h role.Handle) (role.Observed, error) {
	return InspectLinuxSupervisor(ctx, h)
}

// CloseHandle 仅供可信装配层在生命周期结束后回收监督器与空 cgroup。
// 私有运行目录及日志保留供对账；Core 退出不调用此方法。
func (*LinuxBackend) CloseHandle(ctx context.Context, h role.Handle) error {
	// close 请求在监督器串行循环中重新检查空组，避免查询与清理之间启动进程。
	return CloseLinuxSupervisor(ctx, h)
}
