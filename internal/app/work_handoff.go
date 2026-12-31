package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/source"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/work"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
	fileagent "github.com/wqfc09/unimi/plugins/filesystem-files/agent"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
	unimitools "github.com/wqfc09/unimi/plugins/unimi-tools"
)

type workHandoffInput struct {
	Work    string `json:"work" doc:"原任务 ID"`
	Version int64  `json:"version" min:"1" doc:"原任务对账后的版本"`
	Source  string `json:"source" doc:"原环境绑定 ID"`
	Target  string `json:"target" doc:"已启用的候选执行绑定 ID"`
}

func workHandoffDefinition(env *cloud.Module, runtime *cloudRuntime, db *sql.DB, version func() int64) op.Def {
	return op.Def{Name: "work.handoff", Summary: "站主将已对账批次的最后一次文件读取交给内容一致的节点", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemNone, Visibility: op.VisSearch, Input: workHandoffInput{}, Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
		in := args.(workHandoffInput)
		owner := authz.Identity(ctx)
		denied := errs.New(errs.PermissionDenied, "handoff_denied", "仅本机站主可接管本人原绑定的任务")
		if owner.ID == "" || !owner.Access.Owner || owner.Access.ReadOnly || owner.TokenHash != "" || owner.AgentThread != "" || owner.SystemPlugin != "" || owner.ViaNode != "" {
			return nil, denied
		}
		r, err := runtime.manager.Get(ctx, ids.WorkID(in.Work))
		if err != nil {
			return nil, err
		}
		if r.Principal != owner.ID || r.Plugin != unimitools.ID || r.Name != "env.batchrun" {
			return nil, denied
		}
		if r.Version != in.Version || r.ConfigVersion != version() {
			return nil, errs.New(errs.Conflict, "handoff_changed", "任务或配置版本已改变")
		}
		if r.State != string(work.Unknown) {
			return nil, errs.New(errs.Precondition, "handoff_not_recovered", "任务未完成中断对账")
		}
		var original authz.Principal
		original.ID = owner.ID
		var plan string
		err = db.QueryRowContext(ctx, `SELECT o.client,p.plan FROM op_log o JOIN work_plan p ON p.work=o.work WHERE o.id=? AND o.work=? AND o.principal=? AND p.recovered=1 AND o.client IS NOT NULL`, r.Op, r.ID, owner.ID).Scan(&original.Client, &plan)
		if err == sql.ErrNoRows {
			return nil, errs.New(errs.Precondition, "handoff_checkpoint_missing", "缺少启动对账后的原计划")
		}
		if err != nil {
			return nil, err
		}
		var src cloud.Binding
		for _, b := range env.Config.Bindings {
			if b.ID == in.Source {
				src = b
				break
			}
		}
		if src.ID == "" || r.ProviderRef != fmt.Sprintf("%s:%s:%x", unimitools.ID, bindingRef(original, src), sha256.Sum256([]byte(plan))) {
			return nil, denied
		}
		// 本机站主发起，原客户端只用于定位两个绑定，保留站主身份供对端重新检查委托。
		ctx = context.WithValue(ctx, developmentOrigin{}, developmentCaller{mcp: src.Client})
		srcCtx, _, err := env.Resolve(ctx, src.ID, r.Name)
		if err != nil {
			return nil, err
		}
		targetCtx, target, err := env.Resolve(ctx, in.Target, "env.read")
		if err != nil {
			return nil, err
		}
		if target.Node == src.Node || target.Workspace != src.Workspace {
			return nil, denied
		}
		input, expected, err := handoffRead(env, src.ID, plan, r.Attempts)
		if err != nil {
			return nil, err
		}
		// 文件版本由节点本机元数据生成。接管前按字节核对原写入内容，跨节点不能直接比较版本串。
		raw, err := json.Marshal(files.ReadInput{Workspace: target.Workspace, Path: input.Path})
		if err != nil {
			return nil, err
		}
		if runtime.links == nil || !runtime.links.begin() {
			return nil, errs.New(errs.Unavailable, "cloud_offline", "节点服务不可用")
		}
		defer runtime.links.workers.Done()
		checked := runtime.links.call(ctx, nodeCallRequest{Target: target.Node, Request: op.Request{Name: "fs.read", Args: raw}})
		if checked.Err != nil {
			return nil, checked.Err
		}
		var replica files.ReadOutput
		mismatch := errs.New(errs.Conflict, "handoff_replica_mismatch", "候选文件与原任务确认的内容不一致")
		if !decodeWorkspaceData(checked.Data, &replica) || replica.Revision == "" || replica.Content != expected {
			return nil, mismatch
		}
		input.ID = target.ID
		srcLife := cloud.Lifetime(srcCtx)
		claim := unimitools.ReadHandoff{Executor: target.Node, Generation: in.Version + 1, Operation: obs.Context(ctx).Op}
		err = runtime.manager.Resume(targetCtx, r, "", func(current json.RawMessage, history []host.AttemptRecord) (op.Handler, any, error) {
			if string(current) != plan || srcLife.Err() != nil || cloud.Lifetime(targetCtx).Err() != nil || version() != r.ConfigVersion {
				return nil, nil, denied
			}
			tools := unimitools.Module{ExternalName: env.ExternalName, Lookup: env.BatchTool, Resolve: func(run context.Context, _ string, name string) (context.Context, error) {
				bound, _, err := env.Resolve(run, target.ID, name)
				return bound, err
			}}
			return tools.PrepareReadHandoff(ctx, src.ID, current, history, claim, func(run context.Context) (any, error) {
				run, cancel := context.WithCancel(run)
				defer cancel()
				stop := context.AfterFunc(srcLife, cancel)
				defer stop()
				if srcLife.Err() != nil || version() != r.ConfigVersion {
					return nil, denied
				}
				value, err := env.Dispatch(run, "env.read", input)
				if err != nil {
					return nil, err
				}
				var excerpt files.ExcerptOutput
				if !decodeWorkspaceData(value, &excerpt) || excerpt.Revision != replica.Revision || excerpt.Truncated || excerpt.Content != strings.TrimSuffix(expected, "\n") {
					return nil, mismatch
				}
				return excerpt, nil
			})
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"work": r.ID, "generation": in.Version + 1, "executor": target.Node}, nil
	}}
}

