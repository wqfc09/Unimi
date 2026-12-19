//go:build sandboxintegration

package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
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

	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

func TestLinuxRuntimeChannel(t *testing.T) {
	if os.Getenv("UNIMI_RUNTIME_CHANNEL_TEST") == "worker" {
		runLinuxRuntimeTestWorker()
		return
	}
	for _, name := range []string{"UNIMI_BWRAP_PATH", "UNIMI_SUPERVISOR_PATH", "UNIMI_CGROUP_PARENT"} {
		if !filepath.IsAbs(os.Getenv(name)) {
			t.Fatalf("%s must be an absolute path of this run's fixture", name)
		}
	}
	root, err := os.MkdirTemp("", "unimi-runtime-integration-")
	if err != nil {
		t.Fatal(err)
	}
	cleaned := false
	t.Cleanup(func() {
		if cleaned {
			if err := os.RemoveAll(root); err != nil {
				t.Error(err)
			}
		} else {
			t.Logf("retained runtime fixture for reconciliation: %s", root)
		}
	})
	work, control := filepath.Join(root, "work"), filepath.Join(root, "control")
	for _, path := range []string{work, control} {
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
	cfg := LinuxSupervisorConfig{HelperPath: os.Getenv("UNIMI_SUPERVISOR_PATH"), BubblewrapPath: os.Getenv("UNIMI_BWRAP_PATH"), CgroupParent: os.Getenv("UNIMI_CGROUP_PARENT"), RuntimeParent: control}
	spec := role.Spec{View: role.View{ReadOnly: []string{executable}, ReadWrite: []string{work}, Workdir: work}, Network: role.NetSpec{Policy: "none"}}
	h, err := CreateLinuxSupervisor(ctx, cfg, spec)
	if h.ID != "" {
		data, marshalErr := json.Marshal(h)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if writeErr := os.WriteFile(filepath.Join(control, "handle.json"), data, 0600); writeErr != nil {
			t.Fatal(writeErr)
		}
		defer func() {
			if cleaned {
				return
			}
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := StopLinuxSupervisor(cleanup, h, 2*time.Second); err != nil {
				t.Errorf("runtime test cleanup stop unconfirmed: %v", err)
				return
			}
			if err := CloseLinuxSupervisor(cleanup, h); err != nil {
				t.Errorf("runtime test cleanup close unconfirmed: %v", err)
				return
			}
			cleaned = true
		}()
	}
	if err != nil {
		t.Fatal(err)
	}
	access, err := LinuxRuntimeAccess(ctx, h)
	if err != nil || access.State.WorkerReady || len(access.Token) != 64 {
		t.Fatal("new supervisor did not provide an unpaired in-memory runtime endpoint")
	}
	wrongHandle := h
	wrongHandle.ID = strings.Repeat("0", 32)
	if rejected, err := LinuxRuntimeAccess(ctx, wrongHandle); err == nil || rejected.Token != "" {
		t.Fatal("invalid Handle received runtime credentials")
	}
	argv := []string{executable, "-test.run=^TestLinuxRuntimeChannel$"}
	if _, err := StartLinuxSupervisor(ctx, h, argv, map[string]string{linuxRuntimeTokenEnv: "caller-cannot-overwrite"}); err == nil {
		t.Fatal("caller replaced the reserved runtime credential")
	}
	_, err = StartLinuxSupervisor(ctx, h, argv, map[string]string{"UNIMI_RUNTIME_CHANNEL_TEST": "worker", "UNIMI_RUNTIME_TEST_WORK": work, "UNIMI_RUNTIME_TEST_CONTROL": h.Socket, "UNIMI_RUNTIME_TEST_CORE": access.CoreSocket})
	if err != nil {
		t.Fatal(err)
	}
	var workerPID int
	for expected := 1; expected <= 2; expected++ {
		deadline := time.Now().Add(4 * time.Second)
		for {
			current, err := LinuxRuntimeAccess(ctx, h)
			if err != nil {
				t.Fatal(err)
			}
			if current.Token != access.Token || current.CoreSocket != access.CoreSocket {
				t.Fatal("runtime identity changed across Core attachment")
			}
			if current.State.WorkerReady {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("sandbox worker did not authenticate/reconnect")
			}
			time.Sleep(10 * time.Millisecond)
		}
		core, err := (&net.Dialer{}).DialContext(ctx, "unix", access.CoreSocket)
		if err != nil {
			t.Fatal(err)
		}
		_ = core.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.WriteString(core, "{\"op\":\"increment\"}\n"); err != nil {
			_ = core.Close()
			t.Fatal(err)
		}
		var response struct {
			Counter int `json:"counter"`
			PID     int `json:"pid"`
		}
		err = json.NewDecoder(core).Decode(&response)
		_ = core.Close()
		if err != nil || response.Counter != expected || expected == 2 && response.PID != workerPID {
			t.Fatalf("worker state changed across Core reconnect: counter=%d pid=%d err=%v", response.Counter, response.PID, err)
		}
		workerPID = response.PID
		observed, err := InspectLinuxSupervisor(ctx, h)
		if err != nil || !observed.Alive {
			t.Fatal("worker process did not survive Core transport disconnect")
		}
	}
	launches, err := os.ReadFile(filepath.Join(work, "executions"))
	if err != nil || len(strings.Fields(string(launches))) != 1 {
		t.Fatal("runtime worker executed more than once")
	}
	if err := filepath.WalkDir(filepath.Dir(h.Socket), func(path string, entry os.DirEntry, walkErr error) error {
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
		if bytes.Contains(data, []byte(access.Token)) {
			return fmt.Errorf("runtime credential persisted in ordinary test file %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := StopLinuxSupervisor(ctx, h, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	observed, err := InspectLinuxSupervisor(ctx, h)
	if err != nil || observed.Alive || len(observed.Processes) != 0 {
		t.Fatal("runtime Stop did not confirm an empty process tree")
	}
	if rejected, err := LinuxRuntimeAccess(ctx, h); err == nil || rejected.Token != "" {
		t.Fatal("stopped runtime returned usable access")
	}
	if err := CloseLinuxSupervisor(ctx, h); err != nil {
		t.Fatal(err)
	}
	cleaned = true
	for _, path := range []string{h.Socket, access.CoreSocket, filepath.Join(filepath.Dir(h.Socket), "runtime-worker.sock"), filepath.Join(cfg.CgroupParent, "unimi-"+h.ID)} {
		deadline := time.Now().Add(time.Second)
		for {
			if _, err := os.Stat(path); os.IsNotExist(err) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("runtime socket or cgroup was not cleaned: %s", path)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	t.Log("read-only mounted worker socket, hidden private sockets, in-memory credentials, one worker execution, state across Core reconnect, Stop/Close cleanup: passed")
}

func runLinuxRuntimeTestWorker() {
	fail := func() { fmt.Fprintln(os.Stderr, "runtime test worker assertion failed"); os.Exit(2) }
	socket, token := os.Getenv(linuxRuntimeSocketEnv), os.Getenv(linuxRuntimeTokenEnv)
	_ = os.Unsetenv(linuxRuntimeTokenEnv)
	if socket != linuxRuntimeSocket || len(token) != 64 {
		fail()
	}
	for _, path := range []string{os.Getenv("UNIMI_RUNTIME_TEST_CONTROL"), os.Getenv("UNIMI_RUNTIME_TEST_CORE")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) && !os.IsPermission(err) {
			fail()
		}
	}
	if err := os.Remove(socket); !errors.Is(err, syscall.EROFS) && !errors.Is(err, syscall.EBUSY) && !os.IsPermission(err) {
		fail()
	}
	file, err := os.OpenFile(filepath.Join(os.Getenv("UNIMI_RUNTIME_TEST_WORK"), "executions"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		fail()
	}
	_, err = fmt.Fprintln(file, os.Getpid())
	_ = file.Close()
	if err != nil {
		fail()
	}
	counter := 0
	for {
		conn, err := net.DialTimeout("unix", socket, time.Second)
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		err = json.NewEncoder(conn).Encode(map[string]string{"token": token})
		reader := bufio.NewReader(conn)
		line, readErr := reader.ReadString('\n')
		if err != nil || readErr != nil || line != "{\"ok\":true}\n" {
			_ = conn.Close()
			time.Sleep(10 * time.Millisecond)
			continue
		}
		_ = conn.SetDeadline(time.Time{})
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				break
			}
			if line != "{\"op\":\"increment\"}\n" {
				fail()
			}
			counter++
			if err := json.NewEncoder(conn).Encode(map[string]int{"counter": counter, "pid": os.Getpid()}); err != nil {
				fail()
			}
		}
		_ = conn.Close()
	}
}
