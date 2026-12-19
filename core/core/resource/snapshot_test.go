package resource

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	"github.com/wqfc09/unimi/core/core/work"
)

// snapshotFixtureStore 只验证 Core 的编号、身份绑定与调用顺序；真实 restic 位于根 integration。
type snapshotFixtureStore struct {
	name           string
	mu             sync.Mutex
	items          map[string]snapshot.SnapInfo
	payloads       map[string][]byte
	pushes, copies int
	copyError      error
	restoreError   error
	capture        func(path string) ([]byte, error)
}

func (s *snapshotFixtureStore) Location() string { return s.name }
func (*snapshotFixtureStore) Access() string     { return "direct" }
func (s *snapshotFixtureStore) List(_ context.Context, _ string) ([]snapshot.SnapInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []snapshot.SnapInfo{}
	for _, i := range s.items {
		out = append(out, i)
	}
	return out, nil
}
func (s *snapshotFixtureStore) Push(_ context.Context, ws, src string, meta snapshot.SnapMeta, w host.WorkHandle) (snapshot.SnapInfo, error) {
	a, err := w.Intent("fixture.backup", map[string]string{"workspace": ws, "snapshot": meta.Snapshot})
	if err != nil {
		return snapshot.SnapInfo{}, err
	}
	read := os.ReadFile
	if s.capture != nil {
		read = s.capture
	}
	payload, err := read(filepath.Join(src, "payload"))
	if err != nil && !os.IsNotExist(err) {
		return snapshot.SnapInfo{}, err
	}
	info := snapshot.SnapInfo{Snapshot: meta.Snapshot, NativeID: "fixture:" + s.name + ":" + meta.Snapshot, Size: 8, CreatedAt: time.Now().UTC()}
	s.mu.Lock()
	if s.payloads == nil {
		s.payloads = map[string][]byte{}
	}
	s.items[meta.Snapshot] = info
	s.payloads[info.NativeID] = payload
	s.pushes++
	s.mu.Unlock()
	return info, w.Outcome(a, info, nil)
}
func (s *snapshotFixtureStore) CopyFrom(ctx context.Context, ws, id string, src snapshot.Store, w host.WorkHandle) (snapshot.SnapInfo, error) {
	if s.copyError != nil {
		return snapshot.SnapInfo{}, s.copyError
	}
	info, err := observeStore(ctx, src, ws, id)
	if err != nil {
		return snapshot.SnapInfo{}, err
	}
	a, err := w.Intent("fixture.copy", map[string]string{"workspace": ws, "snapshot": id})
	if err != nil {
		return snapshot.SnapInfo{}, err
	}
	info.NativeID = "fixture:" + s.name + ":" + id
	s.mu.Lock()
	s.items[id] = info
	s.copies++
	s.mu.Unlock()
	return info, w.Outcome(a, info, nil)
}
func (*snapshotFixtureStore) Verify(context.Context, string, string) (snapshot.VerifyResult, error) {
	return snapshot.VerifyResult{OK: true}, nil
}
func (*snapshotFixtureStore) ReadFile(context.Context, string, string, string) (io.ReadCloser, snapshot.Info, error) {
	panic("unexpected ReadFile")
}
func (*snapshotFixtureStore) Restore(context.Context, string, string, string, host.WorkHandle) error {
	panic("unexpected Restore")
}
func (s *snapshotFixtureStore) RestoreNative(_ context.Context, _, nativeID, dst string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.restoreError != nil {
		return s.restoreError
	}
	payload, ok := s.payloads[nativeID]
	if !ok {
		return errs.New(errs.NotFound, "fixture_snapshot_missing", "缺少固定测试快照")
	}
	if err := os.Mkdir(dst, 0700); err != nil {
		return err
	}
	if payload != nil {
		return os.WriteFile(filepath.Join(dst, "payload"), payload, 0600)
	}
	return nil
}
func (*snapshotFixtureStore) Forget(context.Context, string, string) error {
	panic("unexpected Forget")
}

