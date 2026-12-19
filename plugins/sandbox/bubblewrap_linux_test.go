//go:build sandboxintegration

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

// TestBubblewrapIsolation 仅验证挂载与网络隔离，不验收生产后端监督能力。
func TestBubblewrapIsolation(t *testing.T) {
	if os.Getenv("UNIMI_LINUX_TEST_HELPER") != "" {
		runBubblewrapHelper()
		return
	}
	bwrap := os.Getenv("UNIMI_BWRAP_PATH")
	if !filepath.IsAbs(bwrap) {
		t.Fatal("UNIMI_BWRAP_PATH must name the absolute path of the test bubblewrap executable")
	}
	if info, err := os.Stat(bwrap); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		t.Fatalf("bubblewrap is not executable: %s", bwrap)
	}
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		t.Fatal(err)
	}
	ro, rw, hidden := filepath.Join(root, "read-only"), filepath.Join(root, "work"), filepath.Join(root, "read-only", "fake-credentials")
	for _, path := range []string{ro, rw, hidden} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{filepath.Join(ro, "input"): "source", filepath.Join(hidden, "key"): "FAKE-NOT-A-REAL-KEY"} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(hidden, filepath.Join(rw, "secret-link")); err != nil {
		t.Fatal(err)
	}
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	udpDone := make(chan struct{})
	go func() {
		defer close(udpDone)
		buffer := make([]byte, 32)
		for {
			n, peer, err := udp.ReadFrom(buffer)
			if err != nil {
				return
			}
			if _, err := udp.WriteTo(buffer[:n], peer); err != nil {
				return
			}
		}
	}()
	defer func() { _ = udp.Close(); <-udpDone }()
	if err := testEndpoint("tcp4", tcp.Addr().String()); err != nil {
		t.Fatalf("host TCP baseline: %v", err)
	}
	if err := testEndpoint("udp4", udp.LocalAddr().String()); err != nil {
		t.Fatalf("host UDP baseline: %v", err)
	}
	spec := role.Spec{View: role.View{ReadOnly: []string{ro, executable}, ReadWrite: []string{rw}, Hidden: []string{hidden}, Workdir: rw}, Network: role.NetSpec{Policy: "none"}}
	plan, err := PlanBubblewrap(spec)
	if err != nil {
		t.Fatal(err)
	}
	args := append(plan.Args, "--die-with-parent")
	for _, entry := range [][2]string{
		{"UNIMI_LINUX_TEST_HELPER", "parent"}, {"UNIMI_TEST_ROOT", root}, {"UNIMI_TEST_EXE", executable},
		{"UNIMI_TEST_TCP", tcp.Addr().String()}, {"UNIMI_TEST_UDP", udp.LocalAddr().String()}, {"HOME", rw},
	} {
		args = append(args, "--setenv", entry[0], entry[1])
	}
	args = append(args, "--", executable, "-test.run=^TestBubblewrapIsolation$")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bwrap, args...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = rw
	cmd.Env = []string{}
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bubblewrap isolation failed: %v (context: %v)\n%s", err, ctx.Err(), output)
	}
	if !strings.Contains(string(output), "BWRAP_ISOLATION_OK") {
		t.Fatalf("helper assertions did not complete: %s", output)
	}
	data, err := os.ReadFile(filepath.Join(ro, "input"))
	if err != nil || string(data) != "source" {
		t.Fatalf("read-only source changed: %q %v", data, err)
	}
	t.Log("read-only/write/hidden/symlink, setsid child inheritance, host TCP+UDP isolation: passed; production preconditions remain unmet")
}

func testEndpoint(network, address string) error {
	connection, err := net.DialTimeout(network, address, time.Second)
	if err != nil {
		return err
	}
	defer connection.Close()
	if network == "tcp4" {
		return nil
	}
	if err := connection.SetDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	if _, err := connection.Write([]byte("test")); err != nil {
		return err
	}
	buffer := make([]byte, 4)
	_, err = connection.Read(buffer)
	return err
}

func runBubblewrapHelper() {
	fail := func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...); os.Exit(2) }
	root := os.Getenv("UNIMI_TEST_ROOT")
	if data, err := os.ReadFile(filepath.Join(root, "read-only", "input")); err != nil || string(data) != "source" {
		fail("allowed read: %q %v", data, err)
	}
	if err := os.WriteFile(filepath.Join(root, "read-only", "input"), []byte("bad"), 0600); !errors.Is(err, syscall.EROFS) && !os.IsPermission(err) {
		fail("read-only write returned %v", err)
	}
	for _, path := range []string{filepath.Join(root, "read-only", "fake-credentials", "key"), filepath.Join(root, "work", "secret-link", "key")} {
		if _, err := os.ReadFile(path); !os.IsNotExist(err) && !os.IsPermission(err) {
			fail("hidden path returned %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "work", "result"), []byte("allowed"), 0600); err != nil {
		fail("allowed write: %v", err)
	}
	for network, address := range map[string]string{"tcp4": os.Getenv("UNIMI_TEST_TCP"), "udp4": os.Getenv("UNIMI_TEST_UDP")} {
		if err := testEndpoint(network, address); err == nil {
			fail("host %s endpoint reachable from isolated network", network)
		}
	}
	if os.Getenv("UNIMI_LINUX_TEST_HELPER") == "parent" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Getenv("UNIMI_TEST_EXE"), "-test.run=^TestBubblewrapIsolation$")
		cmd.WaitDelay = time.Second
		cmd.Env = []string{"UNIMI_LINUX_TEST_HELPER=child", "UNIMI_TEST_ROOT=" + root, "UNIMI_TEST_TCP=" + os.Getenv("UNIMI_TEST_TCP"), "UNIMI_TEST_UDP=" + os.Getenv("UNIMI_TEST_UDP")}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if output, err := cmd.CombinedOutput(); err != nil {
			fail("setsid child: %v %s", err, output)
		}
	}
	fmt.Println("BWRAP_ISOLATION_OK")
	os.Exit(0)
}
