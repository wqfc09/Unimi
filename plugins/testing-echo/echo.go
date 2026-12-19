// Package echo 是仅依赖公共契约的本机流水线测试插件。
package echo

import (
	"context"
	"encoding/json"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/reviewer"
)

// Module 登记同步、嵌套调用及 Work 三条测试路径。
type Module struct{}

// Input 是回显参数；Child 通过完整 host.Call 流水线执行内部操作。
type Input struct {
	Message string `json:"message"`
	Child   bool   `json:"child,omitempty"`
}

// Output 是回显结果。
type Output struct {
	Message string `json:"message"`
}

func (*Module) Manifest() manifest.Manifest {
	return manifest.Manifest{ID: "echo", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: manifest.CategoryTest, Tier: manifest.TierTest,
		Provides:   map[string]manifest.Provision{reviewer.Role: {Version: reviewer.Version, Multi: true}},
		Operations: []string{"echo.sync", "echo.child", "echo.work"}, Events: []string{"echo.responded", "echo.completed"}}
}

func (*Module) Provision(ctx context.Context, h host.Host) error {
	if err := h.ProvideRole(reviewer.Role, fixtureReviewer{}); err != nil {
		return err
	}
	if err := h.RegisterOp(op.Def{Name: "echo.child", Summary: "内部回显", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisInternal, Input: Input{}, Output: Output{},
		Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			return Output{Message: args.(Input).Message}, nil
		}}); err != nil {
		return err
	}
	if err := h.RegisterOp(op.Def{Name: "echo.sync", Summary: "回显并可调用内部子操作", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemNone, Visibility: op.VisAlways, Input: Input{}, Output: Output{},
		Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			input := args.(Input)
			if input.Child {
				data, err := json.Marshal(Input{Message: input.Message})
				if err != nil {
					return nil, err
				}
				result := h.Call(ctx, op.Request{Name: "echo.child", Args: data})
				if result.Err != nil {
					return nil, result.Err
				}
			}
			if err := h.Events().Emit(ctx, event.Event{Type: "echo.responded", Resource: "plugin:echo", Data: json.RawMessage(`{"responded":true}`)}); err != nil {
				return nil, err
			}
			return Output{Message: input.Message}, nil
		}}); err != nil {
		return err
	}
	return h.RegisterOp(op.Def{Name: "echo.work", Summary: "记录一次测试 Work 意图与结果", Risk: op.RiskWrite, Mode: op.ModeWork, Idempotency: op.IdemKeyed, Visibility: op.VisAlways, Input: Input{}, Output: Output{},
		Handler: func(ctx context.Context, args any, w host.WorkHandle) (any, error) {
			if w == nil {
				return nil, errs.New(errs.Unavailable, "work_handle_missing", "长任务执行器没有提供句柄")
			}
			select {
			case <-w.Cancelled():
				return nil, errs.New(errs.Cancelled, "echo_cancelled", "回显任务已取消")
			default:
			}
			w.Stage("echo", &host.Progress{Done: 0, Total: 1})
			attempt, err := w.Intent("echo.noop", map[string]string{"kind": "test"})
			if err != nil {
				return nil, err
			}
			output := Output{Message: args.(Input).Message}
			if err := w.Outcome(attempt, map[string]bool{"completed": true}, nil); err != nil {
				return nil, err
			}
			if err := h.Events().Emit(ctx, event.Event{Type: "echo.completed", Resource: string(w.ID()), Data: json.RawMessage(`{"completed":true}`)}); err != nil {
				return nil, err
			}
			w.Stage("echo", &host.Progress{Done: 1, Total: 1})
			return output, nil
		}})
}

func (*Module) Capabilities() []host.Capability {
	return []host.Capability{{Name: "echo", Ready: true}}
}
func (*Module) Close(context.Context) error { return nil }

// Reconcile 缺少独立完成证据时保留未知结果，不重复执行测试任务。
func (*Module) Reconcile(_ context.Context, open []host.WorkRecord) ([]host.Observation, error) {
	observations := make([]host.Observation, 0, len(open))
	for _, record := range open {
		unknown := errs.New(errs.UnknownOutcome, "echo_reconcile_unknown", "缺少可核验的完整执行结果，保留未知状态")
		unknown.SideEffect = errs.SideEffectPossible
		observations = append(observations, host.Observation{Work: record.ID, State: host.ObservationUnknown, Err: unknown})
	}
	return observations, nil
}

type fixtureReviewer struct{}

func (fixtureReviewer) Info() reviewer.ReviewerInfo {
	return reviewer.ReviewerInfo{Name: "echo-fixture", Tier: "deep"}
}
func (fixtureReviewer) Review(context.Context, reviewer.ReviewRequest) (reviewer.Verdict, error) {
	return reviewer.Verdict{Decision: "abstain", Reason: "测试提供者不作权限判决"}, nil
}

var _ host.Module = (*Module)(nil)
var _ host.Reconciler = (*Module)(nil)