func TestSnapshotNumberingAggregationAndAuthority(t *testing.T) {
	f := setup(t)
	mkdir(t, filepath.Join(f.root, "project"))
	ws, err := f.manager.Register(f.ctx, input("project", "project"))
	if err != nil {
		t.Fatal(err)
	}
	a := &snapshotFixtureStore{name: "local", items: map[string]snapshot.SnapInfo{}}
	b := &snapshotFixtureStore{name: "secondary", items: map[string]snapshot.SnapInfo{}}
	s, err := NewSnapshots(f.manager, []host.RoleRef{{Provider: "store-local", Impl: a}, {Provider: "store-secondary", Impl: b}})
	if err != nil {
		t.Fatal(err)
	}
	for i, provider := range []string{"store-local", "store-secondary"} {
		if err := s.ConfigurePlacement(f.ctx, ws.ID, provider, i); err != nil {
			t.Fatal(err)
		}
	}
	m := work.New(f.state)
	start := func() ids.WorkID {
		result := m.Start(f.ctx, work.Spec{Op: ids.NewOp(), Name: "snapshot.create", Plugin: "snapshots", Workspace: ws.ID}, func(ctx context.Context, _ any, w host.WorkHandle) (any, error) {
			return s.Create(ctx, SnapshotCreateInput{Workspace: ws.ID, Note: "测试备注，仅保存在任务计划"}, w)
		}, nil)
		if result.Err != nil {
			t.Fatal(result.Err)
		}
		return result.Data.(op.WorkResult).Work
	}
	idsList := []ids.WorkID{}
	for range 4 {
		idsList = append(idsList, start())
	}
	seen := map[string]bool{}
	for _, id := range idsList {
		result, err := m.Wait(f.ctx, id)
		if err != nil || result.Err != nil {
			t.Fatalf("并发创建: %+v %v", result, err)
		}
		record, err := m.Get(f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := snapshotWorkPlan(record)
		if err != nil {
			t.Fatal(err)
		}
		seen[plan.Snapshot] = true
		if len(plan.Targets) != 2 || plan.Targets[0].Provider != "store-local" || plan.Targets[1].Provider != "store-secondary" {
			t.Fatalf("提供者未固定: %+v", plan)
		}
		for _, attempt := range record.Attempts {
			if attempt.State != "succeeded" {
				t.Fatalf("未完成尝试: %+v", attempt)
			}
		}
	}
	for i := 1; i <= 4; i++ {
		if !seen[fmt.Sprintf("S-%04d", i)] {
			t.Fatalf("编号缺失: %+v", seen)
		}
	}
	if a.pushes != 4 || b.pushes != 0 || b.copies != 4 {
		t.Fatalf("重复读取源目录: a.push=%d b.push=%d b.copy=%d", a.pushes, b.pushes, b.copies)
	}
	existingPush := m.Start(f.ctx, work.Spec{Op: ids.NewOp(), Name: "snapshot.push", Plugin: "snapshots", Workspace: ws.ID}, func(ctx context.Context, _ any, w host.WorkHandle) (any, error) {
		return s.Push(ctx, SnapshotLocationInput{Workspace: ws.ID, Snapshot: "S-0001", Location: "local"}, w)
	}, nil)
	if existingPush.Err != nil {
		t.Fatal(existingPush.Err)
	}
	pushed, err := m.Wait(f.ctx, existingPush.Data.(op.WorkResult).Work)
	if err != nil || pushed.Err != nil || a.pushes != 4 {
		t.Fatalf("已有目标重复Push源目录: %+v %v", pushed, err)
	}
	if count(t, f.state, `SELECT count(*) FROM res_snapshot_location WHERE state='verified'`) != 8 {
		t.Fatal("整体成功时存在未验证位置")
	}
	current, err := f.manager.Workspace(f.ctx, ws.ID)
	if err != nil || current.LatestSnapshot == nil || *current.LatestSnapshot != "S-0004" {
		t.Fatalf("最新编号回退: %+v %v", current, err)
	}
	b.copyError = errs.New(errs.Unavailable, "fixture_copy_unavailable", "测试目标不可达")
	partial, err := m.Wait(f.ctx, start())
	if err != nil || partial.Err == nil || partial.Err.SideEffect != errs.SideEffectDone {
		t.Fatalf("部分成功结果不准确: %+v %v", partial, err)
	}
	partialRecord, err := s.record(f.ctx, ws.ID, "S-0005")
	if err != nil {
		t.Fatal(err)
	}
	if partialRecord.Locations[0].State != "verified" || partialRecord.Locations[1].State != "unreachable" {
		t.Fatalf("未保留成功源及失败目标: %+v", partialRecord)
	}
	b.copyError = nil
	if _, err := f.state.DB().Exec(`UPDATE res_workspace SET authority_state='temporary' WHERE id=?`, ws.ID); err != nil {
		t.Fatal(err)
	}
	rejected, err := m.Wait(f.ctx, start())
	if err != nil || rejected.Err == nil || rejected.Err.Reason != "not_authority" {
		t.Fatalf("临时权威错误分配正式编号: %+v %v", rejected, err)
	}
	if _, err := f.state.DB().Exec(`UPDATE res_workspace SET authority_state='online' WHERE id=?`, ws.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`CREATE TRIGGER reject_snapshot_event BEFORE INSERT ON outbox WHEN NEW.type='snapshot.created' BEGIN SELECT RAISE(FAIL,'fixture snapshot event failure'); END`); err != nil {
		t.Fatal(err)
	}
	rejected, err = m.Wait(f.ctx, start())
	if err != nil || rejected.Err == nil {
		t.Fatalf("事件写入失败未回滚: %+v %v", rejected, err)
	}
	if count(t, f.state, `SELECT count(*) FROM res_snapshot`) != 5 || count(t, f.state, `SELECT next_snapshot_seq FROM res_workspace`) != 6 {
		t.Fatal("失败事务消耗了编号或留下快照")
	}
	for _, def := range s.Definitions() {
		if def.Resource == nil {
			t.Fatalf("操作缺少工作区范围: %s", def.Name)
		}
	}
	if err := s.ConfigurePlacement(f.ctx, ws.ID, "store-local", 9); reason(err) != "placement_already_configured" {
		t.Fatalf("位置身份被静默更新: %v", err)
	}
	if errs.Normalize(snapshotWorkRequired()).Code != errs.Precondition {
		t.Fatal("写入未要求 Work")
	}
}
