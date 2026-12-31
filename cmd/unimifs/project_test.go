package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/unimifs/ledger"
)

func projectResult(t *testing.T, result any, args ...string) {
	t.Helper()
	var out bytes.Buffer
	if err := run(t.Context(), append([]string{"project"}, args...), &out); err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	if err := json.Unmarshal(out.Bytes(), result); err != nil {
		t.Fatal(err, out.String())
	}
}

func TestProjectLifecycleCLI(t *testing.T) {
	dir, source := t.TempDir(), t.TempDir()
	root := filepath.Join(dir, "库?mode=memory#%25")
	if err := os.WriteFile(filepath.Join(source, "x"), []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	var main ledger.Branch
	projectResult(t, &main, "init", "-root", root, "-source", source, "-kind", "plain")
	if main.ID != "main" || main.Head == "" {
		t.Fatal(main)
	}
	var fork ledger.Checkout
	projectResult(t, &fork, "fork", "-root", root, "-session", "thread", "-executor", "writer", "-work", "w1", "-attempt", "a1")
	worker := []string{"-root", root, "-branch", fork.ID, "-session", "thread", "-executor", "writer"}
	if err := os.WriteFile(filepath.Join(fork.Directory, "x"), []byte("edited"), 0600); err != nil {
		t.Fatal(err)
	}
	other := append([]string{"project", "checkpoint"}, worker...)
	other[len(other)-1] = "other"
	if err := run(t.Context(), other, io.Discard); !errors.Is(err, ledger.ErrDenied) {
		t.Fatal(err)
	}
	var checkpoint ledger.Branch
	projectResult(t, &checkpoint, append([]string{"checkpoint", "-expect", main.Head}, worker...)...)
	if checkpoint.Generation != 2 || checkpoint.Head == main.Head {
		t.Fatal(checkpoint)
	}
	var pr ledger.Proposal
	projectResult(t, &pr, append([]string{"propose", "-expect", checkpoint.Head}, worker...)...)
	cmp, err := exec.LookPath("cmp")
	if err != nil {
		t.Fatal(err)
	}
	integrate := []string{"project", "integrate", "-root", root, "-proposal", pr.ID, "-test", cmp, "--", "-s", "x"}
	if err := run(t.Context(), append(integrate, filepath.Join(source, "x")), io.Discard); err == nil {
		t.Fatal("测试失败仍合入")
	}
	var stable ledger.Branch
	projectResult(t, &stable, "head", "-root", root)
	if stable != main {
		t.Fatal("验证失败后主线变化")
	}
	var merged struct{ Version, Evidence string }
	projectResult(t, &merged, append(integrate[1:], filepath.Join(fork.Directory, "x"))...)
	if !strings.Contains(merged.Evidence, "exit=0") || merged.Version == "" {
		t.Fatal(merged)
	}
	dest := filepath.Join(dir, "restored")
	var restored struct{ Directory string }
	projectResult(t, &restored, "restore", "-root", root, "-version", merged.Version, "-dest", dest)
	got, err := os.ReadFile(filepath.Join(dest, "x"))
	if err != nil || string(got) != "edited" {
		t.Fatal(err, string(got))
	}
	var history struct{ Entries []ledger.Entry }
	projectResult(t, &history, "events", "-root", root, "-after", "1")
	if len(history.Entries) != 4 || history.Entries[0].Event.Actor.Executor != "writer" || history.Entries[0].Event.Actor.Attempt != "a1" || history.Entries[3].Event.Evidence != merged.Evidence {
		t.Fatal(history)
	}
}

func TestProjectWatchSyncCLI(t *testing.T) {
	dir, src := t.TempDir(), t.TempDir()
	a, b := filepath.Join(dir, "A"), filepath.Join(dir, "B")
	var base ledger.Branch
	for _, root := range []string{a, b} {
		projectResult(t, &base, "init", "-root", root, "-source", src, "-kind", "plain")
	}
	var fork ledger.Checkout
	projectResult(t, &fork, "fork", "-root", a, "-session", "s", "-executor", "worker")
	if err := os.WriteFile(filepath.Join(fork.Directory, "local"), []byte("v2"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	err := run(ctx, []string{"project", "watch", "-root", a, "-branch", fork.ID, "-session", "s", "-executor", "worker", "-interval", "1s"}, io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	var receipt struct {
		Origin, Target string
		Cursor         int64
	}
	for range 2 {
		projectResult(t, &receipt, "sync", "-source", a, "-target", b)
		if receipt.Cursor != 3 || receipt.Origin == receipt.Target {
			t.Fatal(receipt)
		}
	}
	var after ledger.Branch
	projectResult(t, &after, "head", "-root", b)
	if after != base {
		t.Fatal("活动补传推进了目标主线", after)
	}
	db, err := projectDB(b, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("UPDATE received SET body='{}' WHERE seq=3"); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"project", "sync", "-source", a, "-target", b}, io.Discard); !errors.Is(err, ledger.ErrChanged) {
		t.Fatal("重复活动内容改变未拒绝", err)
	}
}

func TestProjectRejectsNestedDirectoriesCLI(t *testing.T) {
	src := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(src, alias); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(alias, "nested")
	for _, root := range []string{nested, src, "relative"} {
		if err := run(t.Context(), []string{"project", "init", "-root", root, "-source", src, "-kind", "plain"}, io.Discard); err == nil {
			t.Fatal(root)
		}
	}
	if _, err := os.Lstat(nested); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestProjectReceiveCLI(t *testing.T) {
	dir, src := t.TempDir(), t.TempDir()
	a, b := filepath.Join(dir, "A"), filepath.Join(dir, "B")
	var base ledger.Branch
	for _, root := range []string{a, b} {
		projectResult(t, &base, "init", "-root", root, "-source", src, "-kind", "plain")
	}
	projectResult(t, &base, "fork", "-root", a, "-session", "thread", "-executor", "writer")
	var batch projectEvents
	projectResult(t, &batch, "events", "-root", a)
	if len(batch.Entries) != 2 {
		t.Fatal(batch)
	}
	receive := func(input projectEvents, want int64) {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err = runProject(t.Context(), []string{"receive", "-root", b, "-origin", batch.Origin}, bytes.NewReader(raw), &out)
		if want < 0 {
			if err == nil {
				t.Fatalf("接受了无效活动 %v", input)
			}
			return
		}
		var result projectCursor
		if err != nil || json.Unmarshal(out.Bytes(), &result) != nil || result.Cursor != want || result.Origin != batch.Origin || result.Target == batch.Origin {
			t.Fatal(err, out.String())
		}
	}
	receive(projectEvents{batch.Origin, batch.Entries[1:]}, -1)
	receive(projectEvents{"wrong", batch.Entries}, -1)
	forged := batch.Entries[1]
	forged.Event.Origin = "wrong"
	receive(projectEvents{batch.Origin, []ledger.Entry{batch.Entries[0], forged}}, -1)
	receive(projectEvents{batch.Origin, []ledger.Entry{}}, 0)
	receive(batch, 2)
	receive(batch, 2)
	receive(projectEvents{batch.Origin, []ledger.Entry{}}, 2)
	batch.Entries[1].Event.Kind = "changed"
	receive(batch, -1)
}
