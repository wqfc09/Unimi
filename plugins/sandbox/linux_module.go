package sandbox

import (
	"context"
	"sync"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

// LinuxModule 由可信组装入口注册已配置的 Linux 后端，不创建系统服务或父 cgroup。
type LinuxModule struct {
	mu          sync.Mutex
	backend     *LinuxBackend
	provisioned bool
	closed      bool
}

var _ host.Module = (*LinuxModule)(nil)

func NewLinuxModule(cfg LinuxSupervisorConfig) *LinuxModule {
	return &LinuxModule{backend: NewLinuxBackend(cfg)}
}

func (*LinuxModule) Manifest() manifest.Manifest {
	return manifest.Manifest{ID: "sandbox", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: manifest.CategoryRuntime, Tier: manifest.TierL2,
		Provides: map[string]manifest.Provision{role.Role: {Version: role.Version}}, Platforms: []string{"linux"}}
}

func (m *LinuxModule) Provision(ctx context.Context, h host.Host) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.provisioned {
		return errs.New(errs.Precondition, "sandbox_module_initialized", "Linux 沙箱模块已登记或关闭")
	}
	if _, err := m.backend.Probe(ctx); err != nil {
		return err
	}
	if err := h.ProvideRole(role.Role, m.backend); err != nil {
		return err
	}
	m.provisioned = true
	return nil
}

func (m *LinuxModule) Capabilities() []host.Capability {
	m.mu.Lock()
	defer m.mu.Unlock()
	status := role.Status{Reason: "sandbox_module_not_provisioned"}
	if m.provisioned && !m.closed {
		status, _ = m.backend.Probe(context.Background())
	}
	return []host.Capability{{Name: role.Role, Ready: status.Ready, Reason: status.Reason}}
}

// Close 只关闭模块生命周期；独立监督器继续存活，由可信调用方按 Handle 对账。
func (m *LinuxModule) Close(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}
