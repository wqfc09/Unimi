package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/unimifs/ledger"
	"github.com/wqfc09/unimi/unimifs/view"
)

func TestProjectRelayCLI(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src, root, dest := dir+"/src", dir+"/store", dir+"/export.bundle"
	git := func(cwd string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "user.name=Test", "-c", "user.email=test@local.invalid"}, args...)...)
		cmd.Dir = cwd
		for _, v := range os.Environ() {
			if !strings.HasPrefix(v, "GIT_") {
				cmd.Env = append(cmd.Env, v)
			}
		}
		cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_ALLOW_PROTOCOL=file")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(dir, "init", "--template=", src)
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(src+"/x", "base")
	git(src, "add", "x")
	git(src, "commit", "-m", "first")
	first := git(src, "rev-parse", "HEAD")
	write(src+"/x", "dirty")
	var main ledger.Branch
	projectResult(t, &main, "init", "-root", root, "-source", src, "-kind", "git")
	var work ledger.Checkout
	projectResult(t, &work, "fork", "-root", root, "-session", "a", "-executor", "test")
	write(filepath.Join(work.Directory, "x"), "checkpoint")
	var br ledger.Branch
	projectResult(t, &br, "checkpoint", "-root", root, "-branch", work.ID, "-session", "a", "-executor", "test")
	refuse := func(r, id, path string) {
		t.Helper()
		if err := run(ctx, []string{"project", "relay", "-root", r, "-version", id, "-dest", path}, io.Discard); err == nil {
			t.Fatalf("未拒绝 %s %s", id, path)
		}
	}
	refuse(root, "main", dest)
	refuse(root, br.Head, root+"/bad.bundle")
	if err := os.Symlink(src, dir+"/alias"); err != nil {
		t.Fatal(err)
	}
	refuse(root, br.Head, dir+"/alias/bad.bundle")
	var receipt relayReceipt
	projectResult(t, &receipt, "relay", "-root", root, "-version", br.Head, "-dest", dest)
	refuse(root, main.Head, dest)
	git(dir, "clone", "--template=", dest, "received")
	if err := view.Verify(ctx, dir+"/received", view.Spec{Kind: "git"}, view.Version{Commit: receipt.Commit, Digest: receipt.Digest}); err != nil {
		t.Fatal(err)
	}
	if receipt.Version != br.Head || git(dir+"/received", "rev-parse", "HEAD^") != first || git(dir+"/received", "show", "HEAD:x") != "checkpoint" || git(src, "rev-parse", "HEAD") != first {
		t.Fatal("中转版本错误")
	}
	if body, err := os.ReadFile(src + "/x"); err != nil || string(body) != "dirty" {
		t.Fatal("原件已变", err)
	}
	if err := os.Mkdir(src+"/data", 0700); err != nil {
		t.Fatal(err)
	}
	projectResult(t, &main, "init", "-root", dir+"/hybrid", "-source", src, "-kind", "hybrid", "-data", "data")
	refuse(dir+"/hybrid", main.Head, dir+"/hybrid.bundle")
}
