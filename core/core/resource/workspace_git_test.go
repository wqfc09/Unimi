package resource

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fixtureGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	binary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("本机缺少Git二进制")
	}
	cmd := exec.Command(binary, append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = root
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent", "LANG=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid"}
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %v: %v %s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func initFixtureGit(t *testing.T, root string) {
	t.Helper()
	mkdir(t, root)
	fixtureGit(t, root, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("initial\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, root, "add", "tracked.txt")
	fixtureGit(t, root, "commit", "--quiet", "-m", "fixture initial")
}

func TestGitWorkspaceRegistrationStatusAndReopen(t *testing.T) {
	f := setup(t)
	project := filepath.Join(f.root, "git-project")
	initFixtureGit(t, project)
	args := input("git-project", "git-project")
	args.Kind = "git"
	ws, err := f.manager.Register(f.ctx, args)
	if err != nil || ws.LiveRevision == nil {
		t.Fatalf("Git登记: %+v %v", ws, err)
	}
	initial := *ws.LiveRevision
	if initial != "git:"+fixtureGit(t, project, "rev-parse", "HEAD") {
		t.Fatalf("登记HEAD不符: %s", initial)
	}
	indexPath := filepath.Join(project, ".git", "index")
	beforeIndex, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeEvents := count(t, f.state, `SELECT count(*) FROM outbox`)
	clean, err := f.manager.Status(f.ctx, ws.ID)
	if err != nil || clean.Git == nil || clean.Git.Dirty || clean.ExternalChanges == nil || *clean.ExternalChanges || clean.Observation != "git_status" {
		t.Fatalf("初始状态: %+v %v", clean, err)
	}
	if err := os.WriteFile(filepath.Join(project, "tracked.txt"), []byte("external edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "untracked.txt"), []byte("external new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dirty, err := f.manager.Status(f.ctx, ws.ID)
	if err != nil || dirty.Git == nil || !dirty.Git.Dirty || dirty.ExternalChanges == nil || !*dirty.ExternalChanges {
		t.Fatalf("外部改动未观察: %+v %v", dirty, err)
	}
	afterIndex, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	afterInfo, err := os.Stat(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeIndex, afterIndex) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatal("status改写或刷新了用户索引")
	}
	if count(t, f.state, `SELECT count(*) FROM outbox`) != beforeEvents {
		t.Fatal("只读status写入了事件")
	}
	fixtureGit(t, project, "add", "tracked.txt", "untracked.txt")
	fixtureGit(t, project, "commit", "--quiet", "-m", "fixture external commit")
	reopened, err := New(f.ctx, f.state, f.home, "node_test_mac", "minimal", f.root, fixtureSource{f.root})
	if err != nil {
		t.Fatal(err)
	}
	changed, err := reopened.Status(f.ctx, ws.ID)
	if err != nil || changed.Git == nil || changed.Git.Dirty || !changed.Git.HeadChanged || changed.Git.Head == initial || changed.ExternalChanges == nil || !*changed.ExternalChanges {
		t.Fatalf("HEAD变更未观察: %+v %v", changed, err)
	}
	registered, err := reopened.Workspace(f.ctx, ws.ID)
	if err != nil || registered.LiveRevision == nil || *registered.LiveRevision != initial || registered.Version != 1 {
		t.Fatalf("只读观察改变登记基线: %+v %v", registered, err)
	}
}

func TestHybridGitRootAndPlainBoundaries(t *testing.T) {
	f := setup(t)
	project := filepath.Join(f.root, "hybrid-project")
	initFixtureGit(t, project)
	mkdir(t, filepath.Join(project, "child"))
	child := input("hybrid-project/child", "child")
	child.Kind = "git"
	if _, err := f.manager.Register(f.ctx, child); reason(err) != "git_root_required" {
		t.Fatalf("子目录被登记为Git根: %v", err)
	}
	args := input("hybrid-project", "hybrid-project")
	args.Kind = "hybrid"
	ws, err := f.manager.Register(f.ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	status, err := f.manager.Status(f.ctx, ws.ID)
	if err != nil || status.Git == nil || status.Git.Dirty || status.ExternalChanges != nil || status.Observation != "git_only" {
		t.Fatalf("hybrid未知额外目录被判干净: %+v %v", status, err)
	}
	if err := os.WriteFile(filepath.Join(project, "tracked.txt"), []byte("hybrid git edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	status, err = f.manager.Status(f.ctx, ws.ID)
	if err != nil || status.ExternalChanges == nil || !*status.ExternalChanges {
		t.Fatalf("hybrid已知Git改动未报告: %+v %v", status, err)
	}
	plainPath := filepath.Join(f.root, "plain-project")
	mkdir(t, plainPath)
	plain, err := f.manager.Register(f.ctx, input("plain-project", "plain-project"))
	if err != nil {
		t.Fatal(err)
	}
	plainStatus, err := f.manager.Status(f.ctx, plain.ID)
	if err != nil || plainStatus.Git != nil || plainStatus.ExternalChanges != nil || plainStatus.Observation != "not_monitored" {
		t.Fatalf("plain行为回退: %+v %v", plainStatus, err)
	}
	unborn := filepath.Join(f.root, "unborn")
	mkdir(t, unborn)
	fixtureGit(t, unborn, "init", "--quiet")
	unbornArgs := input("unborn", "unborn")
	unbornArgs.Kind = "git"
	if _, err := f.manager.Register(f.ctx, unbornArgs); reason(err) != "git_head_unavailable" {
		t.Fatalf("空HEAD被当成有效版本: %v", err)
	}
	if count(t, f.state, `SELECT count(*) FROM res_workspace`) != 2 {
		t.Fatal("拒绝登记留下了工作区")
	}
}

func TestGitObservationDisablesExecutionAndInheritedEnvironment(t *testing.T) {
	f := setup(t)
	project := filepath.Join(f.root, "project")
	initFixtureGit(t, project)
	marker := filepath.Join(f.home, "unexpected-execution")
	script := filepath.Join(f.home, "probe")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, project, "config", "core.fsmonitor", script)
	hooks := filepath.Join(f.home, "hooks")
	mkdir(t, hooks)
	if err := os.WriteFile(filepath.Join(hooks, "post-index-change"), []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, project, "config", "core.hooksPath", hooks)
	t.Setenv("GIT_DIR", filepath.Join(f.home, "does-not-exist"))
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.fsmonitor")
	t.Setenv("GIT_CONFIG_VALUE_0", script)
	observed, err := observeWorkspaceGit(context.Background(), project)
	if err != nil || observed.Head == "" {
		t.Fatalf("继承环境影响Git观察: %+v %v", observed, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("Git执行了用户机制: %v", err)
	}
	// 属性存在于工作树即可影响status，先确认它不会启动配置的clean过滤器。
	if err := os.WriteFile(filepath.Join(project, ".gitattributes"), []byte("tracked.txt filter=fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, project, "config", "filter.fixture.clean", script)
	if _, err := observeWorkspaceGit(context.Background(), project); reason(err) != "git_external_filter_unsupported" {
		t.Fatalf("属性过滤器路径未拒绝: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("Git执行了clean过滤器: %v", err)
	}
	for _, driver := range []string{"unset", "unspecified"} {
		t.Run(driver, func(t *testing.T) {
			root := filepath.Join(f.root, "driver-"+driver)
			initFixtureGit(t, root)
			marker := filepath.Join(f.home, driver+"-executed")
			probe := filepath.Join(f.home, driver+"-probe")
			if err := os.WriteFile(probe, []byte("#!/bin/sh\ntouch '"+marker+"'\ncat\n"), 0700); err != nil {
				t.Fatal(err)
			}
			fixtureGit(t, root, "config", "filter."+driver+".clean", probe)
			if err := os.WriteFile(filepath.Join(root, ".gitattributes"), []byte("tracked.txt filter="+driver+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			// 与初始内容同为8字节，确保覆盖status可能调用clean来重新比较内容的路径。
			if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("changed\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := observeWorkspaceGit(context.Background(), root); reason(err) != "git_external_filter_unsupported" {
				t.Fatalf("状态词同名driver未拒绝: %v", err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("执行了%s驱动: %v", driver, err)
			}
		})
	}
}
