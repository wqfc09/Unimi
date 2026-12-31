//go:build darwin || linux

package integration

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/unimifs/ledger"
	"github.com/wqfc09/unimi/unimifs/view"
	_ "modernc.org/sqlite"
)

func TestLANLedger(t *testing.T) {
	for _, spec := range []view.Spec{{Kind: "plain"}, {Kind: "git"}, {Kind: "hybrid", Data: []string{"data"}}} {
		t.Run(spec.Kind, func(t *testing.T) { runLANLedger(t, spec) })
	}
}

func runLANLedger(t *testing.T, spec view.Spec) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(dir, path, body string) {
		t.Helper()
		must(os.WriteFile(filepath.Join(dir, path), []byte(body), 0600))
	}
	expect := func(dir, path, body string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, path))
		must(err)
		if string(raw) != body {
			t.Fatalf("%s 读取 %q，预期 %q", path, raw, body)
		}
	}
	dir := t.TempDir()
	src, root := filepath.Join(dir, "source"), filepath.Join(dir, "store")
	must(os.Mkdir(src, 0700))
	must(os.Mkdir(root, 0700))
	write(src, "shared", "initial")
	write(src, "obsolete", "remove")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "user.name=Test", "-c", "user.email=local@test.invalid"}, args...)...)
		cmd.Dir = src
		for _, v := range os.Environ() {
			if !strings.HasPrefix(v, "GIT_") {
				cmd.Env = append(cmd.Env, v)
			}
		}
		cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v %s", args[0], err, out)
		}
		return string(out)
	}
	var original string
	if spec.Kind != "plain" {
		git("init", "--template=")
		git("add", ".")
		git("commit", "-m", "original")
		original = git("rev-parse", "HEAD")
		write(src, "shared", "dirty")
	}
	second := "notes"
	if spec.Kind == "hybrid" {
		second = "data/notes"
		must(os.Mkdir(filepath.Join(src, "data"), 0700))
		write(src, second, "input")
	}
	owner := ledger.Binding{Principal: "owner", Session: "coordinator", Executor: "host"}
	a := ledger.Binding{Principal: "alice", Session: "first", Executor: "worker"}
	b := ledger.Binding{Principal: "bob", Session: "second", Executor: "worker"}
	db, err := sql.Open("sqlite", filepath.Join(dir, "ledger.db"))
	must(err)
	defer db.Close()
	store, err := ledger.Init(ctx, db, root, src, spec, owner)
	must(err)
	main := func() ledger.Branch { t.Helper(); br, err := store.Head(ctx, owner, "main"); must(err); return br }
	base := main()
	left, err := store.Fork(ctx, owner, a)
	must(err)
	right, err := store.Fork(ctx, owner, b)
	must(err)
	t.Log("副本", left.Method, right.Method)
	if _, err := store.Head(ctx, b, left.ID); !errors.Is(err, ledger.ErrDenied) {
		t.Fatalf("跨任务读取 %v", err)
	}
	expect(left.Directory, "shared", "initial")
	write(left.Directory, "shared", "left")
	expect(right.Directory, "shared", "initial")
	write(right.Directory, "shared", "right")
	expect(left.Directory, "shared", "left")
	must(os.Remove(filepath.Join(left.Directory, "obsolete")))
	checkpoint := func(actor ledger.Binding, w *ledger.Checkout) {
		t.Helper()
		br, err := store.Checkpoint(ctx, actor, w.Branch)
		must(err)
		if br.Generation != w.Generation+1 {
			t.Fatal("检查点未记录改动")
		}
		w.Branch = br
	}
	propose := func(actor ledger.Binding, w ledger.Checkout) string {
		t.Helper()
		p, err := store.Propose(ctx, actor, w.Branch)
		must(err)
		return p.ID
	}
	checkpoint(a, &left)
	checkpoint(b, &right)
	lp, rp := propose(a, left), propose(b, right)
	if _, err = store.Integrate(ctx, owner, []string{lp, rp}, func(context.Context, string) (string, error) { t.Fatal("冲突副本进入审查"); return "", nil }); !errors.Is(err, ledger.ErrChanged) {
		t.Fatalf("同名冲突 %v", err)
	}
	write(right.Directory, "shared", "initial")
	checkpoint(b, &right)
	if _, err = store.Propose(ctx, b, right.Branch); err == nil {
		t.Fatal("允许空改动提案")
	}
	events, err := store.Since(ctx, owner, 0)
	must(err)
	last := events[len(events)-1].Event
	if last.Kind != "checkpoint" || last.Version != right.Head || !slices.Equal(last.Paths, []string{"shared"}) {
		t.Fatalf("改回事件 %v", last)
	}
	write(right.Directory, second, "draft")
	checkpoint(b, &right)
	rp = propose(b, right)
	failed := errors.New("验证失败")
	if _, err = store.Integrate(ctx, owner, []string{lp, rp}, func(context.Context, string) (string, error) { return "", failed }); !errors.Is(err, failed) {
		t.Fatalf("未返回验证失败 %v", err)
	}
	// 在审查回调中推进来源，旧提案必须失效。
	_, err = store.Integrate(ctx, owner, []string{lp, rp}, func(context.Context, string) (string, error) {
		write(right.Directory, second, "final")
		checkpoint(b, &right)
		return "stale-source", nil
	})
	if !errors.Is(err, ledger.ErrChanged) || main() != base {
		t.Fatalf("源变化后推进主线 %v", err)
	}
	rp = propose(b, right)
	var approved string
	// 外层仍在审查单条提案，内层抢先一次合入两条。
	_, err = store.Integrate(ctx, owner, []string{lp}, func(context.Context, string) (string, error) {
		var e error
		approved, e = store.Integrate(ctx, owner, []string{lp, rp}, func(_ context.Context, work string) (string, error) {
			expect(work, "shared", "left")
			expect(work, second, "final")
			if _, err := os.Stat(filepath.Join(work, "obsolete")); !os.IsNotExist(err) {
				t.Fatal("未应用删除")
			}
			return "checked-both", nil
		})
		must(e)
		return "stale-target", nil
	})
	if !errors.Is(err, ledger.ErrChanged) || main().Head != approved || main().Generation != base.Generation+1 {
		t.Fatalf("目标变化后重复推进 %v", err)
	}
	write(left.Directory, "draft", "later")
	checkpoint(a, &left)
	if _, err := store.Propose(ctx, a, left.Branch); !errors.Is(err, ledger.ErrChanged) {
		t.Fatalf("旧基线提案 %v", err)
	}
	events, err = store.Since(ctx, owner, 0)
	must(err)
	count := 0
	for _, row := range events {
		e := row.Event
		if e.Kind == "integrate" {
			count++
			if e.Version != approved || e.Evidence != "checked-both" || !slices.Equal(e.Proposals, []string{lp, rp}) {
				t.Fatalf("合入记录 %v", e)
			}
		}
	}
	if count != 1 {
		t.Fatalf("正式候选数 %d", count)
	}
	if spec.Kind == "plain" {
		expect(src, "shared", "initial")
	} else {
		expect(src, "shared", "dirty")
		if git("rev-parse", "HEAD") != original {
			t.Fatal("原始 HEAD 已变")
		}
	}
	expect(src, "obsolete", "remove")
	if spec.Kind == "hybrid" {
		expect(src, second, "input")
	}
	must(os.RemoveAll(left.Directory))
	store, err = ledger.Open(ctx, db, root)
	must(err)
	restored := filepath.Join(dir, "restored")
	must(store.Restore(ctx, owner, approved, restored))
	expect(restored, "shared", "left")
	expect(restored, second, "final")
	if _, err := os.Stat(filepath.Join(restored, "obsolete")); !os.IsNotExist(err) {
		t.Fatal("删除在恢复后丢失")
	}
	if err := store.Restore(ctx, owner, left.Head, left.Directory); err == nil {
		t.Fatal("恢复不应复用旧线程的私有工作目录")
	}
	draftDir := filepath.Join(dir, "restored-draft")
	must(store.Restore(ctx, owner, left.Head, draftDir))
	expect(draftDir, "draft", "later")
	if spec.Kind == "hybrid" {
		must(os.RemoveAll(filepath.Join(root, "versions", approved, "data")))
		if err := store.Restore(ctx, owner, approved, filepath.Join(dir, "missing")); err == nil {
			t.Fatal("允许恢复缺少数据的混合版本")
		}
		if _, err := store.Fork(ctx, owner, a); err == nil {
			t.Fatal("允许派生缺少数据的混合版本")
		}
	}
}
