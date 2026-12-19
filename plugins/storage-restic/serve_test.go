package restic

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"testing"
	"time"
)

func TestRcloneServeHelperProcess(t *testing.T) {
	mode := os.Getenv("UNIMI_RCLONE_SERVE_HELPER")
	if mode == "" {
		return
	}
	if mode == "exit" {
		fmt.Fprintln(os.Stdout, "ready")
		os.Exit(23)
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	fmt.Fprintln(os.Stdout, "ready")
	<-signals
	if mode == "interrupt" {
		os.Exit(130)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func startRcloneServeHelper(t *testing.T, mode string) *RcloneResticServe {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRcloneServeHelperProcess$")
	cmd.Env = append(os.Environ(), "UNIMI_RCLONE_SERVE_HELPER="+mode)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("helper readiness = %q, %v", line, err)
	}
	serve := &RcloneResticServe{cmd: cmd}
	serve.watchWait()
	return serve
}

func TestRcloneResticServeCloseLifecycle(t *testing.T) {
	t.Run("active interrupt exit 130 is normal", func(t *testing.T) {
		serve := startRcloneServeHelper(t, "interrupt")
		serve.cleanup = func() {
			if !serve.hasExited() {
				t.Error("cleanup ran before Wait reaped the process")
			}
		}
		if err := serve.Close(context.Background()); err != nil {
			t.Fatalf("Close() = %v", err)
		}
	})

	t.Run("prior abnormal exit remains visible", func(t *testing.T) {
		serve := startRcloneServeHelper(t, "exit")
		<-serve.waitDone
		err := serve.Close(context.Background())
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 23 {
			t.Fatalf("Close() = %v, want visible exit status 23", err)
		}
	})

	t.Run("deadline retains cause and reaps", func(t *testing.T) {
		serve := startRcloneServeHelper(t, "hold")
		serve.cleanup = func() {
			if !serve.hasExited() {
				t.Error("cleanup ran before Wait reaped the process")
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		err := serve.Close(ctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Close() = %v, want DeadlineExceeded cause", err)
		}
		if !serve.hasExited() || serve.cmd.ProcessState == nil {
			t.Fatal("Close() returned before the child process was reaped")
		}
	})

	t.Run("cancel kills and reaps", func(t *testing.T) {
		serve := startRcloneServeHelper(t, "hold")
		serve.cleanup = func() {
			if !serve.hasExited() {
				t.Error("cleanup ran before Wait reaped the process")
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := serve.Close(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Close() = %v, want Canceled cause", err)
		}
		if !serve.hasExited() || serve.cmd.ProcessState == nil {
			t.Fatal("Close() returned before the child process was reaped")
		}
	})
}
