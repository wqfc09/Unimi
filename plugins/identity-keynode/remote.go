package keynode

import (
	"context"
	"sync"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
)

type secretFetcher func(context.Context, string, string) ([]byte, error)

// RemoteModule 通过应用提供的节点传输代理读取主节点秘密，不保存秘密副本。
type RemoteModule struct {
	mu     sync.RWMutex
	fetch  secretFetcher
	host   host.Host
	closed bool
}

var _ host.Module = (*RemoteModule)(nil)
var _ secret.Backend = (*RemoteModule)(nil)

func NewRemote(fetch func(context.Context, string, string) ([]byte, error)) (*RemoteModule, error) {
	if fetch == nil {
		return nil, errs.New(errs.InvalidInput, "remote_secret_fetch_required", "远端秘密后端需要应用提供读取传输")
	}
	return &RemoteModule{fetch: fetch}, nil
}

func (*RemoteModule) Manifest() manifest.Manifest {
	return manifest.Manifest{ID: "keynode-client", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: manifest.CategorySecurity, Tier: manifest.TierL2,
		Provides: map[string]manifest.Provision{secret.Role: {Version: secret.Version}}, Platforms: []string{"darwin", "linux"}}
}

func (m *RemoteModule) Provision(ctx context.Context, h host.Host) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.host != nil {
		return errs.New(errs.Precondition, "remote_secret_already_initialized", "远端秘密后端已初始化或关闭")
	}
	if err := h.ProvideRole(secret.Role, secret.Backend(m)); err != nil {
		return err
	}
	m.host = h
	return nil
}

func (m *RemoteModule) Get(ctx context.Context, ref string) ([]byte, error) {
	m.mu.RLock()
	h, fetch, closed := m.host, m.fetch, m.closed
	m.mu.RUnlock()
	if closed || h == nil {
		return nil, errs.New(errs.Unavailable, "remote_secret_backend_unavailable", "远端秘密后端尚未就绪")
	}
	principal, err := h.Principal(ctx)
	if err != nil {
		if errs.Normalize(err).Reason == "principal_required" {
			return nil, errs.Wrap(err, errs.Unavailable, "remote_secret_principal_unavailable", "当前调用上下文没有可确认的秘密请求主体")
		}
		return nil, err
	}
	return fetch(ctx, principal, ref)
}

func (*RemoteModule) Set(context.Context, string, []byte) error {
	return errs.New(errs.PermissionDenied, "remote_secret_backend_read_only", "普通节点只能读取获准的远端秘密")
}

func (*RemoteModule) Delete(context.Context, string) error {
	return errs.New(errs.PermissionDenied, "remote_secret_backend_read_only", "普通节点只能读取获准的远端秘密")
}

func (*RemoteModule) List(context.Context, string) ([]string, error) {
	return nil, errs.New(errs.PermissionDenied, "remote_secret_backend_read_only", "普通节点不能列举主节点秘密")
}

func (m *RemoteModule) Capabilities() []host.Capability {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed || m.host == nil {
		return []host.Capability{{Name: secret.Role, Ready: false, Reason: "remote_secret_backend_unavailable"}}
	}
	return []host.Capability{{Name: secret.Role, Ready: true}, {Name: "secret.backend.read_only", Ready: true}}
}

func (m *RemoteModule) Close(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	m.host = nil
	return nil
}
