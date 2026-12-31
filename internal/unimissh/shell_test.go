//go:build !windows

package unimissh

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestTerminalDisconnectStopsForeground(t *testing.T) {
	t.Setenv("UNIMI_TEST_SECRET", "private")
	dir := t.TempDir()
	client, ctx, stop := loopback(t, ServerConfig{Root: dir, Shell: true})
	defer stop()
	term, err := client.OpenTerminal(ctx, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer term.Close()
	// 前台进程忽略挂断信号，单独关闭终端或只杀 shell 均无法通过。
	if _, err := io.WriteString(term, `printf '%s' "${UNIMI_TEST_SECRET-unset}" > env; sh -c 'trap "" HUP; echo $$ > pid; exec sleep 12'`+"\n"); err != nil {
		t.Fatal(err)
	}
	pid := foregroundPID(t, dir)
	if data, err := os.ReadFile(filepath.Join(dir, "env")); err != nil || string(data) != "unset" {
		t.Fatalf("service environment inherited: %v", err)
	}
	term.Close()
	waitStopped(t, pid)
}

func foregroundPID(t *testing.T, dir string) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var pid int
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(filepath.Join(dir, "pid"))
		if err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			if pid > 1 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pid <= 1 {
		t.Fatal("foreground process did not start")
	}
	return pid
}

func waitStopped(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("foreground pid %d still running", pid)
}

func TestExecGrant(t *testing.T) {
	dir := t.TempDir()
	shell, ctx, stop := loopback(t, ServerConfig{Root: dir, Shell: true})
	defer stop()
	if _, err := shell.Run(ctx, "true"); err == nil {
		t.Fatal("shell grant allowed exec")
	}
	client, ctx, stop := loopback(t, ServerConfig{Root: dir, Exec: true})
	defer stop()
	if _, err := client.OpenTerminal(ctx, 80, 24); err == nil {
		t.Fatal("exec grant allowed PTY")
	}
	result, err := client.Run(ctx, `[[ -n "$BASH_VERSION" ]] && printf '%s' "$PWD"; printf error >&2; exit 17`)
	if err != nil || result != (CommandResult{Stdout: dir, Stderr: "error", ExitCode: 17}) {
		t.Fatalf("exec result %+v, %v", result, err)
	}
	result, err = client.Run(ctx, "head -c 400000 /dev/zero; printf tail >&2")
	if err != nil || !result.Truncated || len(result.Stdout) != outputLimit || result.Stderr != "tail" || result.ExitCode != 0 {
		t.Fatalf("truncation %t stdout %d stderr %q exit %d: %v", result.Truncated, len(result.Stdout), result.Stderr, result.ExitCode, err)
	}
}

func TestExecDisconnectStopsChild(t *testing.T) {
	dir := t.TempDir()
	client, ctx, stop := loopback(t, ServerConfig{Root: dir, Exec: true})
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.Run(ctx, "sleep 12 & echo $! > pid; wait")
		done <- err
	}()
	pid := foregroundPID(t, dir)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	waitStopped(t, pid)
}

func TestRunStreamingCancel(t *testing.T) {
	dir := t.TempDir()
	client, ctx, stop := loopback(t, ServerConfig{Root: dir, Exec: true})
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	done := make(chan error, 1)
	go func() {
		_, err := client.RunStreaming(ctx, "sleep 12 & echo $! > pid; printf ready >&2; wait", writer)
		writer.Close()
		done <- err
	}()
	buf := make([]byte, 5)
	if _, err := io.ReadFull(reader, buf); err != nil || string(buf) != "ready" {
		t.Fatalf("early output %q: %v", buf, err)
	}
	pid := foregroundPID(t, dir)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	waitStopped(t, pid)
}

func TestRunStreamingLimit(t *testing.T) {
	client, ctx, stop := loopback(t, ServerConfig{Root: t.TempDir(), Exec: true})
	defer stop()
	var stream strings.Builder
	result, err := client.RunStreaming(ctx, "head -c 200000 /dev/zero & head -c 200000 /dev/zero >&2; wait; exit 17", &stream)
	if err != nil || stream.Len() != outputLimit || !result.Truncated || len(result.Stdout) != 200000 || len(result.Stderr) != 200000 || result.ExitCode != 17 {
		t.Fatalf("merged %d stdout %d stderr %d truncated %t exit %d: %v", stream.Len(), len(result.Stdout), len(result.Stderr), result.Truncated, result.ExitCode, err)
	}
}

func TestRunStreamingWriteError(t *testing.T) {
	dir := t.TempDir()
	client, ctx, stop := loopback(t, ServerConfig{Root: dir, Exec: true})
	defer stop()
	reader, writer := io.Pipe()
	reader.Close()
	_, err := client.RunStreaming(ctx, "sleep 12 & echo $! > pid; printf ready; wait", writer)
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("stream error: %v", err)
	}
	waitStopped(t, foregroundPID(t, dir))
}
