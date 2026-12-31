package obs

import (
	"context"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
)

// TraceInput 指定操作调用树的根。
type TraceInput struct {
	Workspace string `json:"workspace,omitempty" doc:"核对操作所属工作区"`
	Op        string `json:"op" doc:"完整操作 ID" pattern:"^op_[0-9A-HJKMNP-TV-Z]{26}$"`
}

// Definitions 提供操作索引查询，均从持久化事实读取。
func (r *Recorder) Definitions() []op.Def {
	trace := op.Def{Name: "op.trace", Summary: "读取操作调用树", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: TraceInput{}, Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
		return r.Trace(ctx, ids.OpID(args.(TraceInput).Op))
	}}
	status := trace
	status.Name = "op.status"
	status.Summary = "读取操作当前状态"
	status.Handler = func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
		id := ids.OpID(args.(TraceInput).Op)
		entries, err := r.Trace(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.ID == string(id) {
				return e, nil
			}
		}
		panic("trace root missing")
	}
	return []op.Def{trace, status}
}
