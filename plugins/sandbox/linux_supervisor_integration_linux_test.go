//go:build sandboxintegration

package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

// TestLinuxSupervisorLifecycle 只使用调用者提供的本轮专属临时 cgroup 父目录。
func TestLinuxSupervisorLifecycle(t *testing.T) {
	switch os.Getenv("UNIMI_SUPERVISOR_TEST_MODE") {
	case "client":
		runLinuxSupervisorTestClient()
		return
	case "worker", "background":
		runLinuxSupervisorTestWorker()
		return
	}
	for _, name := range []string{"UNIMI_BWRAP_PATH", "UNIMI_SUPERVISOR_PATH", "UNIMI_CGROUP_PARENT"} {
		if !filepath.IsAbs(os.Getenv(name)) {
			t.Fatalf("%s must name the absolute path of a fixture created for this test", name)
		}
	}
	root, err := os.MkdirTemp("", "unimi-sv-")
	if err != nil {
		t.Fatal(err)
	}
	removeRoot := false
	t.Cleanup(func() {
		if removeRoot {
			if err := os.RemoveAll(root); err != nil {
				t.Error(err)
			}
		} else {
			t.Logf("retained test fixture for reconciliation: %s", root)
		}
	})
	rw := filepath.Join(root, "work")
	control := filepath.Join(root, "control")
	for _, path := range []string{rw, control} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := exec.CommandContext(ctx, executable, "-test.run=^TestLinuxSupervisorLifecycle$")
	client.Env = append(os.Environ(), "UNIMI_SUPERVISOR_TEST_MODE=client", "UNIMI_SUPERVISOR_TEST_ROOT="+root, "UNIMI_SUPERVISOR_TEST_EXE="+executable)
	client.WaitDelay = time.Second
	output, clientErr := client.CombinedOutput()
	data, err := os.ReadFile(filepath.Join(control, "handle.json"))
	if err != nil {
		t.Fatalf("client result %v; cannot load reconciliation handle: %v\n%s", clientErr, err, output)
	}
	var h role.Handle
	if err := json.Unmarshal(data, &h); err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := StopLinuxSupervisor(cleanup, h, 2*time.Second); err != nil {
				t.Errorf("cleanup stop failed; retain fixture for investigation: %v", err)
				return
			}
			if err := CloseLinuxSupervisor(cleanup, h); err != nil {
				t.Errorf("cleanup close failed: %v", err)
				return
			}
			removeRoot = true
		}
	}()
	if clientErr != nil {
		t.Fatalf("create/start client failed: %v\n%s", clientErr, output)
	}
	// 创建客户端已退出，当前进程只拿序列化 Handle 重连。
	observed, err := InspectLinuxSupervisor(ctx, h)
	if err != nil || !observed.Alive || len(observed.Processes) < 2 {
		t.Fatalf("worker did not survive client exit: %+v %v", observed, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(h.Socket), "worker.json")); !os.IsNotExist(err) {
		t.Fatalf("worker setup must never be persisted: %v", err)
	}
	if err := filepath.WalkDir(control, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, secret := range []string{"FAKE-ARGV-SECRET-FOR-TEST", "FAKE-ENV-SECRET-FOR-TEST"} {
			if bytes.Contains(data, []byte(secret)) {
				return fmt.Errorf("fake worker secret persisted in test control file %s", path)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	heartbeat := filepath.Join(rw, "heartbeat")
	waitLinuxTestFile(t, heartbeat)
	before, err := os.ReadFile(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	after, err := os.ReadFile(heartbeat)
	if err != nil || string(before) == string(after) {
		t.Fatalf("setsid child stopped progressing after client exit: %q %q %v", before, after, err)
	}
	if err := StopLinuxSupervisor(ctx, h, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	observed, err = InspectLinuxSupervisor(ctx, h)
	if err != nil || observed.Alive || len(observed.Processes) != 0 {
		t.Fatalf("stop must confirm populated=0: %+v %v", observed, err)
	}
	before, err = os.ReadFile(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	after, err = os.ReadFile(heartbeat)
	if err != nil || string(before) != string(after) {
		t.Fatalf("background child continued after stop: %q %q %v", before, after, err)
	}
	if _, err := StartLinuxSupervisor(ctx, h, []string{executable}, nil); err == nil {
		t.Fatal("stopped sandbox accepted restart")
	}
	if err := CloseLinuxSupervisor(ctx, h); err != nil {
		t.Fatal(err)
	}
	closed = true
	removeRoot = true
	cgroup := filepath.Join(os.Getenv("UNIMI_CGROUP_PARENT"), "unimi-"+h.ID)
	if _, err := os.Stat(cgroup); !os.IsNotExist(err) {
		t.Fatalf("empty test cgroup was not removed: %v", err)
	}
	t.Log("client exit/reconnect, persistent worker, setsid background heartbeat, cgroup.kill populated=0, empty cgroup removal: passed")
}

func runLinuxSupervisorTestClient() {
	fail := func(err error) { fmt.Fprintln(os.Stderr, err); os.Exit(2) }
	root, executable := os.Getenv("UNIMI_SUPERVISOR_TEST_ROOT"), os.Getenv("UNIMI_SUPERVISOR_TEST_EXE")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := LinuxSupervisorConfig{HelperPath: os.Getenv("UNIMI_SUPERVISOR_PATH"), BubblewrapPath: os.Getenv("UNIMI_BWRAP_PATH"), CgroupParent: os.Getenv("UNIMI_CGROUP_PARENT"), RuntimeParent: filepath.Join(root, "control")}
	spec := role.Spec{View: role.View{ReadOnly: []string{executable}, ReadWrite: []string{filepath.Join(root, "work")}, Workdir: filepath.Join(root, "work")}, Network: role.NetSpec{Policy: "none"}}
	h, err := CreateLinuxSupervisor(ctx, cfg, spec)
	if h.ID != "" {
		data, marshalErr := json.Marshal(h)
		if marshalErr != nil {
			fail(marshalErr)
		}
		if writeErr := os.WriteFile(filepath.Join(root, "control", "handle.json"), data, 0600); writeErr != nil {
			fail(writeErr)
		}
	}
	if err != nil {
		fail(err)
	}
	if _, err := StartLinuxSupervisor(ctx, h, []string{executable, "-test.run=^TestLinuxSupervisorLifecycle$", "FAKE-ARGV-SECRET-FOR-TEST"}, map[string]string{"UNIMI_SUPERVISOR_TEST_MODE": "worker", "UNIMI_SUPERVISOR_TEST_EXE": executable, "UNIMI_SUPERVISOR_TEST_WORK": filepath.Join(root, "work"), "UNIMI_TEST_FAKE_SECRET": "FAKE-ENV-SECRET-FOR-TEST"}); err != nil {
		fail(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "work", "heartbeat")); err == nil {
			os.Exit(0)
		}
		if time.Now().After(deadline) {
			fail(fmt.Errorf("worker heartbeat missing; diagnostics: %s", filepath.Dir(h.Socket)))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func runLinuxSupervisorTestWorker() {
	work := os.Getenv("UNIMI_SUPERVISOR_TEST_WORK")
	if os.Getenv("UNIMI_SUPERVISOR_TEST_MODE") == "worker" {
		cmd := exec.Command(os.Getenv("UNIMI_SUPERVISOR_TEST_EXE"), "-test.run=^TestLinuxSupervisorLifecycle$")
		cmd.Env = append(os.Environ(), "UNIMI_SUPERVISOR_TEST_MODE=background")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		_ = cmd.Wait()
		os.Exit(2)
	}
	pgid, err := syscall.Getpgid(0)
	if err != nil || pgid != os.Getpid() {
		fmt.Fprintln(os.Stderr, "setsid child did not become its own process group leader", err)
		os.Exit(2)
	}
	for {
		if err := os.WriteFile(filepath.Join(work, "heartbeat"), []byte(strconv.FormatInt(time.Now().UnixNano(), 10)), 0600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitLinuxTestFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("file not created: %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
