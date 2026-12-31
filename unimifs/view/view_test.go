package view

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPlain(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src, base, a, b := dir+"/src", dir+"/base", dir+"/a", dir+"/b"
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, src+"/x", "A")
	s := Spec{Kind: "plain"}
	v, err := Freeze(ctx, src, base, s)
	if err != nil {
		t.Fatal(err)
	}
	write(t, src+"/x", "C")
	for _, dest := range []string{a, b} {
		method, err := Checkout(ctx, base, dest, "", s, v)
		if err != nil {
			t.Fatal(err)
		}
		t.Log(method)
	}
	write(t, a+"/x", "B")
	changed, err := Seal(ctx, a, dir+"/changed", s)
	if err != nil || changed == v || read(t, b+"/x") != "A" || read(t, src+"/x") != "C" {
		t.Fatal(changed, err)
	}
	write(t, a+"/x", "A")
	restored, err := Seal(ctx, a, dir+"/restored", s)
	if err != nil || restored != v {
		t.Fatal(restored, err)
	}
	if err := os.Symlink(src+"/x", a+"/link"); err == nil {
		if _, err := Seal(ctx, a, dir+"/unsafe", s); err == nil {
			t.Fatal("接受链接")
		}
	}
	if err := os.Truncate(b+"/x", 64<<20+1); err != nil {
		t.Fatal(err)
	}
	if _, err := Seal(ctx, b, dir+"/too-large", s); err == nil {
		t.Fatal("接受超限文件")
	}
}

func TestGit(t *testing.T) {
	ctx := t.Context()
	for _, s := range []Spec{{Kind: "git"}, {Kind: "hybrid", Data: []string{"data"}}} {
		t.Run(s.Kind, func(t *testing.T) {
			dir := t.TempDir()
			src, base, work, sealed := dir+"/src", dir+"/base", dir+"/work", dir+"/sealed"
			run := func(repo string, args ...string) string {
				t.Helper()
				out, err := git(ctx, repo, args...)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			run(dir, "init", "--template=", src)
			write(t, src+"/x", "A")
			run(src, "add", "x")
			run(src, "commit", "-m", "base")
			write(t, src+"/x", "dirty")
			if err := os.Mkdir(src+"/data", 0700); err != nil {
				t.Fatal(err)
			}
			write(t, src+"/data/value", "D")
			v, err := Freeze(ctx, src, base, s)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Checkout(ctx, base, work, "task/foo", s, v); err != nil {
				t.Fatal(err)
			}
			if read(t, work+"/x") != "A" || run(work, "branch", "--show-current") != "task/foo" || run(work, "remote") != "" {
				t.Fatal("错误的初始副本")
			}
			if err := os.MkdirAll(work+"/.git/hooks", 0700); err != nil {
				t.Fatal(err)
			}
			write(t, work+"/.git/hooks/pre-commit", "#!/bin/sh\nexit 1\n")
			write(t, work+"/x", "B")
			write(t, work+"/new", "N")
			newer, err := Seal(ctx, work, sealed, s)
			if err != nil {
				t.Fatal(err)
			}
			if newer.Commit == v.Commit || run(sealed, "rev-parse", "HEAD^") != v.Commit || run(work, "rev-parse", "HEAD") != v.Commit || read(t, src+"/x") != "dirty" {
				t.Fatal("提交祖先或上游工作树异常")
			}
			if err := Verify(ctx, sealed, s, newer); err != nil {
				t.Fatal(err)
			}
			if s.Kind == "hybrid" {
				if read(t, sealed+"/data/value") != "D" || run(sealed, "ls-files", "data") != "" {
					t.Fatal("数据已混入 Git")
				}
				if err := os.RemoveAll(filepath.Join(sealed, "data")); err != nil {
					t.Fatal(err)
				}
				if err := Verify(ctx, sealed, s, newer); err == nil {
					t.Fatal("接受缺失数据")
				}
				run(src, "add", "data")
				if _, err := Freeze(ctx, src, dir+"/staged", s); err == nil {
					t.Fatal("接受暂存冲突")
				}
				run(src, "commit", "-m", "overlap")
				if _, err := Freeze(ctx, src, dir+"/bad", s); err == nil {
					t.Fatal("接受冲突")
				}
			}
		})
	}
}
