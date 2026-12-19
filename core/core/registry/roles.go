package registry

import (
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/roles/agentenv"
	"github.com/wqfc09/unimi/core/contract/roles/model"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
	"github.com/wqfc09/unimi/core/contract/roles/reviewer"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
	"github.com/wqfc09/unimi/core/contract/roles/sandbox"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	"github.com/wqfc09/unimi/core/contract/roles/source"
	"github.com/wqfc09/unimi/core/contract/roles/transport"
)

func knownRole(name string) bool {
	switch name {
	case "source.access", "snapshot.store", "secret.backend", "agent.runtime", "policy.reviewer", "model.endpoint", "agent.env", "sandbox.backend", "transport", replica.Role:
		return true
	}
	return false
}

func implementsRole(name string, impl any) bool {
	if impl == nil {
		return false
	}
	switch name {
	case "source.access":
		_, ok := impl.(source.Source)
		return ok
	case "snapshot.store":
		_, ok := impl.(snapshot.Store)
		return ok
	case "secret.backend":
		_, ok := impl.(secret.Backend)
		return ok
	case "agent.runtime":
		_, ok := impl.(runtime.Runtime)
		return ok
	case "policy.reviewer":
		_, ok := impl.(reviewer.Reviewer)
		return ok
	case "model.endpoint":
		_, ok := impl.(model.Endpoints)
		return ok
	case "agent.env":
		_, ok := impl.(agentenv.Env)
		return ok
	case "sandbox.backend":
		_, ok := impl.(sandbox.Backend)
		return ok
	case transport.Role:
		_, ok := impl.(transport.Transport)
		return ok
	case replica.Role:
		_, ok := impl.(replica.Materializer)
		return ok
	}
	return false
}

func (r *Registry) roleRefs(name, version string) ([]host.RoleRef, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var refs []host.RoleRef
	for _, id := range r.order {
		item := r.loaded[id]
		if item == nil {
			continue
		}
		if provision, ok := item.host.manifest.Provides[name]; ok && provision.Version == version {
			refs = append(refs, host.RoleRef{Provider: id, Impl: item.host.roles[name]})
		}
	}
	if len(refs) == 0 {
		return nil, errs.New(errs.Precondition, "role_unavailable", "角色没有就绪提供者").With("role", name)
	}
	return refs, nil
}

func (h *pluginHost) roleVersion(name string) (string, error) {
	if version, ok := h.manifest.Requires[name]; ok {
		return version, nil
	}
	if version, ok := h.manifest.Optional[name]; ok {
		return version, nil
	}
	if provision, ok := h.manifest.Provides[name]; ok {
		return provision.Version, nil
	}
	return "", errs.New(errs.PermissionDenied, "role_not_declared", "插件没有声明访问该角色").With("role", name)
}

func (h *pluginHost) Role(name string) (any, error) {
	if name == secret.Role {
		return nil, errs.New(errs.PermissionDenied, "secret_role_private", "秘密后端只能通过 Secrets 读取已声明引用")
	}
	return h.role(name)
}

func (h *pluginHost) role(name string) (any, error) {
	version, err := h.roleVersion(name)
	if err != nil {
		return nil, err
	}
	refs, err := h.registry.roleRefs(name, version)
	if err != nil {
		return nil, err
	}
	if selected, ok := h.registry.options.RoleProviders[name]; ok {
		for _, ref := range refs {
			if ref.Provider == selected {
				return ref.Impl, nil
			}
		}
		return nil, errs.New(errs.Precondition, "role_provider_missing", "配置指定的角色提供者没有就绪")
	}
	if len(refs) != 1 {
		return nil, errs.New(errs.Precondition, "role_provider_ambiguous", "多个角色提供者需要配置选择")
	}
	return refs[0].Impl, nil
}

func (h *pluginHost) Roles(name string) ([]host.RoleRef, error) {
	if name == secret.Role {
		return nil, errs.New(errs.PermissionDenied, "secret_role_private", "秘密后端只能通过 Secrets 读取已声明引用")
	}
	version, err := h.roleVersion(name)
	if err != nil {
		return nil, err
	}
	refs, err := h.registry.roleRefs(name, version)
	if err != nil {
		return nil, errs.New(errs.NotFound, "role_not_found", "角色没有就绪提供者").With("role", name)
	}
	return refs, nil
}
