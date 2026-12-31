//go:build darwin || linux

package sshfs

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMountPoint(t *testing.T) {
	root := t.TempDir()
	point := filepath.Join(root, "empty")
	if err := os.Mkdir(point, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := emptyPoint(point); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(point, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link, root, "/"} {
		if _, err := emptyPoint(p); err == nil {
			t.Fatal("错误接受挂载点", p)
		}
	}
	if err := detach("/", "/usr/bin/false", "unimifs-test", ""); err == nil || !strings.Contains(err.Error(), "归属") {
		t.Fatal("未拒绝其他卷", err)
	}
}

func TestPassiveLifecycle(t *testing.T) {
	for _, mode := range []string{"exit", "cancel", "disconnect"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			bin := filepath.Join(t.TempDir(), "passive")
			script := "#!/bin/sh\nset -eu\n" + `test "$1" = ":/" && test -d "$2" && test "$3 $4" = "-f -o" || exit 1
case "$5" in passive,ro,nosuid,nodev,noexec,dir_cache=no,attr_timeout=0,entry_timeout=0,negative_timeout=0,fsname=unimifs-*` + backendOptions + `) ;; *) exit 2 ;; esac
printf '\000\000\000\005\001\000\000\000\003'
test "$(dd bs=1 count=9 2>/dev/null | od -An -tu1 | awk 'NR == 1 {print $5,$9}')" = '2 3'
printf 'ok'
`
			if mode != "exit" {
				script += "exec sleep 30\n"
			}
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			stream, peer := net.Pipe()
			defer stream.Close()
			defer peer.Close()
			peer.SetDeadline(time.Now().Add(3 * time.Second))
			result := make(chan error, 1)
			point := t.TempDir()
			h := launch(ctx, point, backend, "", func(ctx context.Context, h *Handle) error {
				return runMount(ctx, bin, point, "/usr/bin/false", stream, h, nil)
			})
			go func() { result <- h.Wait() }()
			init := make([]byte, 9)
			if _, err := io.ReadFull(peer, init); err != nil || string(init) != "\x00\x00\x00\x05\x01\x00\x00\x00\x03" {
				t.Fatal(init, err)
			}
			init[4] = 2
			if _, err := peer.Write(init); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadFull(peer, init[:2]); err != nil || string(init[:2]) != "ok" {
				t.Fatal(err)
			}
			switch mode {
			case "cancel":
				cancel()
			case "disconnect":
				peer.Close()
			}
			select {
			case err := <-result:
				if (err == nil) != (mode == "cancel") {
					t.Fatal("仅握手不能视为挂载", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("管道未收尾")
			}
		})
	}
}
