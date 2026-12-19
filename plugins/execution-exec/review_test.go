//go:build darwin || linux

package exec

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
)

// cancelWrite 在关闭输入时返回指定的实际写入量，覆盖取消与写完成同时发生的路径。
type cancelWrite struct {
	started, closed chan struct{}
	once            sync.Once
	written         int
}

func (w *cancelWrite) Write(data []byte) (int, error) {
	close(w.started)
	<-w.closed
	if w.written == len(data) {
		return w.written, nil
	}
	return w.written, io.ErrClosedPipe
}
func (w *cancelWrite) Close() error { w.once.Do(func() { close(w.closed) }); return nil }

func TestInputCancellationResult(t *testing.T) {
	t.Run("before_write", func(t *testing.T) {
		writer := &cancelWrite{started: make(chan struct{}), closed: make(chan struct{})}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := sendInput(ctx, writer, "hello", false)
		code(t, err, errs.Cancelled)
		select {
		case <-writer.started:
			t.Fatal("write started after cancellation")
		default:
		}
	})
	for _, written := range []int{5, 1} {
		t.Run(string(rune('0'+written)), func(t *testing.T) {
			writer := &cancelWrite{started: make(chan struct{}), closed: make(chan struct{}), written: written}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() { <-writer.started; cancel() }()
			got, err := sendInput(ctx, writer, "hello", false)
			if got.Written != written {
				t.Fatalf("written=%d want=%d", got.Written, written)
			}
			if written == 5 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			code(t, err, errs.UnknownOutcome)
			var failure *errs.Error
			if !errors.As(err, &failure) || failure.Retryable || failure.SideEffect != errs.SideEffectPossible {
				t.Fatalf("unsafe input error: %+v", failure)
			}
		})
	}
}

func TestStopGroupFailureAndWaitBudget(t *testing.T) {
	never := make(chan struct{})
	t.Run("signal_denied", func(t *testing.T) {
		result := make(chan error, 1)
		go func() {
			result <- stopGroup(123, never, func(pid int, signal syscall.Signal) error {
				if pid != -123 || signal != syscall.SIGKILL {
					t.Errorf("unexpected kill arguments: %d %d", pid, signal)
				}
				return syscall.EPERM
			}, time.Second)
		}()
		select {
		case err := <-result:
			code(t, err, errs.UnknownOutcome)
			if !errors.Is(err, syscall.EPERM) {
				t.Fatalf("kill errno lost: %v", err)
			}
			failure := err.(*errs.Error)
			if failure.SideEffect != errs.SideEffectPossible || failure.Retryable {
				t.Fatalf("unsafe kill error: %+v", failure)
			}

		case <-time.After(200 * time.Millisecond):
			t.Fatal("kill failure waited for process exit")
		}
	})
	t.Run("wait_not_complete", func(t *testing.T) {
		err := stopGroup(123, never, func(int, syscall.Signal) error { return nil }, 10*time.Millisecond)
		code(t, err, errs.UnknownOutcome)
		if err.(*errs.Error).Reason != "process_exit_not_reaped" {
			t.Fatal(err)
		}
	})

	t.Run("group_check_denied", func(t *testing.T) {
		done := make(chan struct{})
		close(done)
		err := stopGroup(123, done, func(_ int, signal syscall.Signal) error {
			if signal == 0 {
				return syscall.EPERM
			}
			return nil
		}, time.Second)
		code(t, err, errs.UnknownOutcome)
		if err.(*errs.Error).Reason != "process_group_check_failed" {
			t.Fatal(err)
		}
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("check errno lost: %v", err)
		}
		raw, marshalErr := json.Marshal(err)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if strings.Contains(string(raw), syscall.EPERM.Error()) {
			t.Fatalf("internal errno exposed: %s", raw)
		}

	})
	t.Run("already_reaped", func(t *testing.T) {
		done := make(chan struct{})
		close(done)
		if err := stopGroup(123, done, func(int, syscall.Signal) error { return syscall.ESRCH }, time.Second); err != nil {
			t.Fatal(err)
		}
	})
}

func TestExecDeadlineBeforeStart(t *testing.T) {
	root := t.TempDir()
	output, err := os.CreateTemp(root, "output-")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	exit, err := execute(ctx, RunInput{}, root, []string{"/bin/sh", "-c", "touch should-not-exist"}, []string{"PATH=/usr/bin:/bin"}, &session{output: output}, nil, nil)
	code(t, err, errs.Timeout)
	failure := err.(*errs.Error)
	if exit != -1 || failure.Reason != "exec_timeout_before_start" || failure.SideEffect != errs.SideEffectNone {
		t.Fatalf("invalid pre-start timeout: exit=%d error=%+v", exit, failure)
	}
	if _, err = os.Stat(filepath.Join(root, "should-not-exist")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("command started after deadline: %v", err)
	}
}
