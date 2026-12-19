package runtimet3

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
)

func TestUnixSocketBridge(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	arch := goruntime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	node := filepath.Join(root, ".tools/t3-runtime/node-v26.12.1-"+goruntime.GOOS+"-"+arch+"/bin/node")
	if _, err := os.Stat(node); err != nil {
		t.Skip("需要项目本地固定 Node 26.12.1 才能运行 socket 组合测试")
	}
	socket := filepath.Join(t.TempDir(), "agent.sock")
	cmd := exec.Command(node, filepath.Join(root, "plugins/runtime-impl/t3-bridge/test-fixture.mjs"), socket)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ready := make(chan bool, 1)
	go func() { scanner := bufio.NewScanner(stdout); ready <- scanner.Scan() && scanner.Text() == "ready" }()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("fixture did not start")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fixture startup timeout")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	bad, err := New(ctx, conn, "wrong-token")
	if err == nil {
		bad.Close()
		t.Fatal("wrong token accepted")
	}
	conn, err = net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	client, err := New(ctx, conn, "fixture-token")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	if client.Info().Caps.Approvals.Enforcement != "provider" {
		t.Fatal("Go proxy lost T3 enforcement metadata")
	}
	var unknown any
	if err = client.request(ctx, "unknown-method", struct{}{}, &unknown); err == nil {
		t.Fatal("unknown method accepted")
	}
	ref, err := client.StartThread(ctx, runtime.ThreadSpec{Model: runtime.ModelRef{Route: "fixture"}, Policy: runtime.RuntimePolicy{Mode: "test-only", Sandbox: "seatbelt"}})
	if err != nil {
		t.Fatal(err)
	}
	if ref.Instance != "runtime-t3" || ref.ID != "t3-thread:opaque" || ref.NativeID == "" {
		t.Fatalf("lost opaque ref: %+v", ref)
	}
	streamCtx, stopStream := context.WithCancel(ctx)
	events, err := client.Events(streamCtx, ref, "")
	if err != nil {
		t.Fatal(err)
	}
	turn, err := client.StartTurn(ctx, ref, runtime.TurnInput{Message: runtime.Message{Role: "user", Text: "synthetic"}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-events:
		if event.Type != runtime.TurnStarted || event.Turn == nil || *event.Turn != turn {
			t.Fatalf("lost event/ref: %+v", event)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err = client.InterruptTurn(ctx, turn); err != nil {
		t.Fatal(err)
	}
	observed, err := client.Inspect(ctx, ref)
	if err != nil || observed.Turn == nil || observed.Turn.ID != turn.ID {
		t.Fatalf("cancel acceptance became terminal: %+v %v", observed, err)
	}
	stopStream()
	for event := range events {
		if event.Type == runtime.TurnTerminal {
			t.Fatal("cancel acceptance became terminal")
		}
	}
	if _, err = client.Events(ctx, ref, "missing-cursor"); err == nil {
		t.Fatal("invalid cursor accepted")
	}
	_ = cmd.Process.Kill()
	select {
	case <-client.done:
	case <-time.After(time.Second):
		t.Fatal("disconnect not observed")
	}
	_, err = client.Inspect(ctx, ref)
	var domain *errs.Error
	if !errors.As(err, &domain) || domain.Code != errs.Unavailable {
		t.Fatalf("inspect disconnect: %v", err)
	}
	_, err = client.StartTurn(ctx, ref, runtime.TurnInput{})
	if !errors.As(err, &domain) || domain.Code != errs.UnknownOutcome || domain.SideEffect != errs.SideEffectPossible {
		t.Fatalf("write disconnect: %v", err)
	}
}
