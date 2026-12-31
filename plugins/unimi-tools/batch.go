package unimitools

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
)

type BatchInput struct {
	ID    string `json:"id" doc:"环境绑定 ID"`
	Steps []Step `json:"steps" min:"1" max:"12" doc:"按顺序执行的工具和参数"`
}

func (i BatchInput) BindingID() string { return i.ID }

type Step struct {
	Tool string         `json:"tool" doc:"可批量执行的外部工具名"`
	Args map[string]any `json:"args" doc:"工具参数，绑定 ID 自动注入"`
}
type BatchOutput struct {
	Steps       []json.RawMessage `json:"steps"`
	FailedIndex *int              `json:"failed_index,omitempty"`
}

type workKey struct{}

// SSHStep 的尝试编号由 Core 在启动前签发。恢复时只能观察这一次尝试。
type SSHStep struct {
	Handle  host.WorkHandle
	Attempt host.AttemptID
	Offset  int
	Observe bool
}

func ActiveSSH(ctx context.Context) *SSHStep {
	step, _ := ctx.Value(workKey{}).(*SSHStep)
	return step
}

type ReadHandoff struct {
	Executor   string   `json:"executor"`
	Generation int64    `json:"generation"`
	Operation  ids.OpID `json:"handoff_op"`
}

type stepIntent struct {
	*ReadHandoff
	Index       *int `json:"index"`
	OutputStart *int `json:"output_start,omitempty"`
}

func (m *Module) batchInput(in RunInput) BatchInput {
	return BatchInput{ID: in.ID, Steps: []Step{{Tool: m.ExternalName("env.ssh"), Args: map[string]any{"command": in.Command}}}}
}

func (m *Module) run(ctx context.Context, args any, w host.WorkHandle) (any, error) {
	if in, ok := args.(RunInput); ok {
		return m.execute(ctx, runCommand, m.batchInput(in), w, nil, nil)
	}
	return m.execute(ctx, batch, args.(BatchInput), w, nil, nil)
}

// PrepareResume 只使用 Core 确认过的连续成功记录，不依赖可能滞后的进度数值。
func (m *Module) PrepareResume(ctx context.Context, id, name string, plan json.RawMessage, history []host.AttemptRecord) (op.Handler, any, error) {
	invalid := errs.New(errs.Precondition, "batch_checkpoint_invalid", "计划与步骤回执不一致，不能继续")
	var in BatchInput
	switch name {
	case batch:
		if json.Unmarshal(plan, &in) != nil {
			return nil, nil, invalid
		}
		// 只有按原摘要校验过的持久计划可转换旧引用。
		for i, step := range in.Steps {
			in.Steps[i].Tool = m.ExternalName(step.Tool)
		}
	case runCommand:
		var cmd RunInput
		if json.Unmarshal(plan, &cmd) != nil {
			return nil, nil, invalid
		}
		in = m.batchInput(cmd)
	default:
		return nil, nil, invalid
	}
	if in.ID != id || len(in.Steps) == 0 || len(history) > len(in.Steps) {
		return nil, nil, invalid
	}
	prior := make([]json.RawMessage, 0, len(history))
	var follow *SSHStep
	for i, a := range history {
		var intent stepIntent
		operation, ok := m.Lookup(ctx, id, in.Steps[i].Tool)
		if !ok || json.Unmarshal(a.Intent, &intent) != nil || intent.Index == nil || *intent.Index != i || a.Kind != operation {
			return nil, nil, invalid
		}
		if a.State == "unknown" {
			if a.Kind != "env.ssh" || i != len(history)-1 || intent.OutputStart == nil || *intent.OutputStart < 0 {
				return nil, nil, invalid
			}
			follow = &SSHStep{Attempt: a.ID, Offset: *intent.OutputStart, Observe: true}
			break
		}
		var receipt struct {
			Data json.RawMessage `json:"data"`
		}
		var step op.Result
		if a.State != "succeeded" || json.Unmarshal(a.Result, &receipt) != nil || json.Unmarshal(receipt.Data, &step) != nil || step.Op == "" || step.Err != nil {
			return nil, nil, invalid
		}
		prior = append(prior, receipt.Data)
	}
	return func(ctx context.Context, _ any, h host.WorkHandle) (any, error) {
		return m.execute(ctx, name, in, h, prior, follow)
	}, nil, nil
}

