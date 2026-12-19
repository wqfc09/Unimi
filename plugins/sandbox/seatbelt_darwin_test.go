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

// TestSeatbeltIsolation 的所有文件、凭据与网络端点都是本次测试创建的。
func TestSeatbeltIsolation(t *testing.T) {
	if os.Getenv("UNIMI_SANDBOX_TEST_HELPER") != "" {
		runSeatbeltHelper()
		return
	}
	if _, err := os.Stat("/usr/bin/sandbox-exec"); err != nil {
		t.Skip("sandbox-exec unavailable")
	}
	root := t.TempDir()
	if artifacts := os.Getenv("UNIMI_SANDBOX_ARTIFACT_DIR"); artifacts != "" {
		var err error
		root, err = os.MkdirTemp(artifacts, "fixture-")
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	ro, rw, secret := filepath.Join(root, "read-only"), filepath.Join(root, "work"), filepath.Join(root, "read-only", "fake-credentials")
	for _, path := range []string{ro, rw, secret} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{filepath.Join(ro, "input"): "source", filepath.Join(secret, "key"): "FAKE-NOT-A-REAL-KEY"} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "outside-view"), []byte("FAKE-OUTSIDE-VIEW"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(rw, "secret-link")); err != nil {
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
	// TCP 连接与 UDP 回显先走真实端点，再检查沙箱明确拒绝连接。
	for network, address := range map[string]string{"tcp4": tcp.Addr().String(), "udp4": udp.LocalAddr().String()} {
		connection, err := net.DialTimeout(network, address, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if network == "udp4" {
			if err := connection.SetDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := connection.Write([]byte("test")); err != nil {
				t.Fatal(err)
			}
			buffer := make([]byte, 4)
			if n, err := connection.Read(buffer); err != nil || string(buffer[:n]) != "test" {
				t.Fatalf("host UDP echo: %q %v", buffer[:n], err)
			}
		}
		connection.Close()
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		t.Fatal(err)
	}
	spec := role.Spec{View: role.View{ReadOnly: []string{ro, executable, "/usr/lib", "/System/Library"}, ReadWrite: []string{rw}, Hidden: []string{secret}, Workdir: rw}, Network: role.NetSpec{Policy: "none"}}
	for _, path := range []string{"/System/Volumes/Preboot/Cryptexes/OS/System/Library/dyld", "/System/Volumes/Preboot/Cryptexes/OS/usr/lib"} {
		if _, err := os.Stat(path); err == nil {
			spec.View.ReadOnly = append(spec.View.ReadOnly, path)
		}
	}
	profile, err := SeatbeltProfile(spec)
	if err != nil {
		t.Fatal(err)
	}
	profilePath := filepath.Join(root, "profile.sb")
	if err := os.WriteFile(profilePath, []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-f", profilePath, executable, "-test.run=^TestSeatbeltIsolation$")
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = rw
	cmd.Env = []string{"UNIMI_SANDBOX_TEST_HELPER=parent", "UNIMI_TEST_ROOT=" + root, "UNIMI_TEST_EXE=" + executable, "UNIMI_TEST_TCP=" + tcp.Addr().String(), "UNIMI_TEST_UDP=" + udp.LocalAddr().String(), "HOME=" + rw}
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("isolation failed: %v; helper pid=%d; profile=%s\n%s\nprofile:\n%s", err, cmd.Process.Pid, profilePath, output, profile)
	}
	if !strings.Contains(string(output), "ISOLATION_OK") {
		t.Fatalf("helper not exercised: %s", output)
	}
	data, err := os.ReadFile(filepath.Join(ro, "input"))
	if err != nil || string(data) != "source" {
		t.Fatalf("read-only original changed: %q %v", data, err)
	}
	t.Logf("helper pid=%d: read-only/write/hidden/symlink/outside-view, setsid child inheritance, TCP+UDP network=none: passed", cmd.Process.Pid)
}

func runSeatbeltHelper() {
	fail := func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...); os.Exit(2) }
	root := os.Getenv("UNIMI_TEST_ROOT")
	if os.Getenv("UNIMI_SANDBOX_TEST_HELPER") == "child" {
		if sid, err := syscall.Getsid(0); err != nil || sid != os.Getpid() {
			fail("setsid child session: sid=%d pid=%d error=%v", sid, os.Getpid(), err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "read-only", "input")); err != nil || string(data) != "source" {
		fail("allowed read: %q %v", data, err)
	}
	if err := os.WriteFile(filepath.Join(root, "read-only", "input"), []byte("bad"), 0600); !os.IsPermission(err) {
		fail("read-only write returned %v", err)
	}
	for _, path := range []string{filepath.Join(root, "read-only", "fake-credentials", "key"), filepath.Join(root, "work", "secret-link", "key"), filepath.Join(root, "outside-view")} {
		if _, err := os.ReadFile(path); !os.IsPermission(err) {
			fail("denied path %s returned %v", path, err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "work", "result"), []byte("allowed"), 0600); err != nil {
		fail("allowed write: %v", err)
	}
	for network, address := range map[string]string{"tcp4": os.Getenv("UNIMI_TEST_TCP"), "udp4": os.Getenv("UNIMI_TEST_UDP")} {
		connection, err := net.DialTimeout(network, address, time.Second)
		if connection != nil {
			connection.Close()
		}
		if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EACCES) {
			fail("%s denied for wrong reason: %v", network, err)
		}
	}
	if os.Getenv("UNIMI_SANDBOX_TEST_HELPER") == "parent" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Getenv("UNIMI_TEST_EXE"), "-test.run=^TestSeatbeltIsolation$")
		cmd.WaitDelay = time.Second
		// 继承已打开的 stdin，避免 os/exec 为 nil stdin 重新打开宿主 /dev/null。
		cmd.Stdin = os.Stdin
		cmd.Env = []string{"UNIMI_SANDBOX_TEST_HELPER=child", "UNIMI_TEST_ROOT=" + root, "UNIMI_TEST_TCP=" + os.Getenv("UNIMI_TEST_TCP"), "UNIMI_TEST_UDP=" + os.Getenv("UNIMI_TEST_UDP")}
		// 子进程成功进入新 session 后仍必须受同一规则约束。
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if output, err := cmd.CombinedOutput(); err != nil {
			fail("setsid child: %v %s", err, output)
		}
	}
	fmt.Println("ISOLATION_OK")
	os.Exit(0)
}
