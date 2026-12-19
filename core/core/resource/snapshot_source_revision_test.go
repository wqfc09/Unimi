package resource

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	"github.com/wqfc09/unimi/core/core/work"
)

func snapshotRevisionFixture(t *testing.T) (fixture, Workspace, *snapshotFixtureStore, *Snapshots) {
	t.Helper()
	f := setup(t)
	mkdir(t, filepath.Join(f.root, "project"))
	ws, err := f.manager.Register(f.ctx, input("project", "project"))
	if err != nil {
		t.Fatal(err)
	}
	store := &snapshotFixtureStore{name: "local", items: make(map[string]snapshot.SnapInfo)}
	s, err := NewSnapshots(f.manager, []host.RoleRef{{Provider: "fixture", Impl: store}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfigurePlacement(f.ctx, ws.ID, "fixture", 0); err != nil {
		t.Fatal(err)
	}
	return f, ws, store, s
}

func TestSnapshotCreationChecksArchivedBytesAndReconcilesOriginalRevision(t *testing.T) {
	f, ws, store, s := snapshotRevisionFixture(t)
	payload := filepath.Join(ws.SourcePath, "payload")
	if err := os.WriteFile(payload, []byte("A\x00"), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := f.manager.SourceRevision(f.ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	store.capture = func(path string) ([]byte, error) {
		if err := os.WriteFile(path, []byte("B\x00"), 0600); err != nil {
			return nil, err
		}
		data, err := os.ReadFile(path)
		if writeErr := os.WriteFile(path, []byte("A\x00"), 0600); writeErr != nil {
			return nil, writeErr
		}
		return data, err
	}
	m := work.New(f.state)
	create := func(ctx context.Context, _ any, handle host.WorkHandle) (any, error) {
		return s.Create(ctx, SnapshotCreateInput{Workspace: ws.ID}, handle)
	}
	_, rejected := runSnapshotRevisionWork(t, f, m, ws.ID, "snapshot.create", create)
	if rejected.Err == nil || rejected.Err.Reason != "snapshot_source_revision_mismatch" || rejected.Err.SideEffect != errs.SideEffectDone {
		t.Fatalf("回读内容与创建时的摘要不同：%+v", rejected.Err)
	}
	rejectedSnapshot, err := s.record(f.ctx, ws.ID, "S-0001")
	if err != nil || rejectedSnapshot.Locations[0].State != "failed" {
		t.Fatalf("错误备份位置不应成功：%+v %v", rejectedSnapshot, err)
	}
	assertSnapshotRevision(t, f, ws.ID, "S-0001", "")

	store.capture = nil
	store.restoreError = errs.New(errs.Unavailable, "fixture_restore_failed", "本次测试暂不可读取固定快照")
	workID, unknown := runSnapshotRevisionWork(t, f, m, ws.ID, "snapshot.create", create)
	if unknown.Err == nil || unknown.Err.Code != errs.UnknownOutcome {
		t.Fatalf("固定内容尚未能读取：%+v", unknown.Err)
	}
	if err := os.WriteFile(payload, []byte("B\x00"), 0600); err != nil {
		t.Fatal(err)
	}
	store.restoreError = nil
	restarted := work.New(f.state)
	original := store.items["S-0002"]
	incorrect := original
	incorrect.NativeID = "fixture:local:changed-S-0002"
	store.items["S-0002"] = incorrect
	store.payloads[incorrect.NativeID] = store.payloads[original.NativeID]
	for _, nativeID := range []any{original.NativeID, nil, incorrect.NativeID} {
		if _, err := f.state.DB().Exec(`UPDATE res_snapshot_location SET native_id=? WHERE workspace=? AND snapshot='S-0002' AND location='local'`, nativeID, ws.ID); err != nil {
			t.Fatal(err)
		}
		if err := restarted.Recover(f.ctx, map[string]host.Reconciler{"snapshots": s}); err != nil {
			t.Fatal(err)
		}
		stillUnknown, err := restarted.Get(f.ctx, workID)
		if err != nil || stillUnknown.State != string(work.Unknown) {
			t.Fatalf("同内容的不同原生编号误推进原任务，已有回执 %v：%+v %v", nativeID, stillUnknown, err)
		}
		assertSnapshotRevision(t, f, ws.ID, "S-0002", "")
	}
	if _, err := f.state.DB().Exec(`UPDATE res_snapshot_location SET native_id=? WHERE workspace=? AND snapshot='S-0002' AND location='local'`, original.NativeID, ws.ID); err != nil {
		t.Fatal(err)
	}
	store.items["S-0002"] = original
	if err := restarted.Recover(f.ctx, map[string]host.Reconciler{"snapshots": s}); err != nil {
		t.Fatal(err)
	}
	record, err := restarted.Get(f.ctx, workID)
	if err != nil || record.State != string(work.Succeeded) || store.pushes != 2 {
		t.Fatalf("重启应完成原任务且不重新备份：%+v %v", record, err)
	}
	assertSnapshotRevision(t, f, ws.ID, "S-0002", a)
	if _, err := f.state.DB().Exec(`UPDATE res_snapshot SET source_revision='changed' WHERE workspace=? AND id='S-0002'`, ws.ID); err == nil {
		t.Fatal("已绑定的源版本被覆盖")
	}
}

func TestLegacySnapshotVerifyNeedsOriginalImmutableReceipt(t *testing.T) {
	f, ws, store, s := snapshotRevisionFixture(t)
	payload := filepath.Join(ws.SourcePath, "payload")
	if err := os.WriteFile(payload, []byte("archived"), 0600); err != nil {
		t.Fatal(err)
	}
	want, err := f.manager.SourceRevision(f.ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	m := work.New(f.state)
	for i := range 3 {
		_, created := runSnapshotRevisionWork(t, f, m, ws.ID, "snapshot.create", func(ctx context.Context, _ any, w host.WorkHandle) (any, error) {
			placements, err := s.placements(ctx, ws.ID)
			if err != nil {
				return nil, err
			}
			id, err := s.allocate(ctx, ws.ID, w, placements)
			if err != nil {
				return nil, err
			}
			plan := snapshotPlan{Operation: "snapshot.create", Workspace: ws.ID, Snapshot: id, Targets: placements}
			attempt, err := w.Intent("snapshot.plan", plan)
			if err != nil {
				return nil, err
			}
			err = s.writeLocation(ctx, plan, placements[0], nil, ws.SourcePath, w)
			if i == 1 && err == nil {
				// 模拟旧库中已验证位置仍在，但原创建已无可验证的回执。
				err = errs.New(errs.Conflict, "fixture_missing_original_receipt", "缺少原创建回执")
			}
			return s.finishPlan(ctx, plan, w, attempt, err)
		})
		if (created.Err != nil) != (i == 1) {
			t.Fatalf("旧版测试夹具创建异常：%+v", created.Err)
		}
	}
	if err := os.WriteFile(payload, []byte("current!"), 0600); err != nil {
		t.Fatal(err)
	}
	replaced := store.items["S-0003"]
	replaced.NativeID = "fixture:local:changed-S-0003"
	store.items["S-0003"] = replaced
	for _, id := range []string{"S-0001", "S-0002", "S-0003"} {
		assertSnapshotRevision(t, f, ws.ID, id, "")
		_, verified := runSnapshotRevisionWork(t, f, m, ws.ID, "snapshot.verify", func(ctx context.Context, _ any, w host.WorkHandle) (any, error) {
			return s.Verify(ctx, SnapshotLocationInput{Workspace: ws.ID, Snapshot: id, Location: "local"}, w)
		})
		if id == "S-0003" {
			if verified.Err == nil || verified.Err.Reason != "snapshot_historical_receipt_mismatch" {
				t.Fatalf("已替换原生编号的旧快照误验证：%+v", verified.Err)
			}
		} else if verified.Err != nil {
			t.Fatalf("旧版的普通校验失败：%+v", verified.Err)
		}
	}
	assertSnapshotRevision(t, f, ws.ID, "S-0001", want)
	assertSnapshotRevision(t, f, ws.ID, "S-0002", "")
	assertSnapshotRevision(t, f, ws.ID, "S-0003", "")
}

func runSnapshotRevisionWork(t *testing.T, f fixture, m *work.Manager, workspace, name string, handler op.Handler) (ids.WorkID, op.Result) {
	t.Helper()
	started := m.Start(f.ctx, work.Spec{Op: ids.NewOp(), Name: name, Plugin: "snapshots", Workspace: workspace}, handler, nil)
	if started.Err != nil {
		t.Fatal(started.Err)
	}
	id := started.Data.(op.WorkResult).Work
	result, err := m.Wait(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return id, result
}

func assertSnapshotRevision(t *testing.T, f fixture, workspace, id, want string) {
	t.Helper()
	var got *string
	if err := f.state.DB().QueryRow(`SELECT source_revision FROM res_snapshot WHERE workspace=? AND id=?`, workspace, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got == nil && want == "" || got != nil && *got == want {
		return
	}
	t.Fatalf("快照 %s 摘要为 %v，预期 %q", id, got, want)
}
