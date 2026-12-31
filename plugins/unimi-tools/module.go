// Package unimitools 提供绑定范围内的有序批处理和任务管理。
package unimitools

import (
	"context"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

const ID = "unimi-tools"
const batch = "env.batchrun"
const runCommand = "env.run"

type Module struct {
	ExternalName func(string) string
	OutputSize   func(context.Context, ids.WorkID) (int, error)
	Resolve      func(ctx context.Context, id, operation string) (context.Context, error)
	Lookup       func(ctx context.Context, id, externalTool string) (string, bool)
	Manage       func(ctx context.Context, id, operation, work string, timeout int, cursor int64) (any, error)
	call         func(context.Context, op.Request) op.Result
	handoff      *ReadHandoff
}

type RunInput struct {
	ID      string `json:"id"`
	Command string `json:"command" min:"1" doc:"后台运行 Bash，执行节点限时默认 5 分钟，SSH 断线继续运行。重试同一请求须使用原幂等键"`
}
type AttachInput struct {
	ID     string `json:"id"`
	Work   string `json:"work"`
	Cursor int64  `json:"cursor,omitempty" min:"0" doc:"合并输出的字节偏移，默认从头开始"`
}

func (i RunInput) BindingID() string    { return i.ID }
func (i AttachInput) BindingID() string { return i.ID }

type ListInput struct {
	ID string `json:"id" doc:"环境绑定 ID"`
}
type WorkInput struct {
	ID   string `json:"id" doc:"环境绑定 ID"`
	Work string `json:"work" doc:"完整 Work ID"`
}
type WaitInput struct {
	ID      string `json:"id" doc:"环境绑定 ID"`
	Work    string `json:"work" doc:"完整 Work ID"`
	Timeout int    `json:"timeout,omitempty" doc:"等待秒数" min:"1" max:"60" default:"10"`
}

func (i ListInput) BindingID() string { return i.ID }
func (i WorkInput) BindingID() string { return i.ID }
func (i WaitInput) BindingID() string { return i.ID }

func (m *Module) Manifest() manifest.Manifest {
	const skill = "unimi-batch"
	a := &manifest.AgentManifest{Skills: []manifest.AgentSkill{{ID: skill, Summary: "批量执行与查询任务", Instructions: "仅当绑定已开启 SSH 且工具目录包含 env_run 时，可用 env_run 提交后台 Bash，env_batchrun 提交有序计划。两者使用唯一 idempotency_key 和一个绑定 id。steps 按顺序填写 tool 和 args，最多 12 步。保存返回的 work，使用相同 id 调用 env_work_status、env_work_wait 或 env_work_cancel。env_work_list 只列出未结束的任务，包括结果未知的任务。failed_index 从 0 开始。等待超时不会终止进程。用 env_work_attach 按 cursor 读取 SSH 增量输出。SSH 断开后后台命令继续，执行时限由节点设置，默认 5 分钟。执行节点在结束后保留回执 30 分钟。用 env_work_resume 接回原任务，在确认退出成功后继续后续步骤。缺少回执时禁止重发。失败或取消不会撤销已执行的步骤。"}}}
	mf := manifest.Manifest{ID: ID, Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: manifest.CategoryUtility, Tier: manifest.TierL3, Agent: a}
	for _, d := range m.Definitions() {
		mf.Operations = append(mf.Operations, d.Name)
		tool := manifest.AgentTool{Operation: d.Name, Category: "work", Exposure: "basic", Skill: skill}
		if d.Name == runCommand {
			tool.Requires = "ssh"
		}
		a.Tools = append(a.Tools, tool)
	}
	return mf
}
func (m *Module) Provision(_ context.Context, h host.Host) error {
	if m.OutputSize == nil || m.ExternalName == nil || m.Resolve == nil || m.Lookup == nil || m.Manage == nil {
		return errs.New(errs.Precondition, "tools_unconfigured", "缺少环境授权或任务管理接口")
	}
	m.call = h.Call
	for _, d := range m.Definitions() {
		if err := h.RegisterOp(d); err != nil {
			return err
		}
	}
	return nil
}
func (*Module) Capabilities() []host.Capability { return []host.Capability{{Name: batch, Ready: true}} }
func (*Module) Close(context.Context) error     { return nil }
func (*Module) Reconcile(_ context.Context, open []host.WorkRecord) ([]host.Observation, error) {
	// 单步回执不足以确认整批完成，重启后保留未知状态。
	observations := make([]host.Observation, len(open))
	for i, w := range open {
		observations[i] = host.Observation{Work: w.ID, State: host.ObservationUnknown}
	}
	return observations, nil
}
func (m *Module) Definitions() []op.Def {
	manage := func(name, summary string, input any, risk op.Risk) op.Def {
		d := op.Def{Name: name, Summary: summary, Input: input, Risk: risk, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisAlways}
		d.Handler = func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			id := args.(host.BoundInput).BindingID()
			ctx, err := m.Resolve(ctx, id, name)
			if err != nil {
				return nil, err
			}
			var work string
			var timeout int
			var cursor int64
			switch in := args.(type) {
			case WorkInput:
				work = in.Work
			case AttachInput:
				work, cursor = in.Work, in.Cursor
			case WaitInput:
				work, timeout = in.Work, in.Timeout
			}
			return m.Manage(ctx, id, name, work, timeout, cursor)
		}
		return d
	}
	wait := manage("env.work_wait", "限时等待绑定任务，返回当前状态", WaitInput{}, op.RiskRead)
	wait.Timeout = 60 * time.Second
	return []op.Def{
		{Name: batch, Summary: "同一绑定依次执行 1 至 12 个同步工具，遇错停止，返回任务编号", Risk: op.RiskExec, Mode: op.ModeWork, Idempotency: op.IdemKeyed, Visibility: op.VisAlways, Input: BatchInput{}, Output: BatchOutput{}, Handler: m.run},
		{Name: runCommand, Summary: "在绑定节点后台运行 Bash，返回 Work ID，可按游标接回输出", Risk: op.RiskExec, Mode: op.ModeWork, Idempotency: op.IdemKeyed, Visibility: op.VisAlways, Input: RunInput{}, Output: BatchOutput{}, Handler: m.run},
		manage("env.work_attach", "按字节游标读取当前任务的 SSH 合并输出，不重新执行", AttachInput{}, op.RiskRead),
		manage("env.work_resume", "接回原任务或从重启后确认的安全断点继续。未确认的操作不会重放", WorkInput{}, op.RiskExec),
		manage("env.work_status", "查询绑定任务状态和结果", WorkInput{}, op.RiskRead),
		manage("env.work_list", "列出当前绑定尚未结束的任务，含结果未知的任务", ListInput{}, op.RiskRead),
		wait,
		manage("env.work_cancel", "请求取消绑定任务，返回实际状态", WorkInput{}, op.RiskWrite),
	}
}
