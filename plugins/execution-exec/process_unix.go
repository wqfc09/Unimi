//go:build darwin || linux

package exec

import (
	"context"
	"errors"
	"io"
	"os"
	osexec "os/exec"
	"runtime"
	"syscall"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
)

const platformSupported = true

func execute(ctx context.Context, in RunInput, cwd string, argv, env []string, s *session, cancel, stop <-chan struct{}) (int, error) {
	if in.TimeoutMS > 0 {
		var done context.CancelFunc
		ctx, done = context.WithTimeout(ctx, time.Duration(in.TimeoutMS)*time.Millisecond)
		defer done()
	}
	cmd := osexec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Env = env

	reader, writer, err := os.Pipe()
	if err != nil {
		return -1, errs.New(errs.Unavailable, "pipe_failed", "创建输出管道失败")
	}
	defer reader.Close()
	childInput, input, err := os.Pipe()
	if err != nil {
		_ = writer.Close()
		return -1, errs.New(errs.Unavailable, "pipe_failed", "创建输入管道失败")
	}
	cmd.Stdin = childInput
	cmd.Stdout = writer
	cmd.Stderr = writer
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if deadlineErr := ctx.Err(); deadlineErr != nil {
		_ = childInput.Close()
		_ = input.Close()
		_ = writer.Close()
		if errors.Is(deadlineErr, context.DeadlineExceeded) {
			return -1, errs.New(errs.Timeout, "exec_timeout_before_start", "命令在启动前已超时")
		}
		return -1, errs.New(errs.Cancelled, "exec_cancelled_before_start", "命令在启动前已取消")
	}
	err = cmd.Start()
	_ = childInput.Close()
	_ = writer.Close()
	if err != nil {
		_ = input.Close()
		return -1, errs.New(errs.Unavailable, "process_start_failed", "无法启动命令进程")
	}
	defer input.Close()
	s.mu.Lock()
	s.input = input
	s.mu.Unlock()
	readDone := make(chan error, 1)
	readFailed := make(chan struct{}, 1)
	go func() {
		_, err := io.Copy(s, reader)
		if err != nil {
			readFailed <- struct{}{}
		}
		readDone <- err
	}()
	waitDone := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(waitDone) }()
	var errorResult error
	select {
	case <-waitDone:
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			errorResult = effectError(errs.Cancelled, "exec_timeout", "执行超时，进程组已停止")
		} else {
			errorResult = cancelled()
		}
	case <-cancel:
		errorResult = cancelled()
	case <-stop:
		errorResult = cancelled()
	case <-readFailed:
		errorResult = effectError(errs.Unavailable, "output_read_failed", "执行输出写入失败，已停止进程组")
	}

	// 非交互命令使用独立进程组；主进程退出时一并终止仍持有管道的后台子进程。
	stopErr := stopGroup(cmd.Process.Pid, waitDone, syscall.Kill, 2*time.Second)
	if stopErr != nil {
		errorResult = stopErr
	}
	_ = input.Close()
	var readErr error
	select {
	case readErr = <-readDone:
	case <-time.After(time.Second):
		_ = reader.Close()
		readErr = <-readDone
		if errorResult == nil {
			errorResult = effectError(errs.UnknownOutcome, "output_not_drained", "进程输出未正常结束")
		}
	}
	if readErr != nil && errorResult == nil {
		errorResult = effectError(errs.Unavailable, "output_read_failed", "执行输出读取失败")
	}

	exitCode := -1
	select {
	case <-waitDone:
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		}
		if errorResult == nil && waitErr != nil {
			errorResult = effectError(errs.Precondition, "process_exit_nonzero", "命令以非零退出码结束")
		}
	default:
	}
	return exitCode, errorResult
}

// stopGroup 杀组失败时直接报告未知；成功发信号后也只在预算内等待回收。
func stopGroup(group int, done <-chan struct{}, kill func(int, syscall.Signal) error, budget time.Duration) error {
	if err := kill(-group, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		failure := effectError(errs.UnknownOutcome, "process_group_stop_failed", "无法确认执行进程组已经停止")
		failure.Cause = err
		return failure
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
		return effectError(errs.UnknownOutcome, "process_exit_not_reaped", "等待主进程回收超时，请核对原命令")
	}
	// macOS 回收后台子进程时可能短暂返回 EPERM。只复查一次，不重发终止信号。
	recheck := runtime.GOOS == "darwin"
	for {
		err := kill(-group, 0)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if recheck && errors.Is(err, syscall.EPERM) {
			recheck = false
			select {
			case <-time.After(10 * time.Millisecond):
				continue
			case <-timer.C:
			}
		}
		if err != nil {
			failure := effectError(errs.UnknownOutcome, "process_group_check_failed", "无法确认执行进程组已经消失")
			failure.Cause = err
			return failure
		}
		select {
		case <-timer.C:
			return effectError(errs.UnknownOutcome, "process_group_not_reaped", "无法确认进程组已完全退出")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
