package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/work"
	"github.com/wqfc09/unimi/internal/unimissh"
	"github.com/wqfc09/unimi/plugins/browser"
	desktopagent "github.com/wqfc09/unimi/plugins/computer-use/agent"
	fileagent "github.com/wqfc09/unimi/plugins/filesystem-files/agent"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
	sshagent "github.com/wqfc09/unimi/plugins/transport-ssh"
	unimitools "github.com/wqfc09/unimi/plugins/unimi-tools"
)

// 兼容已有 cloud-env 配置，按绑定装配远端操作。各提供者单独注册、拥有声明及操作。
func cloudModules(env *cloud.Module, manager *work.Manager, version func() int64) []host.Module {
	tools := &unimitools.Module{
		Resolve: func(ctx context.Context, id, name string) (context.Context, error) {
			ctx, _, err := env.Resolve(ctx, id, name)
			return ctx, err
		},
		Lookup:       env.BatchTool,
		ExternalName: env.ExternalName,
		OutputSize:   manager.OutputSize,
	}
	tools.Manage = boundWorks{env, manager, tools, version}.manage
	out := []host.Module{tools}
	for _, provider := range []host.AgentProvider{fileagent.Provider(), sshagent.Provider(), browser.Provider(), desktopagent.Provider()} {
		out = append(out, &boundProvider{provider, env})
	}
	return out
}

type boundProvider struct {
	provider host.AgentProvider
	env      *cloud.Module
}

func (p *boundProvider) Manifest() manifest.Manifest {
	a := &manifest.AgentManifest{Skills: p.provider.Skills}
	m := manifest.Manifest{ID: p.provider.ID, Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: p.provider.Category, Tier: manifest.TierL3, Agent: a}
	for _, item := range p.provider.Tools {
		m.Operations = append(m.Operations, item.Def.Name)
		a.Tools = append(a.Tools, item.Tool)
	}
	return m
}
func (p *boundProvider) Provision(_ context.Context, h host.Host) error {
	for _, item := range p.provider.Tools {
		d := item.Def
		if _, ok := d.Input.(host.BoundInput); !ok {
			return errs.New(errs.InvalidInput, "binding_input_required", "远程工具缺少绑定参数")
		}
		d.Handler = func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			return p.env.Dispatch(ctx, d.Name, args.(host.BoundInput))
		}
		if err := h.RegisterOp(d); err != nil {
			return err
		}
	}
	return nil
}
func (*boundProvider) Capabilities() []host.Capability { return nil }
func (*boundProvider) Close(context.Context) error     { return nil }

