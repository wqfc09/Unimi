//go:build sandboxintegration

package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

// TestLinuxAgentScopes 只管理本次临时监督器的组，不修改调用者提供的父级控制器。
func TestLinuxAgentScopes(t *testing.T) {
	switch os.Getenv("UNIMI_SCOPE_TEST_MODE") {
	case "runtime":
		runLinuxScopeRuntimeFixture(t)
		return
	case "sdk", "background", "oom":
		runLinuxScopeSDKFixture(t)
		return
	}
	for _, key := range []string{"UNIMI_BWRAP_PATH", "UNIMI_SUPERVISOR_PATH", "UNIMI_CGROUP_PARENT"} {
		if !filepath.IsAbs(os.Getenv(key)) {
			t.Fatalf("%s must identify this run's fixture", key)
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
	for _, policy := range []string{"none", "public_no_lan"} {
		t.Run(policy, func(t *testing.T) {
			root, err := os.MkdirTemp("", "us-")
			if err != nil {
				t.Fatal(err)
			}
			control, work := filepath.Join(root, "control"), filepath.Join(root, "work")
			for _, path := range []string{control, work} {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cfg := LinuxSupervisorConfig{HelperPath: os.Getenv("UNIMI_SUPERVISOR_PATH"), BubblewrapPath: os.Getenv("UNIMI_BWRAP_PATH"), CgroupParent: os.Getenv("UNIMI_CGROUP_PARENT"), RuntimeParent: control}
			spec := role.Spec{View: role.View{ReadOnly: []string{executable}, ReadWrite: []string{work}, Workdir: work}, Network: role.NetSpec{Policy: policy}, Limits: role.Limits{MemoryBytes: 256 << 20}}
			handle, createErr := CreateLinuxSupervisor(ctx, cfg, spec)
			cleaned := false
			if handle.ID != "" {
				data, err := json.Marshal(handle)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(control, "handle.json"), data, 0600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if cleaned {
						return
					}
					cleanup, cancel := context.WithTimeout(context.Background(), 7*time.Second)
					defer cancel()
					if err := StopLinuxSupervisor(cleanup, handle, 3*time.Second); err != nil {
						t.Errorf("retain %s: scope fixture stop unconfirmed: %v", root, err)
						return
					}
					if err := CloseLinuxSupervisor(cleanup, handle); err != nil {
						t.Errorf("retain %s: scope fixture close unconfirmed: %v", root, err)
						return
					}
					if err := os.RemoveAll(root); err != nil {
						t.Error(err)
					}
				})
			}
			if createErr != nil {
				t.Fatal(createErr)
			}
			access, err := LinuxRuntimeAccess(ctx, handle)
			if err != nil || access.ScopeSocketPath != linuxScopeSocket || access.ScopeHelperPath != linuxEgressHelper {
				t.Fatalf("scope binding unavailable: socket=%q helper=%q %v", access.ScopeSocketPath, access.ScopeHelperPath, err)
			}
			if response, err := linuxScopeFixtureCall(filepath.Join(filepath.Dir(handle.Socket), "scope.sock"), linuxScopeRequest{Op: "create", Thread: "host-must-not-manage"}); err == nil || !strings.Contains(response.Error, "outside the permitted cgroup") {
				t.Fatalf("host peer must receive an explicit membership denial: %+v %v", response, err)
			}
			if _, err := StartLinuxSupervisor(ctx, handle, []string{executable, "-test.run=^TestLinuxAgentScopes$"}, map[string]string{"UNIMI_SCOPE_TEST_MODE": "runtime", "UNIMI_SCOPE_TEST_WORK": work, "UNIMI_SCOPE_TEST_EXE": executable}); err != nil {
				t.Fatal(err)
			}
			unitFile := filepath.Join(work, "oom-unit")
			linuxScopeFixtureWait(t, unitFile, handle)
			unit, err := os.ReadFile(unitFile)
			if err != nil || len(unit) != 32 || strings.ContainsAny(string(unit), "/\\.") {
				t.Fatalf("invalid OOM fixture unit: %q %v", unit, err)
			}
			group := filepath.Join(cfg.CgroupParent, "unimi-"+handle.ID, "agent-"+string(unit))
			for name, value := range map[string]string{"memory.max": "33554432", "memory.swap.max": "0"} {
				if err := os.WriteFile(filepath.Join(group, name), []byte(value), 0); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(work, "oom-go"), []byte("go"), 0600); err != nil {
				t.Fatal(err)
			}
			linuxScopeFixtureWait(t, filepath.Join(work, "passed"), handle)
			rootGroup := filepath.Join(cfg.CgroupParent, "unimi-"+handle.ID)
			data, err := os.ReadFile(filepath.Join(rootGroup, "cgroup.procs"))
			if err != nil || strings.TrimSpace(string(data)) != "" {
				t.Fatalf("sandbox aggregate cgroup must remain empty: %q %v", data, err)
			}
			observed, err := InspectLinuxSupervisor(ctx, handle)
			if err != nil || !observed.Alive || len(observed.Processes) < 2 {
				t.Fatalf("runtime did not survive scope stop/kill/OOM: %+v %v", observed, err)
			}
			if err := StopLinuxSupervisor(ctx, handle, 3*time.Second); err != nil {
				t.Fatal(err)
			}
			if err := CloseLinuxSupervisor(ctx, handle); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(rootGroup); !os.IsNotExist(err) {
				t.Fatalf("scope cgroup tree retained after close: %v", err)
			}
			if err := os.RemoveAll(root); err != nil {
				t.Fatal(err)
			}
			cleaned = true
			t.Log("host/SDK management denied; scope stop reaped setsid descendants; sibling/runtime survived; reopen, kill, clear and 32MiB scope OOM confirmed; aggregate tree removed")
		})
	}
}

func runLinuxScopeRuntimeFixture(t *testing.T) {
	work := os.Getenv("UNIMI_SCOPE_TEST_WORK")
	call := func(request linuxScopeRequest) linuxScopeResponse {
		t.Helper()
		response, err := linuxScopeFixtureCall(linuxScopeSocket, request)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	if response := call(linuxScopeRequest{Op: "clear", Thread: "A"}); response.Cleared {
		t.Fatal("unbound thread unexpectedly had a scope")
	}
	start := func(thread, unit, mode string) *exec.Cmd {
		t.Helper()
		command := exec.Command(linuxEgressHelper, "scope-exec", unit, "--", os.Getenv("UNIMI_SCOPE_TEST_EXE"), "-test.run=^TestLinuxAgentScopes$")
		command.Env = append(os.Environ(), "UNIMI_SCOPE_TEST_MODE="+mode, "UNIMI_SCOPE_TEST_THREAD="+thread, "UNIMI_SCOPE_TEST_UNIT="+unit)
		command.Stdout, command.Stderr = os.Stdout, os.Stderr
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		return command
	}
	a := call(linuxScopeRequest{Op: "create", Thread: "A"}).Unit
	b := call(linuxScopeRequest{Op: "create", Thread: "B"}).Unit
	aCommand, bCommand := start("A", a, "sdk"), start("B", b, "sdk")
	for _, name := range []string{"A", "A-child", "B", "B-child", "A-denied", "B-denied"} {
		linuxScopeFixtureWait(t, filepath.Join(work, name), role.Handle{})
	}
	if _, err := linuxScopeFixtureCall(linuxScopeSocket, linuxScopeRequest{Op: "create", Thread: "A"}); err == nil {
		t.Fatal("active thread acquired a second scope")
	}
	call(linuxScopeRequest{Op: "stop", Unit: a})
	call(linuxScopeRequest{Op: "stop", Unit: a})
	aCommand.Wait()
	before, err := os.ReadFile(filepath.Join(work, "B"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	after, err := os.ReadFile(filepath.Join(work, "B"))
	if err != nil || string(before) == string(after) {
		t.Fatal("sibling scope stopped with A")
	}
	newA := call(linuxScopeRequest{Op: "create", Thread: "A"}).Unit
	if newA == a {
		t.Fatal("scope reopen reused the old unit")
	}
	aCommand = start("A2", newA, "sdk")
	linuxScopeFixtureWait(t, filepath.Join(work, "A2-child"), role.Handle{})
	call(linuxScopeRequest{Op: "stop", Unit: a})
	if _, err := linuxScopeFixtureCall(linuxScopeSocket, linuxScopeRequest{Op: "clear", Thread: "A"}); err == nil {
		t.Fatal("clear removed a populated scope")
	}
	if response := call(linuxScopeRequest{Op: "kill", Thread: "A"}); !response.Killed {
		t.Fatal("kill did not report the populated scope")
	}
	aCommand.Wait()
	if response := call(linuxScopeRequest{Op: "kill", Thread: "A"}); response.Killed {
		t.Fatal("kill claimed to kill an already empty scope")
	}
	if !call(linuxScopeRequest{Op: "clear", Thread: "A"}).Cleared || call(linuxScopeRequest{Op: "clear", Thread: "A"}).Cleared {
		t.Fatal("clear did not remove exactly one registered scope")
	}
	if !call(linuxScopeRequest{Op: "kill", Thread: "B"}).Killed {
		t.Fatal("B kill did not affect its own scope")
	}
	bCommand.Wait()
	call(linuxScopeRequest{Op: "clear", Thread: "B"})
	unit := call(linuxScopeRequest{Op: "create", Thread: "OOM"}).Unit
	command := start("OOM", unit, "oom")
	linuxScopeFixtureWait(t, filepath.Join(work, "OOM-ready"), role.Handle{})
	if err := os.WriteFile(filepath.Join(work, "oom-unit"), []byte(unit), 0600); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err == nil {
		t.Fatal("bounded OOM worker unexpectedly succeeded")
	}
	if !call(linuxScopeRequest{Op: "oom", Thread: "OOM"}).OOMKilled {
		t.Fatal("scope memory.events did not report actual oom_kill")
	}
	call(linuxScopeRequest{Op: "stop", Unit: unit})
	call(linuxScopeRequest{Op: "clear", Thread: "OOM"})
	if err := os.WriteFile(filepath.Join(work, "passed"), []byte("scope-lifecycle-ok"), 0600); err != nil {
		t.Fatal(err)
	}
	for {
		time.Sleep(time.Second)
	}
}

func runLinuxScopeSDKFixture(t *testing.T) {
	work, name, unit := os.Getenv("UNIMI_SCOPE_TEST_WORK"), os.Getenv("UNIMI_SCOPE_TEST_THREAD"), os.Getenv("UNIMI_SCOPE_TEST_UNIT")
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil || !strings.Contains(string(data), "/agent-"+unit) {
		t.Fatalf("SDK launched outside its scope: %q %v", data, err)
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if err == nil && strings.Contains(target, "cgroup.procs") {
			t.Fatal("scope control descriptor leaked into SDK")
		}
	}
	if response, err := linuxScopeFixtureCall(linuxScopeSocket, linuxScopeRequest{Op: "kill", Thread: "B"}); err == nil || !strings.Contains(response.Error, "outside the permitted cgroup") {
		t.Fatalf("SDK must receive an explicit membership denial: %+v %v", response, err)
	}
	if os.Getenv("UNIMI_SCOPE_TEST_MODE") == "oom" {
		if err := os.WriteFile(filepath.Join(work, "OOM-ready"), []byte("ready"), 0600); err != nil {
			t.Fatal(err)
		}
		linuxScopeFixtureWait(t, filepath.Join(work, "oom-go"), role.Handle{})
		memory := make([]byte, 80<<20)
		for i := 0; i < len(memory); i += os.Getpagesize() {
			memory[i] = 1
		}
		runtime.KeepAlive(memory)
		t.Fatal("scope OOM limit did not stop 80 MiB allocation")
	}
	if os.Getenv("UNIMI_SCOPE_TEST_MODE") == "sdk" {
		command := exec.Command(os.Getenv("UNIMI_SCOPE_TEST_EXE"), "-test.run=^TestLinuxAgentScopes$")
		command.Env = append(os.Environ(), "UNIMI_SCOPE_TEST_MODE=background", "UNIMI_SCOPE_TEST_THREAD="+name+"-child")
		command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		command.Stdout, command.Stderr = os.Stdout, os.Stderr
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, name+"-denied"), []byte("scope-management-denied"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// A 的父子都忽略 TERM，强制覆盖 stop 的有界升级路径。
	if strings.HasPrefix(name, "A") {
		signal.Ignore(syscall.SIGTERM)
	}
	for {
		if err := os.WriteFile(filepath.Join(work, name), []byte(time.Now().UTC().Format(time.RFC3339Nano)), 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func linuxScopeFixtureCall(socket string, request linuxScopeRequest) (linuxScopeResponse, error) {
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return linuxScopeResponse{}, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return linuxScopeResponse{}, err
	}
	var response linuxScopeResponse
	if err := json.NewDecoder(conn).Decode(&response); err != nil {
		return response, err
	}
	if !response.OK {
		return response, fmt.Errorf("scope %s: %s", request.Op, response.Error)
	}
	return response, nil
}

func linuxScopeFixtureWait(t *testing.T, path string, handle role.Handle) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			var log []byte
			if handle.Socket != "" {
				log, _ = os.ReadFile(filepath.Join(filepath.Dir(handle.Socket), "worker.log"))
			}
			t.Fatalf("scope fixture did not produce %s: %s", path, log)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
