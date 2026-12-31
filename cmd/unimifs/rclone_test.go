package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestRcloneLocalDirectory(t *testing.T) {
	binary := os.Getenv("UNIMI_RCLONE_BINARY")
	if binary == "" {
		t.Skip("指定 UNIMI_RCLONE_BINARY 以执行独立 local 目录验收")
	}
	temp, local := t.TempDir(), t.TempDir()
	cfg := filepath.Join(temp, "rclone.conf")
	if err := os.WriteFile(cfg, []byte("[fixture]\ntype = local\n[other]\ntype = sftp\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(temp, "project", "资料")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	raw := bytes.Repeat([]byte{0xff, 0, 14}, 100000)
	if err := os.WriteFile(filepath.Join(dir, "样本.bin"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	flags := []string{"-rclone", binary, "-config", cfg, "-remote", "fixture:project", "-root", local}
	call := func(args ...string) error { return run(t.Context(), append(flags, args...), &out) }
	if err := call("list", "资料"); err != nil || !bytes.Contains(out.Bytes(), []byte("样本.bin")) {
		t.Fatal(err, out.String())
	}
	if err := call("get", "资料/样本.bin", "copy.bin"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"put", "copy.bin", "new.bin"}, {"get", "资料/样本.bin", "copy.bin"}, {"list", "../"}, {"-user", "mix", "list", "."}, {"-remote", "other:project", "list", "."}} {
		if err := call(args...); err == nil {
			t.Fatal("unexpected success", args)
		}
	}
	if got, err := os.ReadFile(filepath.Join(local, "copy.bin")); err != nil || !bytes.Equal(got, raw) {
		t.Fatal("content mismatch", err)
	}
}
