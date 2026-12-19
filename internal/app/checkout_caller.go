package app

import (
	"context"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
)

func checkoutCaller(ctx context.Context) (string, error) {
	p := authz.Identity(ctx)
	if p.ID == "" {
		return "", errs.New(errs.PermissionDenied, "principal_required", "取件需要已认证主体")
	}
	if p.ViaNode != "" {
		return "", errs.New(errs.Precondition, "cross_node_checkout_unsupported", "当前不接受跨节点取件")
	}
	if p.AgentThread != "" {
		return p.AgentThread, nil
	}
	if meta := obs.Context(ctx); meta.Session != "" {
		return meta.Session, nil
	}
	return p.ID, nil
}
