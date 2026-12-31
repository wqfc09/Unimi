package unimifs

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestLocalDirectory(t *testing.T) {
	rootPath := t.TempDir()
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var d Directory = Local{Root: root}
	ctx := t.Context()
	if err := root.Mkdir("资料", 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"资料/研究 B.md": "abc123", "空文件": "", "论文 清单.csv": "A"} {
		if err := root.WriteFile(filepath.FromSlash(name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := root.Symlink(filepath.Join(t.TempDir(), "other"), "outside"); err != nil {
		t.Fatal(err)
	}
	entries, err := d.List(ctx, ".")
	if err != nil || len(entries) != 3 {
		t.Fatal(entries, err)
	}
	if info, err := d.Stat(ctx, "资料"); err != nil || !info.IsDir || info.Size != 0 {
		t.Fatal(info, err)
	}
	for _, c := range []struct {
		name   string
		off, n int64
		want   string
		eof    bool
	}{
		{"资料/研究 B.md", 2, 2, "c1", false}, {"资料/研究 B.md", 4, 9, "23", true}, {"空文件", 0, 1, "", true}, {"论文 清单.csv", math.MaxInt64, 2, "", true}, {"论文 清单.csv", 0, 0, "", false},
	} {
		got, eof, err := d.ReadRange(ctx, c.name, c.off, c.n)
		if err != nil || string(got) != c.want || eof != c.eof {
			t.Fatal(c, got, eof, err)
		}
	}
	for _, name := range []string{"outside", "../other", "/other", "资料/../空文件"} {
		if _, err := d.Stat(ctx, name); err == nil {
			t.Fatal("路径未拒绝", name)
		}
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := d.List(cancelCtx, "."); err == nil {
		t.Fatal("取消后仍可读")
	}
}
