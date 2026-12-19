package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestLinuxWorkerSetupPipe(t *testing.T) {
	if mode := os.Getenv("UNIMI_PIPE_TEST_HELPER"); mode != "" {
		if mode == "blocked" {
			time.Sleep(time.Minute)
			os.Exit(2)
		}
		input := os.NewFile(3, "setup-pipe")
		info, err := input.Stat()
		if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			fmt.Fprintln(os.Stderr, "setup input must be an anonymous pipe")
			os.Exit(2)
		}
		var setup struct{ Secret string }
		if err := json.NewDecoder(io.LimitReader(input, 1<<20)).Decode(&setup); err != nil || setup.Secret != strings.Repeat("FAKE-TEMPORARY-SECRET-", 12000) {
			fmt.Fprintln(os.Stderr, "setup payload mismatch")
			os.Exit(2)
		}
		_ = input.Close()
		_ = os.NewFile(4, "fake-cgroup-descriptor").Close()
		ack := os.NewFile(5, "setup-ack")
		if _, err := ack.Write([]byte{1}); err != nil {
			os.Exit(2)
		}
		_ = ack.Close()
		os.Exit(0)
	}
	// 假秘密超过常见管道容量，必须先启动读端才可完整发送。
	payload, err := json.Marshal(struct{ Secret string }{strings.Repeat("FAKE-TEMPORARY-SECRET-", 12000)})
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	procs, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer procs.Close()
	for _, mode := range []string{"consume", "blocked", "start-failed"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestLinuxWorkerSetupPipe$")
			if mode == "start-failed" {
				cmd.Path = "/this-test-executable-does-not-exist"
			}
			cmd.Env = append(os.Environ(), "UNIMI_PIPE_TEST_HELPER="+mode)
			cmd.Stderr = os.Stderr
			started := time.Now()
			err := sendLinuxWorkerSetup(cmd, procs, payload)
			if mode == "consume" {
				if err != nil {
					t.Fatalf("pipe payload delivery failed: %v", err)
				}
				if err := cmd.Wait(); err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Fatal("failed or unresponsive helper must not succeed")
			}
			if ctx.Err() != nil || time.Since(started) >= 5*time.Second {
				t.Fatal("pipe writer was not collected within the membership deadline")
			}
		})
	}
}
