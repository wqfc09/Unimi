package integration_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/registry"
	"github.com/wqfc09/unimi/core/core/resource"
	"github.com/wqfc09/unimi/core/core/work"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
	"github.com/wqfc09/unimi/plugins/storage-restic"
)

type snapshotTestSecrets map[string][]byte

func (s snapshotTestSecrets) Get(_ context.Context, ref string) ([]byte, error) {
	return append([]byte(nil), s[ref]...), nil
}

func TestSnapshotResourcesRealResticRecovery(t *testing.T) {
	binary := os.Getenv("UNIMI_RESTIC_BINARY")
	if binary == "" {
		t.Skip("设置UNIMI_RESTIC_BINARY以运行真实双位置资源聚合验收")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("restic路径必须为绝对路径")
	}
	ctx, state, _, _ := runtime(t, registry.Options{})
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	root := t.TempDir()
	sourceRoot := filepath.Join(root, "workspaces")
	project := filepath.Join(sourceRoot, "project")
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "message.txt"), []byte("first snapshot\n"), 0600); err != nil {
		t.Fatal(err)
	}
	src, err := files.New(sourceRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := src.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	resources, err := resource.New(ctx, state, t.TempDir(), "node_test", "minimal", sourceRoot, src)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := resources.Register(ctx, resource.RegisterInput{Workspace: "ws_snapshot", Label: "snapshot", PathName: "snapshot", Kind: "plain", Node: "node_test", Path: "project"})
	if err != nil {
		t.Fatal(err)
	}
	secrets := snapshotTestSecrets{"secret://snapshot/test": []byte("isolated-fixture-only-password")}
	newStore := func(location, binaryPath string) *restic.Store {
		store, err := restic.New(restic.Config{PluginID: "restic-" + location, Binary: binaryPath, Location: location, Access: "direct", Repositories: map[string]restic.Repository{ws.ID: {Path: filepath.Join(root, "repo-"+location), PasswordRef: "secret://snapshot/test"}}}, secrets)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	a, b := newStore("local", binary), newStore("secondary", binary)
	manager := work.New(state)
	start := func(m *work.Manager, name string, handler op.Handler) ids.WorkID {
		result := m.Start(ctx, work.Spec{Op: ids.NewOp(), Name: name, Plugin: "snapshots", Workspace: ws.ID}, handler, nil)
		if result.Err != nil {
			t.Fatal(result.Err)
		}
		return result.Data.(op.WorkResult).Work
	}
	wait := func(m *work.Manager, id ids.WorkID) op.Result {
		result, err := m.Wait(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	initID := start(manager, "fixture.init", func(ctx context.Context, _ any, w host.WorkHandle) (any, error) {
		if err := a.Init(ctx, ws.ID, nil, w); err != nil {
			return nil, err
		}
		return nil, b.Init(ctx, ws.ID, a, w)
	})
	if result := wait(manager, initID); result.Err != nil {
		t.Fatal(result.Err)
	}
	newSnapshots := func(secondary *restic.Store) *resource.Snapshots {
		s, err := resource.NewSnapshots(resources, []host.RoleRef{{Provider: "restic-local", Impl: a}, {Provider: "restic-secondary", Impl: secondary}})
		if err != nil {
			t.Fatal(err)
		}
		for i, provider := range []string{"restic-local", "restic-secondary"} {
			if err := s.ConfigurePlacement(ctx, ws.ID, provider, i); err != nil {
				t.Fatal(err)
			}
		}
		return s
	}
	snapshots := newSnapshots(b)
	create := func(s *resource.Snapshots) op.Handler {
		return func(ctx context.Context, _ any, w host.WorkHandle) (any, error) {
			return s.Create(ctx, resource.SnapshotCreateInput{Workspace: ws.ID, Note: "真实双位置验收"}, w)
		}
	}
	firstID := start(manager, "snapshot.create", create(snapshots))
	first := wait(manager, firstID)
	if first.Err != nil {
		t.Fatal(first.Err)
	}
	list, err := snapshots.List(ctx, ws.ID)
	if err != nil || len(list) != 1 || list[0].Snapshot != "S-0001" {
		t.Fatalf("首次聚合: %+v %v", list, err)
	}
	for _, location := range list[0].Locations {
		if location.State != "verified" {
			t.Fatalf("成功位置未验证: %+v", location)
		}
	}
	// 包装器只记录copy进程PID，随后exec原二进制；密码继续经匿名FD传递。
	pidPath := filepath.Join(root, "copy.pid")
	armedPath := filepath.Join(root, "kill-copy")
	wrapper := filepath.Join(root, "restic-copy-probe")
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
	script := "#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = copy ] && [ -f " + quote(armedPath) + " ]; then\n    echo $$ > " + quote(pidPath) + "\n  fi\ndone\nexec " + quote(binary) + " \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(armedPath, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	large := make([]byte, 32<<20)
	if _, err := rand.Read(large); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "large.txt"), large, 0600); err != nil {
		t.Fatal(err)
	}
	clear(large)
	faultStore := newStore("secondary", wrapper)
	faultSnapshots := newSnapshots(faultStore)
	secondID := start(manager, "snapshot.create", create(faultSnapshots))
	deadline := time.Now().Add(time.Minute)
	pid := 0
	lockSeen := false
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidPath); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		locks, err := os.ReadDir(filepath.Join(root, "repo-secondary", "locks"))
		if pid > 0 && err == nil && len(locks) > 0 {
			lockSeen = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !lockSeen {
		t.Fatal("未观察到真实copy进程与仓库锁")
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	second := wait(manager, secondID)
	if second.Err == nil || second.Err.Code != errs.UnknownOutcome {
		t.Fatalf("中断后错误整体成功: %+v", second)
	}
	if err := os.Remove(armedPath); err != nil {
		t.Fatal(err)
	}
	restarted := work.New(state)
	rebuilt := newSnapshots(b)
	if err := restarted.Recover(ctx, map[string]host.Reconciler{"snapshots": rebuilt}); err != nil {
		t.Fatal(err)
	}
	beforeRepair, err := restarted.Get(ctx, secondID)
	if err != nil {
		t.Fatal(err)
	}
	if beforeRepair.State != "unknown" {
		t.Fatalf("目标缺失时错误确定终态: %+v", beforeRepair)
	}
	// 原进程已被确认杀死，仅在本次隔离仓库手工清理其陈旧锁；恢复器不做重试。
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go func() { defer writer.Close(); _, _ = writer.Write(secrets["secret://snapshot/test"]) }()
	unlock := exec.CommandContext(ctx, binary, "--repo", filepath.Join(root, "repo-secondary"), "--password-file", "/dev/fd/3", "--no-cache", "unlock")
	unlock.ExtraFiles = []*os.File{reader}
	unlock.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent", "LANG=C"}
	if err := unlock.Run(); err != nil {
		reader.Close()
		t.Fatal(err)
	}
	reader.Close()
	// 显式修复作为独立任务执行，然后原任务再次观察全体位置的真实结果。
	repairID := start(restarted, "fixture.explicit-copy-repair", func(ctx context.Context, _ any, w host.WorkHandle) (any, error) {
		return b.CopyFrom(ctx, ws.ID, "S-0002", a, w)
	})
	if repaired := wait(restarted, repairID); repaired.Err != nil {
		t.Fatal(repaired.Err)
	}
	if err := restarted.Recover(ctx, map[string]host.Reconciler{"snapshots": rebuilt}); err != nil {
		t.Fatal(err)
	}
	afterRepair, err := restarted.Get(ctx, secondID)
	if err != nil {
		t.Fatal(err)
	}
	if afterRepair.State != "succeeded" {
		t.Fatalf("真实双位置已完成仍未聚合: %+v", afterRepair)
	}
	final, err := rebuilt.List(ctx, ws.ID)
	if err != nil || len(final) != 2 {
		t.Fatalf("最终登记: %+v %v", final, err)
	}
	for _, record := range final {
		for _, location := range record.Locations {
			if location.State != "verified" {
				t.Fatalf("最终位置未验证: %+v", location)
			}
		}
	}
	dst := filepath.Join(root, "restored")
	restoreID := start(restarted, "fixture.restore", func(ctx context.Context, _ any, w host.WorkHandle) (any, error) {
		return nil, b.Restore(ctx, ws.ID, "S-0001", dst, w)
	})
	if restored := wait(restarted, restoreID); restored.Err != nil {
		t.Fatal(restored.Err)
	}
	restored, err := os.ReadFile(filepath.Join(dst, "message.txt"))
	if err != nil || string(restored) != "first snapshot\n" {
		t.Fatalf("内容改变: %q %v", restored, err)
	}
	evidence := map[string]any{"repositories": 2, "snapshots": final, "copy_killed_after_lock": true, "before_explicit_repair": beforeRepair.State, "after_explicit_repair": afterRepair.State, "automatic_copy_retries": 0, "first_snapshot_restored": string(restored), "work": string(secondID), "core_imports_plugins": false, "test_data_cleanup": "testing.T.TempDir"}
	encoded, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Log(string(encoded))
	if output := os.Getenv("UNIMI_SNAPSHOT_RESOURCE_EVIDENCE"); output != "" {
		if err := os.WriteFile(output, append(encoded, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
