package restic

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
)

// RcloneResticServe 是节点本地的受控 rclone serve restic 生命周期。
// 它只负责当前 Node 上的临时进程，不把服务地址或凭据写入 Core 状态。
type RcloneResticServe struct {
	cmd      *exec.Cmd
	cleanup  func()
	listen   string
	waitDone chan struct{}
	waitMu   sync.Mutex
	waitErr  error
	closeOne sync.Once
	closeErr error
}

// StartRcloneResticServe 启动一个使用临时 OAuth 配置的 restic HTTP 服务。
// 配置在进程退出后删除，参数不经过 shell，服务不会以 append-only 以外的
// 权限启动远端写入位置。
func StartRcloneResticServe(ctx context.Context, binary string, c GDriveConfig, listen, tempDir string, config []byte) (*RcloneResticServe, error) {
	if !filepath.IsAbs(binary) {
		return nil, errs.New(errs.InvalidInput, "rclone_binary_invalid", "rclone 必须使用绝对路径")
	}
	info, err := os.Stat(binary)
	if err != nil || info.IsDir() || info.Mode()&0111 == 0 {
		return nil, errs.New(errs.Unavailable, "rclone_binary_unavailable", "rclone 二进制不可执行")
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if len(config) == 0 || len(config) > maxRcloneConfigBytes {
		return nil, errs.New(errs.InvalidInput, "rclone_config_invalid", "rclone 临时配置大小无效")
	}
	args, err := RcloneServeResticArgs(c, listen)
	if err != nil {
		return nil, err
	}
	configPath, cleanup, err := PrepareEphemeralConfig(tempDir, config)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "rclone_config_prepare_failed", "无法准备 rclone 临时配置")
	}
	argv := append([]string{"--config", configPath}, args...)
	cmd := exec.CommandContext(ctx, binary, argv...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C", "HOME=/nonexistent"}
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		cleanup()
		return nil, commandError(ctx, err, false)
	}
	serve := &RcloneResticServe{cmd: cmd, cleanup: cleanup, listen: listen}
	serve.watchWait()
	return serve, nil
}

func (s *RcloneResticServe) watchWait() {
	s.waitDone = make(chan struct{})
	go func() {
		err := s.cmd.Wait()
		s.waitMu.Lock()
		s.waitErr = err
		s.waitMu.Unlock()
		close(s.waitDone)
	}()
}

func (s *RcloneResticServe) waitResult() error {
	<-s.waitDone
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	return s.waitErr
}

func (s *RcloneResticServe) hasExited() bool {
	select {
	case <-s.waitDone:
		return true
	default:
		return false
	}
}

// Health 只检查当前 Node 的监听端口和进程状态；它不向 Drive 发送业务请求。
// 启动后服务尚未 ready 时返回 unavailable，调用方可在同一个 Work 内重试。
func (s *RcloneResticServe) Health(ctx context.Context) error {
	if s == nil || s.cmd == nil || s.cmd.Process == nil {
		return errs.New(errs.Unavailable, "rclone_not_started", "rclone serve restic 尚未启动")
	}
	if (s.waitDone != nil && s.hasExited()) || (s.waitDone == nil && s.cmd.ProcessState != nil) {
		return errs.New(errs.Unavailable, "rclone_not_running", "rclone serve restic 已退出")
	}
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", s.listen)
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "rclone_health_unavailable", "rclone serve restic 尚未就绪")
	}
	return conn.Close()
}

// Close 停止服务并清理临时配置。超时后强制结束进程，并返回可复查的
// unknown_outcome，避免把未确认的远端服务状态当成已清理。
func (s *RcloneResticServe) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.closeOne.Do(func() {
		defer func() {
			if s.cleanup != nil {
				s.cleanup()
			}
		}()
		if s.cmd == nil || s.cmd.Process == nil {
			return
		}
		if s.waitDone == nil {
			s.watchWait()
		}
		if s.hasExited() {
			if err := s.waitResult(); err != nil {
				s.closeErr = rcloneShutdownError(ctx, "rclone_exited_before_close", err)
			} else {
				s.closeErr = rcloneShutdownError(ctx, "rclone_not_running")
			}
			return
		}
		if ctx.Err() != nil {
			killErr := s.cmd.Process.Kill()
			waitErr := s.waitResult()
			s.closeErr = rcloneShutdownError(ctx, "rclone_shutdown_unknown", killErr, waitErr)
			return
		}
		signalErr := s.cmd.Process.Signal(os.Interrupt)
		if signalErr != nil {
			killErr := s.cmd.Process.Kill()
			waitErr := s.waitResult()
			s.closeErr = rcloneShutdownError(ctx, "rclone_signal_failed", signalErr, killErr, waitErr)
			return
		}
		select {
		case <-s.waitDone:
			waitErr := s.waitResult()
			if ctx.Err() != nil {
				s.closeErr = rcloneShutdownError(ctx, "rclone_shutdown_unknown", waitErr)
			} else if waitErr != nil && !normalInterruptExit(waitErr) {
				s.closeErr = rcloneShutdownError(ctx, "rclone_shutdown_failed", waitErr)
			}
		case <-ctx.Done():
			killErr := s.cmd.Process.Kill()
			waitErr := s.waitResult()
			s.closeErr = rcloneShutdownError(ctx, "rclone_shutdown_unknown", killErr, waitErr)
		}
	})
	return s.closeErr
}

func normalInterruptExit(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 130
}

func rcloneShutdownError(ctx context.Context, reason string, causes ...error) error {
	code := errs.Unavailable
	if ctx.Err() != nil {
		causes = append(causes, ctx.Err())
		code = errs.UnknownOutcome
		reason = "rclone_shutdown_unknown"
	}
	return errs.Wrap(errors.Join(causes...), code, reason, "rclone serve restic 未能确认正常停止")
}

// WaitUntilHealthy 提供一个小而明确的启动窗口；它不改变错误状态机，
// 超时只表示本次服务未 ready。
func (s *RcloneResticServe) WaitUntilHealthy(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = 50 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := s.Health(ctx); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errs.New(errs.Timeout, "rclone_health_timeout", "rclone serve restic 启动检查超时")
		case <-ticker.C:
		}
	}
}
