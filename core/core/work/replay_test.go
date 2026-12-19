package work

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
)

type replayWaitContext struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (c *replayWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })
	return c.Context.Done()
}

func TestConcurrentWorkReplayAuthorizesOriginalPersistedWorkspace(t *testing.T) {
	m, state := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	original := ids.NewOp()
	inside, release := make(chan struct{}), make(chan struct{})
	first := make(chan op.Result, 1)
	go func() {
		first <- m.Idempotent(ctx, "person", "same-key", "exec.run", original, nil, func() op.Result {
			close(inside)
			<-release
			return m.Start(ctx, Spec{Op: original, Name: "exec.run", Plugin: "exec", Principal: "person", Workspace: "ws_a"}, func(context.Context, any, host.WorkHandle) (any, error) { return "private A", nil }, nil)
		})
	}()
	<-inside
	waitCtx := &replayWaitContext{Context: ctx, entered: make(chan struct{})}
	second := make(chan op.Result, 1)
	replayed := false
	go func() {
		second <- m.Start(waitCtx, Spec{Op: ids.NewOp(), Name: "exec.run", Plugin: "exec", Principal: "person", Workspace: "ws_b", IdempotencyKey: "same-key", OnReplay: func(c context.Context, operation ids.OpID) error {
			replayed = true
			var workspace string
			if err := state.DB().QueryRowContext(c, `SELECT workspace FROM work WHERE op=?`, operation).Scan(&workspace); err != nil {
				return err
			}
			if workspace != "ws_b" {
				return errs.New(errs.PermissionDenied, "original_scope_denied", "没有原任务项目权限")
			}
			return nil
		}}, func(context.Context, any, host.WorkHandle) (any, error) {
			t.Error("duplicate handler started")
			return nil, nil
		}, nil)
	}()
	// Done 在 Idempotent 已看到正在仲裁的同键调用后才会被读取。
	select {
	case <-waitCtx.entered:
	case <-ctx.Done():
		t.Fatal("second call never entered the same-key wait")
	}
	close(release)
	winner := <-first
	if winner.Err != nil {
		t.Fatal(winner.Err)
	}
	if _, err := m.Wait(ctx, winner.Data.(op.WorkResult).Work); err != nil {
		t.Fatal(err)
	}
	denied := <-second
	if !replayed || denied.Err == nil || denied.Err.Reason != "original_scope_denied" || denied.Data != nil || denied.Op == original {
		t.Fatalf("concurrent replay exposed original task: %+v replayed=%v", denied, replayed)
	}
	if _, err := state.DB().ExecContext(ctx, `UPDATE idempotency SET result=NULL WHERE principal='person' AND key='same-key'`); err != nil {
		t.Fatal(err)
	}
	denied = m.Idempotent(ctx, "person", "same-key", "exec.run", ids.NewOp(), func(context.Context, ids.OpID) error {
		return errs.New(errs.PermissionDenied, "pending_scope_denied", "未保存结果的原操作也须授权")
	}, func() op.Result { t.Error("pending key was executed twice"); return op.Result{} })
	if denied.Err == nil || denied.Err.Reason != "pending_scope_denied" || denied.Op == original {
		t.Fatalf("pending replay bypassed authorization: %+v", denied)
	}
}
