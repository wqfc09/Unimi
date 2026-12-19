//go:build sandboxintegration

package sandbox

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	"golang.org/x/sys/unix"
)

// TestConfiguredLinuxBackendLifecycle 通过公开角色验证显式配置、重附着与模块关闭语义。
func TestConfiguredLinuxBackendLifecycle(t *testing.T) {
	if os.Getenv("UNIMI_SUPERVISOR_TEST_MODE") != "" {
		runLinuxSupervisorTestWorker()
		return
	}
	for _, name := range []string{"UNIMI_BWRAP_PATH", "UNIMI_SUPERVISOR_PATH", "UNIMI_CGROUP_PARENT"} {
		if !filepath.IsAbs(os.Getenv(name)) {
			t.Fatalf("%s must be an explicit absolute fixture path", name)
		}
	}
	root, err := os.MkdirTemp("", "ub-")
	if err != nil {
		t.Fatal(err)
	}
	control, work := filepath.Join(root, "control"), filepath.Join(root, "work")
	for _, path := range []string{control, work} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	removeRoot := false
	t.Cleanup(func() {
		if removeRoot {
			if err := os.RemoveAll(root); err != nil {
				t.Error(err)
			}
		} else {
			t.Log("retained fixture for reconciliation:", root)
		}
	})
	cfg := LinuxSupervisorConfig{HelperPath: os.Getenv("UNIMI_SUPERVISOR_PATH"), BubblewrapPath: os.Getenv("UNIMI_BWRAP_PATH"), CgroupParent: os.Getenv("UNIMI_CGROUP_PARENT"), RuntimeParent: control}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	beforeControl, err := os.ReadDir(control)
	if err != nil {
		t.Fatal(err)
	}
	beforeCgroup, err := os.ReadDir(cfg.CgroupParent)
	if err != nil {
		t.Fatal(err)
	}
	beforeNNP, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	beforeSeccomp, err := unix.PrctlRetInt(unix.PR_GET_SECCOMP, 0, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	m := NewLinuxModule(cfg)
	host := &sandboxRoleHost{}
	if err := m.Provision(ctx, host); err != nil {
		t.Fatal(err)
	}
	var backend role.Backend = host.backend
	if status, err := backend.Probe(ctx); err != nil || !status.Ready {
		t.Fatalf("configured backend not ready: %+v %v", status, err)
	}
	if caps := m.Capabilities(); len(caps) != 1 || !caps[0].Ready {
		t.Fatalf("registered module capability: %+v", caps)
	}
	afterControl, err := os.ReadDir(control)
	if err != nil {
		t.Fatal(err)
	}
	afterCgroup, err := os.ReadDir(cfg.CgroupParent)
	if err != nil {
		t.Fatal(err)
	}
	afterNNP, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	afterSeccomp, err := unix.PrctlRetInt(unix.PR_GET_SECCOMP, 0, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(beforeControl, afterControl) || !reflect.DeepEqual(beforeCgroup, afterCgroup) || beforeNNP != afterNNP || beforeSeccomp != afterSeccomp {
		t.Fatal("Probe/Provision changed runtime directory, cgroup entries or calling process restrictions")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		t.Fatal(err)
	}
	h, createErr := backend.Create(ctx, role.Spec{View: role.View{ReadOnly: []string{executable}, ReadWrite: []string{work}, Workdir: work}, Network: role.NetSpec{Policy: "none"}, Limits: role.Limits{MemoryBytes: 256 << 20, Processes: 128}})
	if h.ID != "" {
		data, err := json.Marshal(h)
		if err == nil {
			err = os.WriteFile(filepath.Join(control, "handle.json"), data, 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if removeRoot {
				return
			}
			cleanup, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			if err := backend.Stop(cleanup, h, time.Second); err != nil {
				t.Error("cleanup stop:", err)
				return
			}
			if err := NewLinuxBackend(cfg).CloseHandle(cleanup, h); err != nil {
				t.Error("cleanup close:", err)
				return
			}
			removeRoot = true
		})
	}
	if createErr != nil {
		t.Fatal(createErr)
	}
	if _, err := backend.Start(ctx, h, []string{executable, "-test.run=^TestConfiguredLinuxBackendLifecycle$"}, map[string]string{"UNIMI_SUPERVISOR_TEST_MODE": "worker", "UNIMI_SUPERVISOR_TEST_EXE": executable, "UNIMI_SUPERVISOR_TEST_WORK": work}); err != nil {
		t.Fatal(err)
	}
	waitLinuxTestFile(t, filepath.Join(work, "heartbeat"))
	if err := NewLinuxBackend(cfg).CloseHandle(ctx, h); err == nil {
		t.Fatal("CloseHandle removed populated sandbox")
	}
	if err := m.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if caps := m.Capabilities(); len(caps) != 1 || caps[0].Ready {
		t.Fatalf("closed module reports ready: %+v", caps)
	}
	backend = NewLinuxBackend(cfg)
	if observed, err := backend.Inspect(ctx, h); err != nil || !observed.Alive || len(observed.Processes) < 2 {
		t.Fatalf("module Close stopped supervisor or handle failed reattachment: %+v %v", observed, err)
	}
	if err := backend.Stop(ctx, h, time.Second); err != nil {
		t.Fatal(err)
	}
	if observed, err := backend.Inspect(ctx, h); err != nil || observed.Alive || len(observed.Processes) != 0 {
		t.Fatalf("Stop did not confirm empty tree: %+v %v", observed, err)
	}
	if _, err := backend.Start(ctx, h, []string{executable}, nil); err == nil {
		t.Fatal("stopped sandbox accepted Start")
	}
	if err := NewLinuxBackend(cfg).CloseHandle(ctx, h); err != nil {
		t.Fatal(err)
	}
	removeRoot = true
	if _, err := os.Stat(filepath.Join(cfg.CgroupParent, "unimi-"+h.ID)); !os.IsNotExist(err) {
		t.Fatalf("CloseHandle did not remove empty cgroup: %v", err)
	}
	t.Log("public Backend + module: readonly Probe, Create/Start, populated Close refusal, module-close survival, reattach, whole-tree Stop and trusted CloseHandle passed")
}
