//go:build windows

package wslhelper

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsSourceUsesActualFilesAndRejectsJunctions(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "source 空格"), 0700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "source 空格")
	if err := os.WriteFile(filepath.Join(source, "input.bin"), []byte{0, 255, 1}, 0600); err != nil {
		t.Fatal(err)
	}
	view, err := OpenSource(source)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	var out bytes.Buffer
	if err := writeWire(context.Background(), &out, view); err != nil {
		t.Fatal(err)
	}
	if _, err := receiveInStore(context.Background(), t.TempDir(), &out); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(source, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("test account cannot create an NTFS symlink: %v", err)
	}
	if err := writeWire(context.Background(), &out, view); err == nil {
		t.Fatal("Windows reparse point was accepted")
	}
	if linked, err := OpenSource(link); err == nil {
		_ = linked.Close()
		t.Fatal("a reparse source root was accepted")
	}
}
