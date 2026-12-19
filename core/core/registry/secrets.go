package registry

import (
	"context"
	"regexp"
	"slices"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
)

var secretRef = regexp.MustCompile(`^secret://[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)

func validateSecretRefs(m manifest.Manifest) error {
	seen := map[string]bool{}
	for _, ref := range m.SecretRefs {
		if !secretRef.MatchString(ref) {
			return errs.New(errs.InvalidInput, "invalid_secret_ref", "秘密声明需要精确 secret:// 引用，不能包含通配符或秘密值")
		}
		if seen[ref] {
			return errs.New(errs.Conflict, "duplicate_secret_ref", "秘密引用声明重复")
		}
		seen[ref] = true
	}
	if len(m.SecretRefs) > 0 {
		_, required := m.Requires[secret.Role]
		_, optional := m.Optional[secret.Role]
		_, provided := m.Provides[secret.Role]
		if !required && !optional && !provided {
			return errs.New(errs.InvalidInput, "secret_role_required", "秘密引用必须关联已声明的 secret.backend 角色")
		}
	}
	return nil
}

type pluginSecrets struct{ h *pluginHost }

func (s pluginSecrets) Get(ctx context.Context, ref string) ([]byte, error) {
	if !slices.Contains(s.h.manifest.SecretRefs, ref) {
		return nil, errs.New(errs.PermissionDenied, "secret_ref_not_declared", "插件没有声明该秘密引用")
	}
	backend, err := s.h.role(secret.Role)
	if err != nil {
		standard := errs.Normalize(err)
		if standard.Reason == "role_unavailable" || standard.Reason == "role_provider_missing" {
			return nil, errs.New(errs.Unavailable, "secret_backend_unavailable", "秘密后端没有就绪提供者")
		}
		return nil, err
	}
	return backend.(secret.Backend).Get(ctx, ref)
}
