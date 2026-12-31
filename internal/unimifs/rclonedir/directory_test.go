package rclonedir

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDriveDirectorySelection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("使用本机 shell 模拟 rclone")
	}
	dir := t.TempDir()
	cfg := filepath.Join(dir, "rclone.conf")
	if err := os.WriteFile(cfg, nil, 0600); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(dir, "fake")
	script := `#!/bin/sh
case "$*" in
 *listremotes*) echo '[{"name":"fixture","type":"drive","source":"file"}]' ;;
 *--dirs-only*) echo '[{"Name":"project","IsDir":true,"ID":"folder"}]' ;;
 *--drive-root-folder-id=folder*lsjson*fixture:*) echo '[{"Name":"duplicate","ID":"a"},{"Name":"duplicate","ID":"b"}]' ;;
 *) echo "sensitive" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	remote, err := Open(t.Context(), fake, cfg, "fixture:project")
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := remote.Get(t.Context(), "duplicate", root, "out"); err == nil || !strings.Contains(err.Error(), "同名") {
		t.Fatal(err)
	}
}
