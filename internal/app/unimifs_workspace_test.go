//go:build darwin || linux

package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/wqfc09/unimi/internal/unimifs/dirbridge"
)

func TestUnimiFSWorkspace(t *testing.T) {
	addr := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+addr+"/node", addr)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	d := NodeDirectory{f.a, "node_entry_b", "ws_remote"}
	if _, err := d.List(ctx, "."); err == nil {
		t.Fatal("未授权读取")
	}
	f.allow(t, "read")
	data := bytes.Repeat([]byte("12345"), 60000)
	if err := os.WriteFile(filepath.Join(f.workspace, "资料 B.bin"), data, 0600); err != nil {
		t.Fatal(err)
	}
	items, err := d.List(ctx, ".")
	if err != nil || len(items) < 2 {
		t.Fatal(items, err)
	}
	got, eof, err := d.ReadRange(ctx, "资料 B.bin", 3, 400000)
	if err != nil || !eof || !bytes.Equal(got, data[3:]) {
		t.Fatal(len(got), eof, err)
	}
	stream, err := dirbridge.Open(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	client, err := sftp.NewClientPipe(stream, stream)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	file, err := client.Open("/data.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	buf := make([]byte, 4)
	if _, err := file.ReadAt(buf, 0); err != nil || string(buf) != "seed" {
		t.Fatal(buf, err)
	}
	old, err := client.Open("/资料 B.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.workspace, "资料 B.bin"), []byte("updated"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := old.ReadAt(buf, 1); err == nil {
		t.Fatal("旧句柄混入新版本")
	}
	old.Close()
	if _, err := client.Create("/bad"); err == nil {
		t.Fatal("允许创建")
	}
	if *sshfsBinary != "" {
		testWorkspaceMount(t, ctx, d, f)
	}
	f.allow(t)
	if _, err := file.ReadAt(buf, 0); err == nil {
		t.Fatal("撤权后旧句柄仍能取回新数据")
	}
}

func testWorkspaceMount(t *testing.T, ctx context.Context, d NodeDirectory, f *nodeEntryFixture) {
	point, err := os.MkdirTemp("/tmp", "ufs-workspace-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Remove(point); err != nil {
			t.Error(err)
		}
	}()
	h := d.Mount(ctx, *sshfsBinary, point)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = h.Unmount(ctx)
	}()
	if err := h.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(point, "data.txt")); err != nil || string(data) != "seed" {
		t.Fatal(string(data), err)
	}
	if err := os.WriteFile(filepath.Join(point, "bad"), nil, 0600); !errors.Is(err, syscall.EROFS) {
		t.Fatal(err)
	}
	t.Log(h.Status())
	f.allow(t)
	if _, err := os.ReadFile(filepath.Join(point, "资料 B.bin")); err == nil {
		t.Fatal("撤权后仍可读取未缓存数据")
	}
	if err := h.Wait(); err == nil {
		t.Fatal("未报告失联")
	}
	t.Log(h.Status())
}

func TestUnimiFSGetStream(t *testing.T) {
	addr := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+addr+"/node", addr)
	f.allow(t, "read")
	d := NodeDirectory{f.a, "node_entry_b", "ws_remote"}
	data := bytes.Repeat([]byte{0, 1, 2, 3, 255}, 840001)
	if err := os.WriteFile(filepath.Join(f.workspace, "blocks.bin"), data, 0600); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	root, err := os.OpenRoot(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Get(ctx, "blocks.bin", root, "partial") }()
	var partial int64
	for partial == 0 {
		select {
		case err := <-done:
			t.Fatal("未观测到中途落盘", err)
		case <-time.After(time.Millisecond):
			items, err := os.ReadDir(dest)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range items {
				info, err := item.Info()
				if err != nil {
					t.Fatal(err)
				}
				if info.Size() > 0 && info.Size() < int64(len(data)) {
					partial = info.Size()
					cancel()
				}
			}
		}
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if items, err := os.ReadDir(dest); err != nil || len(items) != 0 {
		t.Fatal(items, err)
	}
	if err := d.Get(t.Context(), "blocks.bin", root, "complete"); err != nil {
		t.Fatal(err)
	}
	got, err := root.ReadFile("complete")
	if err != nil || !bytes.Equal(got, data) {
		t.Fatal(len(got), err)
	}
	t.Logf("取消时已写入 %d 字节，无残留；完整交付 %d 字节一致", partial, len(got))
}
