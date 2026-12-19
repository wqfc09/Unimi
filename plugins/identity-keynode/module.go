package keynode

import (
	"context"
	"path/filepath"
	"sync"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
)

var _ secret.Backend = (*Vault)(nil)

// Module 只打开已经初始化的本地密钥库，不自动生成或替换恢复材料。
type Module struct {
	mu     sync.Mutex
	dir    string
	vault  *Vault
	closed bool
}

func New(dir string) (*Module, error) {
	if !filepath.IsAbs(dir) {
		return nil, errs.New(errs.InvalidInput, "vault_path_required", "密钥库需要明确绝对路径")
	}
	return &Module{dir: dir}, nil
}

func (*Module) Manifest() manifest.Manifest {
	return manifest.Manifest{ID: "keynode", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: manifest.CategorySecurity, Tier: manifest.TierL2,
		Provides: map[string]manifest.Provision{secret.Role: {Version: secret.Version}}, Platforms: []string{"darwin", "linux"}}
}

func (m *Module) Provision(ctx context.Context, h host.Host) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.closed || m.vault != nil {
		return errs.New(errs.Precondition, "keynode_already_initialized", "密钥节点组件已初始化或关闭")
	}
	v, err := Open(m.dir)
	if err != nil {
		return err
	}
	if err := h.ProvideRole(secret.Role, v); err != nil {
		_ = v.Close()
		return err
	}
	m.vault = v
	return nil
}

func (m *Module) Capabilities() []host.Capability {
	m.mu.Lock()
	defer m.mu.Unlock()
	capability := host.Capability{Name: secret.Role, Ready: m.vault != nil && !m.closed}
	if !capability.Ready {
		capability.Reason = "vault_not_open"
	}
	return []host.Capability{capability}
}

func (m *Module) Close(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	if m.vault != nil {
		return m.vault.Close()
	}
	return nil
}

// LocalStore 仅供受信任的应用装配层接入本地管理和专用网络入口。
// 插件获得的Host不暴露Module，普通插件仍只能读取Manifest声明的引用。
func (m *Module) LocalStore() (*Vault, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.vault == nil {
		return nil, errs.New(errs.Unavailable, "vault_not_open", "密钥库未打开")
	}
	return m.vault, nil
}
