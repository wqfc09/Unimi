package resource

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	"github.com/wqfc09/unimi/core/core/work"
)

type uncertainRestoreStore struct {
	*snapshotFixtureStore
}

func (s *uncertainRestoreStore) Restore(ctx context.Context, ws, id, dst string, w host.WorkHandle) error {
	a, err := w.Intent("fixture.restore", map[string]string{"workspace": ws, "snapshot": id, "destination": dst})
	if err != nil {
		return err
	}
	unknown := errs.New(errs.UnknownOutcome, "restore_interrupted", "测试恢复结果未核实")
	if err := w.Outcome(a, nil, unknown); err != nil {
		return err
	}
	return unknown
}

func TestSnapshotRestoreKeepsInterruptedWorkUnknown(t *testing.T) {
	f := setup(t)
	mkdir(t, filepath.Join(f.root, "project"))
	ws, err := f.manager.Register(f.ctx, input("project", "project"))
	if err != nil {
		t.Fatal(err)
	}
	store := &uncertainRestoreStore{snapshotFixtureStore: &snapshotFixtureStore{name: "local", items: map[string]snapshot.SnapInfo{}}}
	snapshots, err := NewSnapshots(f.manager, []host.RoleRef{{Provider: "store-local", Impl: store}})
	if err != nil {
		t.Fatal(err)
	}
	if err := snapshots.ConfigurePlacement(f.ctx, ws.ID, "store-local", 0); err != nil {
		t.Fatal(err)
	}
	manager := work.New(f.state)
	created := manager.Start(f.ctx, work.Spec{Op: ids.NewOp(), Name: "snapshot.create", Plugin: "snapshots", Workspace: ws.ID}, func(ctx context.Context, _ any, handle host.WorkHandle) (any, error) {
		return snapshots.Create(ctx, SnapshotCreateInput{Workspace: ws.ID}, handle)
	}, nil)
	if created.Err != nil {
		t.Fatal(created.Err)
	}
	createdResult, err := manager.Wait(f.ctx, created.Data.(op.WorkResult).Work)
	if err != nil || createdResult.Err != nil {
		t.Fatalf("fixture snapshot create: %+v %v", createdResult, err)
	}
	id := "S-0001"

	started := manager.Start(f.ctx, work.Spec{Op: ids.NewOp(), Name: "snapshot.restore", Plugin: "snapshots", Workspace: ws.ID}, func(ctx context.Context, _ any, handle host.WorkHandle) (any, error) {
		return snapshots.Restore(ctx, SnapshotRestoreInput{Workspace: ws.ID, Snapshot: id, Dst: filepath.Join(ws.SourcePath, "restored")}, handle)
	}, nil)
	if started.Err != nil {
		t.Fatal(started.Err)
	}
	workID := started.Data.(op.WorkResult).Work
	result, err := manager.Wait(f.ctx, workID)
	if err != nil || result.Err == nil || result.Err.Code != errs.UnknownOutcome {
		t.Fatalf("中断恢复没有保留 unknown：%+v %v", result, err)
	}
	record, err := manager.Get(f.ctx, workID)
	if err != nil || record.State != string(work.Unknown) {
		t.Fatalf("恢复 Work 状态被推断为终态：%+v %v", record, err)
	}
	if err := manager.Recover(f.ctx, map[string]host.Reconciler{"snapshots": snapshots}); err != nil {
		t.Fatalf("恢复器处理未知 restore：%v", err)
	}
	record, err = manager.Get(f.ctx, workID)
	if err != nil || record.State != string(work.Unknown) {
		t.Fatalf("无证据恢复不再保持 unknown：%+v %v", record, err)
	}
	if len(record.Attempts) != 2 || record.Attempts[0].Kind != "snapshot.restore" || record.Attempts[0].State != "unknown" {
		t.Fatalf("Core 未记录恢复尝试：%+v", record.Attempts)
	}
}