func (m *Module) execute(ctx context.Context, operation string, in BatchInput, w host.WorkHandle, prior []json.RawMessage, follow *SSHStep) (any, error) {
	ctx, err := m.Resolve(ctx, in.ID, operation)
	if err != nil {
		return nil, err
	}

	out := BatchOutput{Steps: append(make([]json.RawMessage, 0, len(in.Steps)), prior...)}
	fail := func(i int, err error) (any, error) {
		out.FailedIndex = &i
		e := *errs.Normalize(err)
		e.Retryable = false
		if len(out.Steps) > 0 && e.SideEffect == errs.SideEffectNone {
			e.SideEffect = errs.SideEffectPossible
		}
		return out, &e
	}
	// 先检查整批范围，避免越权步骤之前的写入已经生效。
	for i, step := range in.Steps {
		if _, ok := m.Lookup(ctx, in.ID, step.Tool); !ok {
			return fail(i, errs.New(errs.PermissionDenied, "batch_tool_denied", "工具不可批量执行"))
		}
		for key, value := range step.Args {
			if strings.EqualFold(key, "id") && (key != "id" || value != in.ID) {
				return fail(i, errs.New(errs.InvalidInput, "batch_binding_mismatch", "批处理只能使用同一个绑定"))
			}
		}
	}
	remaining := 1<<20 - 64 // 为数组分隔符、失败索引和外层字段预留空间。
	for _, encoded := range prior {
		remaining -= len(encoded)
	}
	total := int64(len(in.Steps))
	for i := len(prior); i < len(in.Steps); i++ {
		step := in.Steps[i]
		name, ok := m.Lookup(ctx, in.ID, step.Tool)
		if !ok {
			return fail(i, errs.New(errs.PermissionDenied, "batch_tool_denied", "工具不可批量执行"))
		}
		if step.Args == nil {
			step.Args = map[string]any{}
		}
		step.Args["id"] = in.ID
		raw, err := json.Marshal(step.Args)
		if err != nil {
			return fail(i, errs.Wrap(err, errs.InvalidInput, "invalid_step_args", "步骤参数无法编码"))
		}
		w.Stage(name, &host.Progress{Done: int64(i), Total: total})
		if err := cancelled(ctx, w); err != nil {
			return fail(i, err)
		}
		var attempt host.AttemptID
		callCtx := ctx
		observing := follow != nil
		if observing {
			follow.Handle = w
			attempt = follow.Attempt
			callCtx = context.WithValue(ctx, workKey{}, follow)
			follow = nil
		} else {
			intent := stepIntent{Index: &i, ReadHandoff: m.handoff}
			if name == "env.ssh" {
				offset, err := m.OutputSize(ctx, w.ID())
				if err != nil {
					return fail(i, err)
				}
				intent.OutputStart = &offset
			}
			attempt, err = w.Intent(name, intent)
			if err != nil {
				return fail(i, err)
			}
			if intent.OutputStart != nil {
				callCtx = context.WithValue(ctx, workKey{}, &SSHStep{Handle: w, Attempt: attempt, Offset: *intent.OutputStart})
			}
		}
		result := op.Result{Err: cancelled(ctx, w)}
		if result.Err == nil {
			result = m.call(callCtx, op.Request{Name: name, Args: raw})
		}
		// 重新授权或工作区检查失败不能充当原进程的退出证据。保留待核对的尝试。
		if observing && result.Err != nil && result.Err.Code != errs.UnknownOutcome {
			return fail(i, errs.Wrap(result.Err, errs.UnknownOutcome, "ssh_observation_failed", "暂时无法接回原命令，请确认绑定授权和节点可达性"))
		}
		if name == "env.ssh" && result.Err == nil {
			result.Err = sshFailure(result.Data)
		}
		encoded, err := json.Marshal(result)
		if err != nil || len(encoded) > remaining {
			code := errs.Precondition
			if result.Err != nil {
				code = result.Err.Code
			}
			result.Err = errs.New(code, "batch_result_omitted", "步骤结果无法交付或超过 1 MiB，请核对实际状态")
			result.Err.SideEffect = errs.SideEffectPossible
		} else {
			remaining -= len(encoded)
			out.Steps = append(out.Steps, encoded)
		}
		var stepErr error
		if result.Err != nil {
			stepErr = result.Err
		}
		var receipt json.RawMessage
		if result.Err == nil {
			receipt = encoded
		}
		if err := w.Outcome(attempt, receipt, stepErr); err != nil {
			return fail(i, errs.Wrap(err, errs.UnknownOutcome, "step_receipt_missing", "步骤回执未确认"))
		}
		if result.Err != nil {
			return fail(i, result.Err)
		}
	}
	w.Stage("done", &host.Progress{Done: total, Total: total})
	return out, nil
}

func cancelled(ctx context.Context, w host.WorkHandle) *errs.Error {
	select {
	case <-ctx.Done():
		return errs.New(errs.Cancelled, "binding_cancelled", "绑定或任务已取消")
	case <-w.Cancelled():
		return errs.New(errs.Cancelled, "batch_cancelled", "批处理已取消")
	default:
		return nil
	}
}

func sshFailure(data any) *errs.Error {
	raw, err := json.Marshal(data)
	var ssh struct {
		ExitCode *int `json:"exit_code"`
	}
	if err != nil || json.Unmarshal(raw, &ssh) != nil || ssh.ExitCode == nil {
		return errs.New(errs.UnknownOutcome, "ssh_exit_missing", "未能确认命令退出状态")
	}
	if *ssh.ExitCode != 0 {
		return errs.New(errs.Precondition, "ssh_exit_nonzero", "命令退出码非零")
	}
	return nil
}

// PrepareReadHandoff 沿用批处理的回执校验与结果格式，候选节点只接收一次已核准的读取。
func (m Module) PrepareReadHandoff(ctx context.Context, id string, plan json.RawMessage, history []host.AttemptRecord, claim ReadHandoff, read func(context.Context) (any, error)) (op.Handler, any, error) {
	m.handoff = &claim
	m.call = func(run context.Context, req op.Request) op.Result {
		if req.Name != "env.read" {
			return op.Result{Err: errs.New(errs.Precondition, "handoff_unsafe_step", "接管只允许读取文件")}
		}
		data, err := read(run)
		return op.Result{Op: claim.Operation, Data: data, Err: errs.Normalize(err)}
	}
	return m.PrepareResume(ctx, id, batch, plan, history)
}
