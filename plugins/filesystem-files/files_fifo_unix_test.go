//go:build darwin || linux

package files

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/roles/source"
)

func TestFIFOWithoutWriterIsRejectedBeforeOpen(t *testing.T) {
	module, root := testModule(t)
	fifo := filepath.Join(root, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}

	listResult := make(chan error, 1)
	go func() {
		_, err := module.List(context.Background(), "pipe", source.ListOpt{})
		listResult <- err
	}()
	select {
	case err := <-listResult:
		if err == nil {
			t.Fatal("List accepted a FIFO as a directory")
		}
		requireCode(t, err, errs.InvalidInput)
	case <-time.After(2 * time.Second):
		t.Fatal("List blocked while opening a FIFO without a writer")
	}

	type openResult struct {
		reader io.ReadCloser
		err    error
	}
	openDone := make(chan openResult, 1)
	go func() {
		reader, _, err := module.Open(context.Background(), "pipe")
		openDone <- openResult{reader: reader, err: err}
	}()
	select {
	case result := <-openDone:
		if result.reader != nil {
			_ = result.reader.Close()
		}
		if result.err == nil {
			t.Fatal("Open accepted a FIFO as a regular file")
		}
		requireCode(t, result.err, errs.InvalidInput)
	case <-time.After(2 * time.Second):
		t.Fatal("Open blocked on a FIFO without a writer")
	}

	if _, err := os.Lstat(fifo); err != nil {
		t.Fatalf("FIFO fixture disappeared: %v", err)
	}
}
