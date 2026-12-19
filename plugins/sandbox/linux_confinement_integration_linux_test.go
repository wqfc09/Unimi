//go:build sandboxintegration

package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"

	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	"golang.org/x/sys/unix"
)

// TestLinuxConfinementNamespace 故意把 RO 测试目录以可写方式挂入，只由 Landlock 拒写。
func TestLinuxConfinementNamespace(t *testing.T) {
	if linuxConfinementFixtureWorker(t) {
		return
	}
	root, executable, view, env := linuxConfinementFixture(t)
	payload, err := json.Marshal(linuxEgressCommand{Argv: []string{executable, "-test.run=^TestLinuxConfinementNamespace$"}, Env: env, View: view})
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"--unshare-all", "--die-with-parent", "--cap-drop", "ALL", "--clearenv", "--dev", "/dev", "--proc", "/proc", "--tmpfs", linuxScratchRoot, "--bind", root, root, "--ro-bind", executable, executable, "--ro-bind", os.Getenv("UNIMI_SUPERVISOR_PATH"), linuxEgressHelper, "--chdir", view.Workdir, "--", linuxEgressHelper, "egress-relay"}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Getenv("UNIMI_BWRAP_PATH"), args...)
	command.Env = []string{}
	command.Stdin = bytes.NewReader(payload)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("isolated confinement helper: %v\n%s", err, output)
	}
	if _, err := os.Stat(filepath.Join(view.Workdir, "passed")); err != nil {
		t.Fatal("confinement probe did not finish:", err)
	}
	t.Log("Landlock independently denied readable/out-of-policy path and writable bind; write/rename, exec/setsid descendants, threads, sockets and seccomp deny checks passed")
}

