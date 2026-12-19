package app

import (
	"context"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/registry"
)

// pluginCatalogDefinition exposes the frontend-safe registry projection while
// preserving plugin.list's legacy capability-only response.
func pluginCatalogDefinition(reg *registry.Registry) op.Def {
	return op.Def{
		Name: "plugin.catalog", Summary: "查询插件前端安全投影", Risk: op.RiskRead,
		Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch,
		Handler: func(context.Context, any, host.WorkHandle) (any, error) {
			return reg.PluginCatalog(), nil
		},
	}
}

// pluginCompositionDefinition exposes the read-only dependency/contribution
// graph separately from plugin.catalog so existing catalog clients keep their
// response shape unchanged.
func pluginCompositionDefinition(reg *registry.Registry) op.Def {
	return op.Def{
		Name: "plugin.composition", Summary: "查询插件依赖与贡献点投影", Risk: op.RiskRead,
		Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch,
		Handler: func(context.Context, any, host.WorkHandle) (any, error) {
			return reg.CompositionGraph(), nil
		},
	}
}
