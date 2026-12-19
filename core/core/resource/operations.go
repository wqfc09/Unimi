package resource

import (
	"context"

	"github.com/wqfc09/unimi/core/contract/base"
	"github.com/wqfc09/unimi/core/contract/op"
)

// WorkspaceInput 标识要查询的已登记工作区。
type WorkspaceInput struct {
	Workspace string `json:"workspace"`
}

// PathInput 显式相对路径需要工作区上下文。
type PathInput struct {
	Path      string `json:"path"`
	Workspace string `json:"workspace,omitempty"`
}

// LogicalOutput 不把当前机器的绝对路径写进逻辑地址结果。
type LogicalOutput struct {
	Path          string  `json:"path"`
	Workspace     string  `json:"workspace"`
	AuthorityNode string  `json:"authority_node"`
	ServiceNode   string  `json:"service_node"`
	Revision      *string `json:"revision"`
}

// NativeOutput 是调用者当前机器的临时路径。
type NativeOutput struct {
	Path      string `json:"path"`
	Workspace string `json:"workspace"`
}

// Definitions 返回 Core 自有操作；调用方负责发布到私有本机调度器。
func (m *Manager) Definitions() []op.Def {
	read := func(name, summary string, input, output any, handler op.Handler) op.Def {
		return op.Def{Name: name, Summary: summary, Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: input, Output: output, Handler: handler}
	}
	nodes := read("node.list", "列出本 Home 的真实本机身份", nil, []Node{}, func(ctx context.Context, _ any, _ base.WorkHandle) (any, error) { return m.Nodes(ctx) })
	register := op.Def{Name: "workspace.register", Summary: "登记显式本机根内的工作区", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemKeyed, Visibility: op.VisSearch, Input: RegisterInput{}, Output: Workspace{}, Resource: func(args any) []string { return []string{args.(RegisterInput).Workspace} }, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
		return m.Register(ctx, args.(RegisterInput))
	}}
	status := read("workspace.status", "查询工作区登记、可用性与已知快照候选", WorkspaceInput{}, Status{}, func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
		return m.Status(ctx, args.(WorkspaceInput).Workspace)
	})
	status.Visibility = op.VisAlways
	status.Resource = func(args any) []string { return []string{args.(WorkspaceInput).Workspace} }
	candidates := read("candidate.list", "列出工作区已知候选摘要", WorkspaceInput{}, []CandidateSummary{}, func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
		return m.Candidates(ctx, args.(WorkspaceInput).Workspace)
	})
	candidates.Resource = func(args any) []string { return []string{args.(WorkspaceInput).Workspace} }
	submit := op.Def{Name: "workspace.submit", Summary: "从已登记私有取件副本提交候选", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemKeyed, Visibility: op.VisAlways, Input: SubmitInput{}, Output: CandidateSummary{}, Resource: func(args any) []string { return []string{args.(SubmitInput).Workspace} }, Handler: func(ctx context.Context, args any, w base.WorkHandle) (any, error) {
		return m.Submit(ctx, args.(SubmitInput), w)
	}}
	reject := op.Def{Name: "candidate.reject", Summary: "拒绝候选并持久化说明", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: CandidateRejectInput{}, Output: CandidateSummary{}, Resource: func(args any) []string {
		in := args.(CandidateRejectInput)
		if in.Workspace == "" {
			return nil
		}
		return []string{in.Workspace}
	}, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
		return m.Reject(ctx, args.(CandidateRejectInput))
	}}
	native := read("path.native", "将本机已登记工作区地址转换为临时本机路径", PathInput{}, NativeOutput{}, func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
		in := args.(PathInput)
		resolved, err := m.Resolve(ctx, in.Path, in.Workspace)
		if err != nil {
			return nil, err
		}
		return NativeOutput{Path: resolved.NativePath, Workspace: resolved.Workspace.ID}, nil
	})
	logical := read("path.logical", "将本机已登记工作区路径转换为逻辑地址", PathInput{}, LogicalOutput{}, func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
		in := args.(PathInput)
		resolved, err := m.Resolve(ctx, in.Path, in.Workspace)
		if err != nil {
			return nil, err
		}
		return LogicalOutput{Path: resolved.LogicalPath, Workspace: resolved.Workspace.ID, AuthorityNode: resolved.Workspace.AuthorityNode, ServiceNode: resolved.ServiceNode, Revision: resolved.Revision}, nil
	})
	pathResource := func(args any) []string {
		if id := args.(PathInput).Workspace; id != "" {
			return []string{id}
		}
		return nil
	}
	native.Resource = pathResource
	logical.Resource = pathResource
	revoke := op.Def{Name: "node.revoke", Summary: "撤销节点信任与代表权限并断开连接", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: NodeInput{}, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
		return nil, m.RevokeNode(ctx, args.(NodeInput).Node)
	}}
	update := op.Def{Name: "node.update", Summary: "更新节点显示元数据、生命周期与信任档位", Risk: op.RiskAdmin, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: NodeUpdateInput{}, Output: Node{}, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
		return m.UpdateNode(ctx, args.(NodeUpdateInput))
	}}
	return []op.Def{nodes, revoke, update, register, status, candidates, submit, reject, native, logical}
}
