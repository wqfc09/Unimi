package sshfs

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestHandleBusyRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	busy := errors.New("busy")
	h := launch(ctx, "/sample", "test", "", func(ctx context.Context, h *Handle) error {
		h.set(Ready, nil)
		<-ctx.Done()
		h.set(Busy, busy)
		select {
		case <-h.retry:
			return nil
		case <-time.After(time.Second):
			return errors.New("未收到重试")
		}
	})
	if err := h.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.Unmount(ctx); !errors.Is(err, busy) {
		t.Fatal(err)
	}
	if h.WaitReady(ctx) == nil {
		t.Fatal("忙卷不能再交付")
	}
	if err := h.Unmount(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.Wait(); err != nil || h.Status().State != Unmounted {
		t.Fatal(err, h.Status())
	}
}