// TestLinuxConfinementSupervisor 覆盖正式监督切片的 none 和代理启动路径。
func TestLinuxConfinementSupervisor(t *testing.T) {
	if linuxConfinementFixtureWorker(t) {
		return
	}
	for _, policy := range []string{"none", "public_no_lan"} {
		t.Run(policy, func(t *testing.T) {
			root, executable, view, env := linuxConfinementFixture(t)
			control := filepath.Join(root, "control")
			if err := os.Mkdir(control, 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cfg := LinuxSupervisorConfig{HelperPath: os.Getenv("UNIMI_SUPERVISOR_PATH"), BubblewrapPath: os.Getenv("UNIMI_BWRAP_PATH"), CgroupParent: os.Getenv("UNIMI_CGROUP_PARENT"), RuntimeParent: control}
			handle, err := CreateLinuxSupervisor(ctx, cfg, role.Spec{View: view, Network: role.NetSpec{Policy: policy}})
			if handle.ID != "" {
				data, marshalErr := json.Marshal(handle)
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				if err := os.WriteFile(filepath.Join(control, "handle.json"), data, 0600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					cleanup, cancel := context.WithTimeout(context.Background(), 6*time.Second)
					defer cancel()
					if err := StopLinuxSupervisor(cleanup, handle, 3*time.Second); err != nil {
						t.Errorf("retained %s: stop unconfirmed: %v", root, err)
						return
					}
					if err := CloseLinuxSupervisor(cleanup, handle); err != nil {
						t.Errorf("retained %s: close unconfirmed: %v", root, err)
						return
					}
					if err := os.RemoveAll(root); err != nil {
						t.Error(err)
					}
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			env["UNIMI_CONFINEMENT_POLICY"] = policy
			if _, err := StartLinuxSupervisor(ctx, handle, []string{executable, "-test.run=^TestLinuxConfinementSupervisor$"}, env); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(8 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(view.Workdir, "passed")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					data, _ := os.ReadFile(filepath.Join(filepath.Dir(handle.Socket), "worker.log"))
					t.Fatalf("confinement worker did not finish: %s", data)
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Log("supervisor worker and setsid descendant inherited confinement; Go threads, fork/exec, write/rename and local socket allowed")
		})
	}
}

func linuxConfinementFixture(t *testing.T) (string, string, role.View, map[string]string) {
	t.Helper()
	for _, key := range []string{"UNIMI_BWRAP_PATH", "UNIMI_SUPERVISOR_PATH"} {
		if !filepath.IsAbs(os.Getenv(key)) {
			t.Fatalf("%s must identify this run's executable fixture", key)
		}
	}
	root, err := os.MkdirTemp("", "unimi-conf-")
	if err != nil {
		t.Fatal(err)
	}
	// 监督器测试在整树停止确认后自行删除；namespace 用例由 die-with-parent 收回。
	if t.Name() == "TestLinuxConfinementNamespace" {
		t.Cleanup(func() { os.RemoveAll(root) })
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		t.Fatal(err)
	}
	ro, rw := filepath.Join(root, "readonly"), filepath.Join(root, "work")
	for _, path := range []string{ro, rw} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{filepath.Join(ro, "source"), filepath.Join(root, "outside")} {
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(ro, "source"), filepath.Join(rw, "readonly-link")); err != nil {
		t.Fatal(err)
	}
	view := role.View{ReadOnly: []string{ro, executable}, ReadWrite: []string{rw}, Workdir: rw}
	return root, executable, view, map[string]string{"UNIMI_CONFINEMENT_MODE": "worker", "UNIMI_CONFINEMENT_ROOT": root, "UNIMI_CONFINEMENT_EXE": executable, "UNIMI_CONFINEMENT_HOST_PID": strconv.Itoa(os.Getpid())}
}

func linuxConfinementFixtureWorker(t *testing.T) bool {
	if os.Getenv("UNIMI_CONFINEMENT_MODE") == "" {
		return false
	}
	root := os.Getenv("UNIMI_CONFINEMENT_ROOT")
	ro, rw := filepath.Join(root, "readonly"), filepath.Join(root, "work")
	if os.TempDir() != linuxScratchRoot {
		t.Fatalf("private scratch missing: %s", os.TempDir())
	}
	temporary, err := os.CreateTemp("", "confinement-scratch-")
	if err != nil {
		t.Fatal("private scratch write:", err)
	}
	temporary.Close()
	if err := os.Remove(temporary.Name()); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(ro, "source")); err != nil || string(data) != "fixture" {
		t.Fatalf("allowed read: %q %v", data, err)
	}
	for _, path := range []string{filepath.Join(ro, "source"), filepath.Join(rw, "readonly-link")} {
		if err := os.WriteFile(path, []byte("denied"), 0600); !os.IsPermission(err) && !errors.Is(err, unix.EROFS) {
			t.Fatalf("read-only write allowed: %s %v", path, err)
		}
	}
	if _, err := os.ReadFile(filepath.Join(root, "outside")); !os.IsNotExist(err) && !os.IsPermission(err) {
		t.Fatalf("out-of-policy read: %v", err)
	}
	if _, err := os.Open("/proc/" + os.Getenv("UNIMI_CONFINEMENT_HOST_PID") + "/mem"); err == nil {
		t.Fatal("host process memory became visible")
	}
	for name, nr := range map[string]uintptr{"ptrace": unix.SYS_PTRACE, "process_vm_readv": unix.SYS_PROCESS_VM_READV, "pidfd_getfd": unix.SYS_PIDFD_GETFD, "mount": unix.SYS_MOUNT, "unshare": unix.SYS_UNSHARE, "setns": unix.SYS_SETNS, "bpf": unix.SYS_BPF, "io_uring_setup": unix.SYS_IO_URING_SETUP} {
		_, _, errno := unix.RawSyscall(nr, 0, 0, 0)
		if errno != unix.EPERM {
			t.Fatalf("%s expected seccomp EPERM, got %v", name, errno)
		}
	}
	if _, _, errno := unix.RawSyscall(unix.SYS_CLONE3, 0, 0, 0); errno != unix.ENOSYS {
		t.Fatalf("clone3 must use inspectable clone fallback: %v", errno)
	}
	if _, _, errno := unix.RawSyscall6(unix.SYS_CLONE, unix.CLONE_NEWUSER|uintptr(unix.SIGCHLD), 0, 0, 0, 0, 0); errno != unix.EPERM {
		t.Fatalf("clone namespace creation: %v", errno)
	}
	threadResults := make(chan error, 4)
	threadsReady := make(chan struct{}, 4)
	releaseThreads := make(chan struct{})
	for range 4 {
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			threadsReady <- struct{}{}
			<-releaseThreads
			_, _, errno := unix.RawSyscall(unix.SYS_PTRACE, 0, 0, 0)
			if errno != unix.EPERM {
				threadResults <- fmt.Errorf("thread ptrace: %v", errno)
				return
			}
			threadResults <- nil
		}()
	}
	for range 4 {
		<-threadsReady
	}
	close(releaseThreads)
	for range 4 {
		if err := <-threadResults; err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal("local socket must remain available:", err)
	}
	listener.Close()
	if os.Getenv("UNIMI_CONFINEMENT_POLICY") == "public_no_lan" && os.Getenv("HTTP_PROXY") == "" {
		t.Fatal("proxy launch lost HTTP_PROXY")
	}
	for _, path := range []string{filepath.Join(rw, "from"), filepath.Join(rw, "to")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(rw, "from", "temporary"), []byte("write"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(rw, "from", "temporary"), filepath.Join(rw, "to", "renamed")); err != nil {
		t.Fatal("allowed rename:", err)
	}
	if os.Getenv("UNIMI_CONFINEMENT_MODE") == "worker" {
		command := exec.Command(os.Getenv("UNIMI_CONFINEMENT_EXE"), "-test.run=^"+t.Name()+"$")
		command.Env = append(os.Environ(), "UNIMI_CONFINEMENT_MODE=descendant")
		command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("setsid descendant confinement: %v %s", err, output)
		}
		if err := os.WriteFile(filepath.Join(rw, "passed"), []byte("confinement-ok"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return true
}
