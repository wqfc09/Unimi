package work

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
)

func TestResumeOnlyRecoveredSuccessfulPrefix(t *testing.T) {
	ctx := context.Background()
	m, s := setup(t)
	original := insertRecoverable(t, s, "echo", "echo:bound")
	if _, err := s.DB().Exec(`INSERT INTO work_plan(work,plan) VALUES(?, '["private-command"]')`, original.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.Recover(ctx, nil); err != nil {
		t.Fatal(err)
	}
	record, err := m.Get(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	prepare := func(plan json.RawMessage, history []host.AttemptRecord) (op.Handler, any, error) {
		if string(plan) != `["private-command"]` || len(history) != 1 || history[0].State != "succeeded" {
			t.Fatal("续跑计划或已完成步骤不符")
		}
		return func(ctx context.Context, _ any, h host.WorkHandle) (any, error) {
			<-release
			h.Stage("finish", &host.Progress{Done: 2, Total: 2})
			next, err := h.Intent("echo.write", nil)
			if err != nil {
				return nil, err
			}
			return "complete", h.Outcome(next, "done", nil)
		}, nil, nil
	}
	assertCode(t, m.Resume(ctx, record, "", prepare), errs.Precondition)
	if err := m.Outcome(ctx, original.ID, original.Attempts[0].ID, "done", nil); err != nil {
		t.Fatal(err)
	}
	changed := record
	changed.ConfigVersion++
	assertCode(t, m.Resume(ctx, changed, "", prepare), errs.Conflict)
	if err := m.Resume(ctx, record, "", prepare); err != nil {
		t.Fatal(err)
	}
	assertCode(t, m.Resume(ctx, record, "", prepare), errs.Precondition)
	close(release)
	result, err := m.Wait(ctx, record.ID)
	if err != nil || result.Err != nil || result.Op != original.Op {
		t.Fatalf("续跑结果 %+v %v", result, err)
	}
	final, err := m.Get(ctx, record.ID)
	if err != nil || len(final.Attempts) != 2 || final.Progress == nil || final.Progress.Done != 2 || final.State != "succeeded" {
		t.Fatalf("续跑记录 %+v %v", final, err)
	}
	var finished bool
	if err := s.DB().QueryRow(`SELECT ended_at IS NOT NULL AND code IS NULL AND NOT EXISTS (SELECT 1 FROM work_plan WHERE work=?) FROM op_log WHERE id=?`, record.ID, record.Op).Scan(&finished); err != nil || !finished {
		t.Fatalf("原操作未结束或计划未清理 %v", err)
	}
}

func TestPlanPrivateAndUnknownCannotResume(t *testing.T) {
	ctx := context.Background()
	m, s := setup(t)
	spec := Spec{Op: ids.NewOp(), Name: "echo.write", Plugin: "echo", Plan: json.RawMessage(`["private-command"]`)}
	id := workID(t, m.Start(ctx, spec, func(context.Context, any, host.WorkHandle) (any, error) { return nil, unknown("uncertain") }, nil))
	if _, err := m.Wait(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := m.Recover(ctx, nil); err != nil {
		t.Fatal(err)
	}
	record, err := m.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(record)
	if err != nil || strings.Contains(string(raw), "private-command") {
		t.Fatal("通用任务记录泄露计划或编码失败")
	}
	var plan string
	if err := s.DB().QueryRow(`SELECT plan FROM work_plan WHERE work=?`, id).Scan(&plan); err != nil || plan != string(spec.Plan) {
		t.Fatal("计划未独立保存")
	}
	assertCode(t, m.Resume(ctx, record, "", func(json.RawMessage, []host.AttemptRecord) (op.Handler, any, error) {
		t.Fatal("未知结果不能续跑")
		return nil, nil, nil
	}), errs.Precondition)
}