// 只认同一文件上紧邻的成功写入和一次完整读取。写入内容来自已校验摘要的原计划。
func handoffRead(env *cloud.Module, id, plan string, history []host.AttemptRecord) (fileagent.ReadInput, string, error) {
	var batch unimitools.BatchInput
	var input fileagent.ReadInput
	blocked := errs.New(errs.Precondition, "handoff_unsafe_step", "只允许在已确认写入后接管同一文件的最后一次完整读取")
	n := len(history)
	if n == 0 || json.Unmarshal([]byte(plan), &batch) != nil || batch.ID != id || len(batch.Steps) != n+1 {
		return input, "", blocked
	}
	for i, a := range history {
		if a.State != "succeeded" || a.Ordinal != i+1 || a.EndedAt == nil {
			return input, "", blocked
		}
	}
	prev, next := batch.Steps[n-1], batch.Steps[n]
	if history[n-1].Kind != "env.write" || env.ExternalName(prev.Tool) != env.ExternalName("env.write") || env.ExternalName(next.Tool) != env.ExternalName("env.read") {
		return input, "", blocked
	}
	path, ok := next.Args["path"].(string)
	content, has := prev.Args["content"].(string)
	if !ok || path == "" || !has || prev.Args["path"] != path || len(content) > 16<<10 || strings.Count(strings.TrimSuffix(content, "\n"), "\n") >= 80 {
		return input, "", blocked
	}
	for k, v := range next.Args {
		if k != "path" && (k != "id" || v != id) {
			return input, "", blocked
		}
	}
	var receipt struct {
		Data struct {
			Data source.Info `json:"data"`
		} `json:"data"`
	}
	if json.Unmarshal(history[n-1].Result, &receipt) != nil || receipt.Data.Data.Path != path || receipt.Data.Data.Revision == "" || receipt.Data.Data.Size != int64(len(content)) {
		return input, "", blocked
	}
	input.Path = path
	return input, content, nil
}
