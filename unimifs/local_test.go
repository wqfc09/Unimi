package unimifs

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
)

func TestPartialFileNotPublished(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	err = ReceiveNew(t.Context(), root, "out", 10, func(w io.Writer) error {
		_, err := w.Write([]byte{1})
		return err
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("partial file retained", entries, err)
	}
}

func TestReceiveBound(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	err = ReceiveNew(t.Context(), root, "out", 1, func(w io.Writer) error {
		if n, err := w.Write([]byte("too much")); n != 0 || err == nil {
			t.Fatal(n, err)
		}
		return nil
	})
	if err == nil {
		t.Fatal("超量交付未拒绝")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := ReceiveNew(ctx, root, "out", 0, func(io.Writer) error { t.Fatal("取消后仍接收"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
