package app

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/resource"
	"github.com/wqfc09/unimi/plugins/storage-restic"
)

const restoreOperation = "workspace.restore_file"

type restoreGrant struct {
	Node      string `toml:"node"`
	Principal string `toml:"principal"`
	Workspace string `toml:"workspace"`
	Target    string `toml:"target"`
}

type workspaceRestore struct {
	resources *resource.Manager
	store     *restic.Store
	node      string
	policy    authz.Authorizer
	grants    map[restoreGrant]bool
}

func loadWorkspaceRestore(config string, resources *resource.Manager, modules []host.Module, node string, policy authz.Authorizer) (*workspaceRestore, error) {
	s := &workspaceRestore{resources: resources, node: node, policy: policy}
	for _, module := range modules {
		if store, ok := module.(*restic.Store); ok && store.Access() == "direct" {
			s.store = store
			break
		}
	}
	if config == "" {
		return s, nil
	}
	if s.store == nil {
		return nil, errors.New("远程恢复需要启用 direct 类型的 restic 仓库")
	}
	f, err := os.Open(config)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var cfg struct {
		Restore []restoreGrant `toml:"restore"`
	}
	if err := toml.NewDecoder(f).DisallowUnknownFields().Decode(&cfg); err != nil {
		return nil, err
	}
	if len(cfg.Restore) == 0 {
		return nil, errors.New("远程恢复配置缺少 [[restore]]")
	}
	s.grants = make(map[restoreGrant]bool)
	for _, g := range cfg.Restore {
		via, _, _ := ids.Parse(g.Node)
		principal, _, _ := ids.Parse(g.Principal)
		source, _, _ := ids.Parse(g.Workspace)
		target, _, _ := ids.Parse(g.Target)
		if via != ids.KindNode || principal != ids.KindPrincipal || source != ids.KindWorkspace || target != ids.KindWorkspace || g.Node == node || g.Workspace == g.Target || s.grants[g] {
			return nil, errors.New("远程恢复授权重复或节点、主体、源工作区及目标工作区无效")
		}
		s.grants[g] = true
	}
	return s, nil
}

// 即使只查仓库清单也需要目标写委托和本人身份。节点通道不携带浏览器 Cookie。
func (s *workspaceRestore) definition() op.Def {
	return op.Def{Name: restoreOperation, Summary: "在已授权节点从独立仓库找回文件", Risk: op.RiskWrite, Mode: op.ModeSync, Timeout: time.Minute, Idempotency: op.IdemNone, Visibility: op.VisInternal, Input: restoreFileInput{},
		Resource: func(args any) []string { return []string{args.(restoreFileInput).Target} },
		Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			p := authz.Identity(ctx)
			in := args.(restoreFileInput)
			if p.ViaNode == "" || p.AgentThread != "" || in.Node != s.node || !s.grants[restoreGrant{p.ViaNode, p.ID, in.Workspace, in.Target}] {
				return nil, errs.New(errs.PermissionDenied, "restore_grant_required", "目标节点未授权此来源节点、用户、仓库和目标工作区组合")
			}
			if err := s.policy.Check(ctx, authz.Request{Node: s.node, Operation: "fs.read", Risk: op.RiskRead, Resources: []string{in.Target}}); err != nil {
				return nil, err
			}
			return s.run(ctx, s.node, in)
		}}
}
