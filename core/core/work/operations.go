package work

import (
	"context"
	"errors"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"time"
)

// WorkInput 指定要查询或取消的长任务。
type WorkInput struct {
	Work string `json:"work" doc:"完整 Work ID" pattern:"^w_[0-9A-HJKMNP-TV-Z]{26}$"`
}

// Definitions 提供阶段 B 已完成的长任务操作。
func (m *Manager) Definitions() []op.Def {
	read := func(name string, handler op.Handler) op.Def {
		return op.Def{Name: name, Summary: "查询持久化长任务", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Input: WorkInput{}, Handler: handler}
	}
	status := read("work.status", func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
		return m.Get(ctx, ids.WorkID(args.(WorkInput).Work))
	})
	cancel := op.Def{Name: "work.cancel", Summary: "请求取消长任务并返回实际状态", Risk: op.RiskWrite, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Input: WorkInput{}, Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
		id := ids.WorkID(args.(WorkInput).Work)
		if err := m.RequestCancel(ctx, id); err != nil {
			return nil, err
		}
		return m.Get(ctx, id)
	}}
	list := op.Def{Name: "work.list", Summary: "列出尚未终结的长任务", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Handler: func(ctx context.Context, _ any, _ host.WorkHandle) (any, error) { return m.Open(ctx) }}
	wait := read("work.wait", func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
		input := args.(WaitInput)
		wait, cancel := context.WithTimeout(ctx, time.Duration(input.Timeout)*time.Second)
		defer cancel()
		_, err := m.Wait(wait, ids.WorkID(input.Work))
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return nil, errs.Normalize(err)
		}
		readCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		return m.Get(readCtx, ids.WorkID(input.Work))
	})
	wait.Input = WaitInput{}
	wait.Timeout = 60 * time.Second
	return []op.Def{status, cancel, list, wait}
}

// WaitInput 限制一次长轮询的等待时间；超时返回当前状态。
type WaitInput struct {
	Work    string `json:"work" doc:"完整 Work ID" pattern:"^w_[0-9A-HJKMNP-TV-Z]{26}$"`
	Timeout int    `json:"timeout,omitempty" doc:"等待秒数" min:"1" max:"60" default:"10"`
}