// 同一站主可有多个 OAuth 或 API 客户端。保留不可混用的授权范围，不把密钥路径写入任务。
func bindingRef(identity authz.Principal, b cloud.Binding) string {
	raw, _ := json.Marshal([]string{identity.ID, identity.Client, b.Client, b.ID, b.Node, b.Workspace})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// 在 Core 启动后台任务和查找幂等回执之前固定本次授权。
func boundPreparer(base dispatch.Preparer, env *cloud.Module) dispatch.Preparer {
	return func(ctx context.Context, d op.Def, args any) (dispatch.Prepared, error) {
		prepared, err := base(ctx, d, args)
		if err != nil {
			return prepared, err
		}
		if in, ok := args.(host.BoundInput); ok && env.Declared(d.Name) {
			bound, b, err := env.Resolve(ctx, in.BindingID(), d.Name)
			if err != nil {
				return prepared, err
			}
			if d.Mode == op.ModeWork {
				prepared.WorkScope = bindingRef(authz.Identity(ctx), b)
				prepared.WorkContext = bound
				prepared.PersistPlan = d.Name == "env.batchrun" || d.Name == "env.run"
			} else if d.Name == "env.ssh" && unimitools.ActiveSSH(ctx) != nil {
				// 执行节点独立计时，入口允许等待执行上限和断线回执保留期。
				prepared.WorkStepTimeout = unimissh.MaxWorkTimeout + unimissh.JobRetention + 15*time.Second
			}
		}
		return prepared, nil
	}
}

type boundWorks struct {
	env     *cloud.Module
	manager *work.Manager
	tools   *unimitools.Module
	version func() int64
}

func (m boundWorks) manage(ctx context.Context, id, name, workID string, timeout int, cursor int64) (any, error) {
	b, ok := m.env.Binding(cloudCaller(ctx), id)
	denied := errs.New(errs.PermissionDenied, "work_binding_required", "任务不属于当前绑定")
	if !ok {
		return nil, denied
	}
	prefix := unimitools.ID + ":" + bindingRef(authz.Identity(ctx), b) + ":"
	owns := func(r host.WorkRecord) bool {
		return r.Plugin == unimitools.ID && r.Principal == authz.Identity(ctx).ID && strings.HasPrefix(r.ProviderRef, prefix)
	}
	if name == "env.work_list" {
		open, err := m.manager.Open(ctx)
		if err != nil {
			return nil, err
		}
		rows := []host.WorkRecord{}
		for _, r := range open {
			if owns(r) {
				r.Attempts = nil
				r.Result = nil
				r.Name, r.Stage = m.env.ExternalName(r.Name), m.env.ExternalName(r.Stage)
				r.ProviderRef = ""
				rows = append(rows, r)
			}
		}
		return rows, nil
	}
	wid := ids.WorkID(workID)
	r, err := m.manager.Get(ctx, wid)
	if err != nil && errs.Normalize(err).Code != errs.NotFound {
		return nil, err
	}
	if !owns(r) {
		return nil, denied
	}
	switch name {
	case "env.work_attach":
		page, err := m.manager.Attach(ctx, wid, cursor)
		if cloud.Lifetime(ctx).Err() != nil {
			return nil, denied
		}
		return page, err
	case "env.work_resume":
		if r.State == string(work.Unknown) {
			if r.ConfigVersion != m.version() {
				return nil, errs.New(errs.Conflict, "work_config_changed", "配置已改变，请核对原任务")
			}
			var observe host.AttemptID
			if n := len(r.Attempts); n > 0 {
				last := r.Attempts[n-1]
				if last.State == "unknown" && last.Kind == "env.ssh" {
					var response op.Result
					// 异常关机时只有意图。已暂停、已取消的任务不能借重新连接启动后续步骤。
					if len(last.Result) == 0 || json.Unmarshal(last.Result, &response) == nil && response.Err != nil && response.Err.Reason == "ssh_result_unconfirmed" {
						observe = last.ID
					}
				}
			}
			err = m.manager.Resume(ctx, r, observe, func(plan json.RawMessage, history []host.AttemptRecord) (op.Handler, any, error) {
				if r.ProviderRef != fmt.Sprintf("%s%x", prefix, sha256.Sum256(plan)) || cloud.Lifetime(ctx).Err() != nil {
					return nil, nil, denied
				}
				return m.tools.PrepareResume(ctx, id, r.Name, plan, history)
			})
			if err != nil {
				return nil, err
			}
		}
	case "env.work_cancel":
		if err := m.manager.RequestCancel(ctx, wid); err != nil {
			return nil, err
		}
	case "env.work_wait":
		wait, stop := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
		_, err = m.manager.Wait(wait, wid)
		stop()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
	}
	if name == "env.work_wait" && errors.Is(err, context.DeadlineExceeded) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	if name != "env.work_status" {
		r, err = m.manager.Get(ctx, wid)
		if err != nil {
			return nil, err
		}
	}
	if cloud.Lifetime(ctx).Err() != nil {
		return nil, denied
	}
	r.Name, r.Stage = m.env.ExternalName(r.Name), m.env.ExternalName(r.Stage)
	r.ProviderRef = ""
	r.Attempts = nil
	return r, nil
}
