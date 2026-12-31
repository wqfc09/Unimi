//go:build !windows

package unimissh

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestCUASubsystem(t *testing.T) {
	t.Setenv("UNIMI_TEST_SECRET", "private")
	dir := t.TempDir()
	program := filepath.Join(dir, "test program")
	if err := os.WriteFile(program, []byte(`#!/bin/sh
test "$#" = 0 && test -z "$UNIMI_TEST_SECRET" && test -n "$HOME" || exit 1
echo private >&2
sleep 20 &
echo $! > pid
exec cat
`), 0700); err != nil {
		t.Fatal(err)
	}
	client, ctx, stop := loopback(t, ServerConfig{Root: dir, CUAProgram: program})
	defer stop()
	if _, err := client.Run(ctx, "true"); err == nil {
		t.Fatal("CUA grant allowed exec")
	}
	stream, err := client.OpenCUA(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := client.OpenCUA(ctx); err == nil {
		t.Fatal("concurrent desktop session accepted")
	}
	data := []byte("hello\x00\xff\r\n")
	if _, err := stream.Write(data); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(data))
	if _, err := io.ReadFull(stream, got); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("received %q, %v", got, err)
	}
	pid := foregroundPID(t, dir)
	stream.Close()
	waitStopped(t, pid)
}

func TestCUAStop(t *testing.T) {
	for _, mode := range []string{"cancel", "shutdown", "exit"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			program := filepath.Join(dir, "program")
			script := "#!/bin/sh\nsleep 20 &\necho $! > pid\nwait\n"
			if mode == "exit" {
				script = "#!/bin/sh\nsleep 20 &\necho $! > pid\nprintf tail\n"
			}
			if err := os.WriteFile(program, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			client, _, stop := loopback(t, ServerConfig{Root: dir, CUAProgram: program})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stream, err := client.OpenCUA(ctx)
			if err != nil {
				stop()
				t.Fatal(err)
			}
			defer stream.Close()
			pid := foregroundPID(t, dir)
			switch mode {
			case "shutdown":
				stop()
			case "cancel":
				defer stop()
				cancel()
			case "exit":
				defer stop()
				data, err := io.ReadAll(stream)
				if err != nil || string(data) != "tail" {
					t.Fatalf("received %q, %v", data, err)
				}
			}
			waitStopped(t, pid)
		})
	}
}
