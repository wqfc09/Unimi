package authz

import (
	"context"

	"github.com/wqfc09/unimi/core/contract/base"
	"github.com/wqfc09/unimi/core/contract/op"
)

// Definitions 仅提供本机主人管理入口；处理函数再次检查可信入口身份。
func (d *Delegations) Definitions() []op.Def {
	return []op.Def{
		{Name: "authz.delegation.set", Summary: "设置节点代表某主体的机器默认或项目覆盖权限", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: DelegationSetInput{}, Output: DelegationRule{}, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
			return d.Set(ctx, args.(DelegationSetInput))
		}},
		{Name: "authz.delegation.reset", Summary: "删除委托规则；删除项目覆盖后恢复继承", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: DelegationTargetInput{}, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
			return nil, d.Reset(ctx, args.(DelegationTargetInput))
		}},
		{Name: "authz.delegation.list", Summary: "列出机器默认和项目显式委托规则", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: DelegationListInput{}, Output: []DelegationRule{}, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
			return d.List(ctx, args.(DelegationListInput))
		}},
		{Name: "authz.sync_delegation.set", Summary: "设置绑定节点和资源范围的限时同步委托", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: SyncDelegationSetInput{}, Output: []SyncDelegationRule{}, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
			return d.SyncSet(ctx, args.(SyncDelegationSetInput))
		}},
		{Name: "authz.sync_delegation.reset", Summary: "撤销指定节点的同步委托", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: SyncDelegationResetInput{}, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
			return nil, d.SyncReset(ctx, args.(SyncDelegationResetInput))
		}},
		{Name: "authz.sync_delegation.list", Summary: "列出限时同步委托", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: SyncDelegationListInput{}, Output: []SyncDelegationRule{}, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
			return d.SyncList(ctx, args.(SyncDelegationListInput))
		}},
	}
}
