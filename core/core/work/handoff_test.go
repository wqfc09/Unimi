package work

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
)

func TestHandoffFencesOldPlanWorker(t *testing.T) {
	ctx := t.Context()
	old, s := setup(t)
	ready := make(chan host.WorkHandle, 1)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	id := workID(t, old.Start(ctx, Spec{Op: ids.NewOp(), Name: "echo.batch", Plugin: "echo", Plan: json.RawMessage(`{}`)}, func(ctx context.Context, _ any, h host.WorkHandle) (any, error) {
		ready <- h
		<-release
		return "obsolete", nil
	}, nil))
	stale := <-ready
	current := New(s)
	if err := current.Recover(ctx, nil); err != nil {
		t.Fatal(err)
	}
	record, err := current.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	attempted := make(chan host.AttemptID, 1)
	finish := make(chan struct{})
	defer func() {
		select {
		case <-finish:
		default:
			close(finish)
		}
	}()
	err = current.Resume(ctx, record, "", func(json.RawMessage, []host.AttemptRecord) (op.Handler, any, error) {
		return func(ctx context.Context, _ any, h host.WorkHandle) (any, error) {
			a, err := h.Intent("echo.read", nil)
			if err != nil {
				attempted <- ""
				return nil, err
			}
			attempted <- a
			<-finish
			return "new", h.Outcome(a, "new", nil)
		}, nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt := <-attempted
	if attempt == "" {
		t.Fatal("新执行者无法登记意图")
	}
	_, err = stale.Intent("echo.write", nil)
	assertCode(t, err, errs.Conflict)
	assertCode(t, stale.Outcome(attempt, "obsolete", nil), errs.Conflict)
	stale.Stage("obsolete", nil)
	close(release)
	_, err = old.Wait(ctx, id)
	assertCode(t, err, errs.Conflict)
	close(finish)
	result, err := current.Wait(ctx, id)
	if err != nil || result.Err != nil || result.Data != "new" {
		t.Fatal(result, err)
	}
	r, err := current.Get(ctx, id)
	if err != nil || r.Stage == "obsolete" || len(r.Attempts) != 1 || r.Attempts[0].State != "succeeded" {
		t.Fatal(r, err)
	}
}
