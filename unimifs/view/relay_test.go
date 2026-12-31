package view

import (
	"errors"
	"os"
	"testing"
)

func TestRelay(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src, base, dest := dir+"/src", dir+"/base", dir+"/result.bundle"
	run := func(repo string, args ...string) string {
		t.Helper()
		out, err := git(ctx, repo, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	run(dir, "init", "--template=", src)
	write(t, src+"/x", "original")
	run(src, "add", "x")
	run(src, "commit", "-m", "first")
	first := run(src, "rev-parse", "HEAD")
	write(t, src+"/x", "edited")
	run(src, "commit", "-am", "second")
	write(t, src+"/x", "dirty")
	s := Spec{Kind: "git"}
	v, err := Freeze(ctx, src, base, s)
	if err != nil {
		t.Fatal(err)
	}
	if err = Relay(ctx, base, base+"/bad.bundle", s, v); err == nil {
		t.Fatal("写入了版本内部")
	}
	if err = Relay(ctx, base, dest, s, v); err != nil {
		t.Fatal(err)
	}
	if err = Relay(ctx, base, dest, s, v); !errors.Is(err, os.ErrExist) {
		t.Fatal("覆盖中转文件", err)
	}
	run(dir, "clone", "--template=", dest, "received")
	if err = Verify(ctx, dir+"/received", s, v); err != nil {
		t.Fatal(err)
	}
	if run(dir+"/received", "rev-parse", "HEAD^") != first || read(t, src+"/x") != "dirty" {
		t.Fatal("历史或原件已变化")
	}
}
