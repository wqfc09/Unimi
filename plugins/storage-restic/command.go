package restic

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
)

type sourceRepository struct {
	store     *Store
	workspace string
}

// command 显式重建环境；秘密通过匿名管道交给子进程，错误不包含原始输出。
func (s *Store) command(ctx context.Context, ws string, from *sourceRepository, cwd string, args ...string) (*exec.Cmd, func(), error) {
	if s.secrets == nil {
		return nil, nil, errs.New(errs.Precondition, "secret_reader_required", "必须先绑定宿主秘密能力或显式注入 SecretReader")
	}
	repo, err := s.repository(ws)
	if err != nil {
		return nil, nil, err
	}
	argv := []string{"--repo", repo.Path, "--no-cache", "--password-file", "/dev/fd/3"}
	files := []*os.File{}
	writers := []*os.File{}
	cleanup := func() {
		for _, f := range files {
			_ = f.Close()
		}
		for _, f := range writers {
			_ = f.Close()
		}
	}
	addPassword := func(store *Store, repository Repository) error {
		if store.secrets == nil {
			return errs.New(errs.Precondition, "secret_reader_required", "来源尚未绑定秘密读取能力")
		}
		value, err := store.secrets.Get(ctx, repository.PasswordRef)
		if err != nil {
			return err
		}
		if len(value) == 0 || bytes.ContainsAny(value, "\r\n\x00") {
			return errs.New(errs.Precondition, "invalid_repository_password", "仓库密码必须为非空单行值")
		}
		password := append([]byte(nil), value...)
		reader, writer, err := os.Pipe()
		if err != nil {
			clear(password)
			return errs.New(errs.Internal, "password_pipe_failed", "无法创建密码管道")
		}
		files = append(files, reader)
		writers = append(writers, writer)
		go func() {
			defer clear(password)
			defer writer.Close()
			_, _ = writer.Write(password)
		}()
		return nil
	}
	if err := addPassword(s, repo); err != nil {
		cleanup()
		return nil, nil, err
	}
	if from != nil {
		src, err := from.store.repository(from.workspace)
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		if err := addPassword(from.store, src); err != nil {
			cleanup()
			return nil, nil, err
		}
		argv = append(argv, "--from-repo", src.Path, "--from-password-file", "/dev/fd/4")
	}
	argv = append(argv, args...)
	cmd := exec.CommandContext(ctx, s.config.Binary, argv...)
	cmd.Dir = cwd
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C", "HOME=/nonexistent"}
	cmd.ExtraFiles = files
	cmd.Stderr = io.Discard
	return cmd, cleanup, nil
}

func (s *Store) run(ctx context.Context, ws string, from *sourceRepository, cwd string, mutation bool, args ...string) ([]byte, error) {
	cmd, cleanup, err := s.command(ctx, ws, from, cwd, args...)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	var output bytes.Buffer
	cmd.Stdout = &output
	if err := cmd.Start(); err != nil {
		return nil, commandError(ctx, err, false)
	}
	err = cmd.Wait()
	if err != nil {
		return nil, commandError(ctx, err, mutation)
	}
	return output.Bytes(), nil
}

func commandError(ctx context.Context, err error, mutation bool) error {
	code, reason := errs.Unavailable, "restic_command_failed"
	if ctx.Err() != nil {
		code, reason = errs.Cancelled, "restic_cancelled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code, reason = errs.Timeout, "restic_timeout"
		}
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		switch exit.ExitCode() {
		case 10:
			code, reason = errs.Unavailable, "repository_unavailable"
			mutation = false
		case 11:
			code, reason = errs.Conflict, "repository_locked"
			mutation = false
		case 12:
			code, reason = errs.PermissionDenied, "repository_password_rejected"
			mutation = false
		default:
			reason += "_exit_" + strconv.Itoa(exit.ExitCode())
		}
	}
	e := errs.New(code, reason, "restic 操作未成功，原始输出未记录")
	if mutation {
		e.Code = errs.UnknownOutcome
		e.SideEffect = errs.SideEffectPossible
		e.Retryable = false
	}
	return e
}

type dumpReader struct {
	pipe    io.ReadCloser
	cmd     *exec.Cmd
	cleanup func()
	ctx     context.Context
	ended   bool
}

func (r *dumpReader) Read(p []byte) (int, error) {
	if r.ended {
		return 0, io.EOF
	}
	n, err := r.pipe.Read(p)
	if err == io.EOF && !r.ended {
		r.ended = true
		waitErr := r.cmd.Wait()
		r.cleanup()
		if waitErr != nil {
			return n, commandError(r.ctx, waitErr, false)
		}
	}
	return n, err
}
func (r *dumpReader) Close() error {
	if r.ended {
		return nil
	}
	err := r.pipe.Close()
	if !r.ended {
		r.ended = true
		// 提前关闭读取时终止本次 dump，避免子进程在无人读取的管道上等待。
		_ = r.cmd.Process.Kill()
		_ = r.cmd.Wait()
		r.cleanup()
	}
	return err
}

func snapshotNativeID(id string) string { return strings.TrimPrefix(id, "restic:") }
