//go:build unix

package config_test

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/core/config"
)

func TestLoadRejectsFIFOWithoutBlocking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := config.Load(path); done <- err }()
	select {
	case err := <-done:
		if standard, ok := err.(*errs.Error); !ok || standard.Code != errs.InvalidInput || standard.Reason != "config_not_regular_file" {
			t.Fatalf("FIFO result=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Load blocked opening FIFO")
	}
}
