package integration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	rt "github.com/wqfc09/unimi/core/contract/roles/runtime"
	runtimet3 "github.com/wqfc09/unimi/plugins/runtime-t3"
	"github.com/wqfc09/unimi/plugins/sandbox/runtimebroker"
)

// 此组合只验证真实Go broker/Node worker/Go代理的重连，不启动SDK或模型。
func TestRuntimeBrokerPreservesNodeWorkerAcrossCoreReconnect(t *testing.T) {
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	node := os.Getenv("UNIMI_T3_NODE")
	if node == "" && runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		node = filepath.Join(repo, ".tools/t3-runtime/node-v26.12.1-darwin-arm64/bin/node")
	}
	if node == "" {
		t.Skip("set UNIMI_T3_NODE to the pinned Node executable")
	}
	if _, err := os.Stat(node); err != nil {
		t.Skip("pinned Node unavailable")
	}
	root, err := os.MkdirTemp("/tmp", "urb-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	listen := func(name string) *net.UnixListener {
		l, e := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(root, name), Net: "unix"})
		if e != nil {
			t.Fatal(e)
		}
		if e = os.Chmod(l.Addr().String(), 0600); e != nil {
			t.Fatal(e)
		}
		return l
	}
	core, worker := listen("core"), listen("worker")
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	token := hex.EncodeToString(secret)
	broker, err := runtimebroker.New(core, worker, token)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- broker.Serve(ctx) }()
	t.Cleanup(func() {
		_ = broker.Close()
		if err := <-served; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
	script := `
const base = process.env.UNIMI_TEST_MODULE;
const {fixtureBridge} = await import(base + '/test-fixture.mjs');
const {connectSupervisedWorker} = await import(base + '/worker.mjs');
const fixture = fixtureBridge();
const factory = {...fixture.bridge.factory, caps: fixture.bridge.info.caps};
const worker = await connectSupervisedWorker({socketPath:process.env.UNIMI_TEST_SOCKET, token:process.env.UNIMI_TEST_TOKEN, factory});
process.stdin.once('data',async()=>{
 console.log(JSON.stringify({startThread:fixture.calls.filter(c=>c.method==='ensureThread').length,startTurn:fixture.calls.filter(c=>c.method==='startTurn').length}));
 await worker.close();
 process.stdin.destroy();
});
`
	cmd := exec.CommandContext(ctx, node, "--input-type=module", "-e", script)
	cmd.Env = []string{"UNIMI_TEST_MODULE=file://" + filepath.Join(repo, "plugins/runtime-impl/t3-bridge"), "UNIMI_TEST_SOCKET=" + worker.Addr().String(), "UNIMI_TEST_TOKEN=" + token}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		_ = stdin.Close()
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	attach := func() *runtimet3.Client {
		for !broker.State().WorkerReady {
			select {
			case <-ctx.Done():
				t.Fatal("worker not ready")
			case <-time.After(10 * time.Millisecond):
			}
		}
		conn, e := (&net.Dialer{}).DialContext(ctx, "unix", core.Addr().String())
		if e != nil {
			t.Fatal(e)
		}
		client, e := runtimet3.New(ctx, conn, token)
		if e != nil {
			t.Fatal(e)
		}
		return client
	}
	first := attach()
	ref, err := first.StartThread(ctx, rt.ThreadSpec{Identity: "agt_fixture", Model: rt.ModelRef{Route: "fixture"}, Policy: rt.RuntimePolicy{Mode: "test-only", Sandbox: "seatbelt"}})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := first.StartTurn(ctx, ref, rt.TurnInput{Message: rt.Message{Role: "user", Text: "synthetic"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	second := attach()
	defer second.Close()
	observed, err := second.Inspect(ctx, ref)
	if err != nil || !observed.Alive || observed.Turn == nil || *observed.Turn != turn {
		t.Fatalf("worker thread/turn changed after Core reconnect: %+v %v", observed, err)
	}
	if _, err = stdin.Write([]byte("report\n")); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		t.Fatal("worker did not report call counters", scanner.Err())
	}
	var counts struct {
		StartThread int `json:"startThread"`
		StartTurn   int `json:"startTurn"`
	}
	if err = json.Unmarshal(scanner.Bytes(), &counts); err != nil {
		t.Fatal(err)
	}
	if counts.StartThread != 1 || counts.StartTurn != 1 {
		t.Fatalf("operations replayed: %+v", counts)
	}
	err = cmd.Wait()
	waited = true
	if err != nil {
		t.Fatalf("worker did not exit: %v %s", err, stderr.String())
	}
}
