package runtimebroker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

var testToken = strings.Repeat("fake-worker-", 6)

func TestAuthenticationGatesCore(t *testing.T) {
	b, corePath, workerPath, _, _ := testBroker(t)
	for _, preface := range []string{"{\"token\":\"incorrect\"}\n", strings.Repeat("x", maxAuthenticationBytes) + "\n"} {
		worker := testDial(t, workerPath)
		if _, err := io.WriteString(worker, preface); err != nil {
			t.Fatal(err)
		}
		// 没有通过认证的 worker 时，Core 立即拒绝，不转发这条假握手秘密。
		core := testDial(t, corePath)
		_, _ = io.WriteString(core, "{\"token\":\"FAKE-CORE-HANDSHAKE-SECRET\"}\n")
		_ = core.Close()
		data, err := io.ReadAll(worker)
		// 超长帧还留有未读取的换行，Linux 可能在完整拒绝帧之后报告连接重置。
		resetAfterOversize := len(preface) > maxAuthenticationBytes && errors.Is(err, syscall.ECONNRESET)
		if err != nil && !resetAfterOversize {
			t.Fatal(err)
		}
		_ = worker.Close()
		if string(data) != "{\"ok\":false}\n" {
			t.Fatalf("unauthenticated worker must only receive a generic refusal: %q", data)
		}
		testWaitState(t, b, func(s State) bool { return !s.Authenticating && !s.WorkerReady && !s.Paired })
	}
}

func TestTransparentRelayAndReconnect(t *testing.T) {
	b, corePath, workerPath, _, _ := testBroker(t)
	// 模拟同一个 worker 对象跨连接持有线程状态；代理不保存或重放业务请求。
	counter := 0
	for attachment := 0; attachment < 2; attachment++ {
		preface := "{\"token\":\"" + testToken + "\"}\n"
		notification := "{\"jsonrpc\":\"2.0\",\"method\":\"event\",\"params\":\"" + strings.Repeat("x", 8192) + "\"}\n"
		worker := testDial(t, workerPath)
		// 认证帧与后续 NDJSON 在同一次写入，验证预读字节不会被吞掉。
		if _, err := io.WriteString(worker, preface+notification); err != nil {
			t.Fatal(err)
		}
		workerReader := bufio.NewReader(worker)
		if line, err := workerReader.ReadString('\n'); err != nil || line != "{\"ok\":true}\n" {
			t.Fatalf("worker authentication: %q %v", line, err)
		}
		testWaitState(t, b, func(s State) bool { return s.WorkerReady })
		core := testDial(t, corePath)
		coreReader := bufio.NewReader(core)
		if line, err := coreReader.ReadString('\n'); err != nil || line != notification {
			t.Fatalf("worker-to-Core bytes changed: received %d bytes, error %v", len(line), err)
		}
		request := "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"increment\",\"params\":\"" + strings.Repeat("y", 8192) + "\"}\n"
		if _, err := io.WriteString(core, request); err != nil {
			t.Fatal(err)
		}
		if line, err := workerReader.ReadString('\n'); err != nil || line != request {
			t.Fatalf("Core-to-worker bytes changed: received %d bytes, error %v", len(line), err)
		}
		counter++
		result := fmt.Sprintf("{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":%d}\n", counter)
		if _, err := io.WriteString(worker, result); err != nil {
			t.Fatal(err)
		}
		if line, err := coreReader.ReadString('\n'); err != nil || line != result {
			t.Fatalf("worker state did not survive attachment %d: %q %v", attachment, line, err)
		}
		_ = core.Close()
		testExpectClosed(t, worker)
		_ = worker.Close()
		testWaitState(t, b, func(s State) bool { return !s.Paired && !s.WorkerReady })
	}
	if counter != 2 {
		t.Fatalf("simulated worker object lost state: %d", counter)
	}
}

func TestAdmissionAndClose(t *testing.T) {
	for _, stage := range []string{"authenticating", "worker-waiting", "paired"} {
		t.Run(stage, func(t *testing.T) {
			b, corePath, workerPath, cancel, served := testBroker(t)
			worker := testDial(t, workerPath)
			if stage != "authenticating" {
				if _, err := io.WriteString(worker, "{\"token\":\""+testToken+"\"}\n"); err != nil {
					t.Fatal(err)
				}
				if line, err := bufio.NewReader(worker).ReadString('\n'); err != nil || line != "{\"ok\":true}\n" {
					t.Fatalf("worker authentication: %q %v", line, err)
				}
				testWaitState(t, b, func(s State) bool { return s.WorkerReady })
			} else {
				testWaitState(t, b, func(s State) bool { return s.Authenticating })
			}
			extraWorker := testDial(t, workerPath)
			testExpectClosed(t, extraWorker)
			_ = extraWorker.Close()
			var core *net.UnixConn
			if stage == "paired" {
				core = testDial(t, corePath)
				testWaitState(t, b, func(s State) bool { return s.Paired })
				extraCore := testDial(t, corePath)
				testExpectClosed(t, extraCore)
				_ = extraCore.Close()
				if _, err := io.WriteString(core, "still-current\n"); err != nil {
					t.Fatal(err)
				}
				if line, err := bufio.NewReader(worker).ReadString('\n'); err != nil || line != "still-current\n" {
					t.Fatalf("additional connection replaced the active pair: %q %v", line, err)
				}
			}
			if stage == "authenticating" {
				cancel()
			} else if err := b.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-served:
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("Close/cancellation did not collect all broker goroutines")
			}
			testExpectClosed(t, worker)
			_ = worker.Close()
			if core != nil {
				testExpectClosed(t, core)
				_ = core.Close()
			}
			if state := b.State(); state != (State{Closed: true}) {
				t.Fatalf("Close retained connections: %+v", state)
			}
			for _, path := range []string{corePath, workerPath} {
				if conn, err := net.Dial("unix", path); err == nil {
					_ = conn.Close()
					t.Fatal("Close left a listener active")
				}
			}
		})
	}
}

func testBroker(t *testing.T) (*Broker, string, string, context.CancelFunc, <-chan error) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "unimi-broker-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	corePath, workerPath := filepath.Join(dir, "core.sock"), filepath.Join(dir, "worker.sock")
	core, err := net.ListenUnix("unix", &net.UnixAddr{Name: corePath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := net.ListenUnix("unix", &net.UnixAddr{Name: workerPath, Net: "unix"})
	if err != nil {
		_ = core.Close()
		t.Fatal(err)
	}
	for _, path := range []string{corePath, workerPath} {
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	b, err := New(core, worker, testToken)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- b.Serve(ctx) }()
	t.Cleanup(func() { cancel(); _ = b.Close() })
	return b, corePath, workerPath, cancel, served
}

func testDial(t *testing.T, path string) *net.UnixConn {
	t.Helper()
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn
}

func testWaitState(t *testing.T, b *Broker, matches func(State) bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		if matches(b.State()) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("broker state did not converge: %+v", b.State())
		}
		time.Sleep(time.Millisecond)
	}
}

func testExpectClosed(t *testing.T, conn *net.UnixConn) {
	t.Helper()
	var data [1]byte
	if n, err := conn.Read(data[:]); err == nil || n != 0 {
		t.Fatalf("connection remained active: %d %v", n, err)
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("connection did not close before its deadline")
	}
}
