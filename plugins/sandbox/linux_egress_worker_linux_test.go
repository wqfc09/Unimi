package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

func TestLinuxEgressStartFailureCleansProxy(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "unimi-egress-start-failure-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	control, work, cgroup := filepath.Join(root, "control"), filepath.Join(root, "work"), filepath.Join(root, "fake-cgroup")
	for _, path := range []string{control, work, cgroup} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cgroup, "cgroup.procs"), nil, 0600); err != nil {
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
	runtime, err := newLinuxRuntimeChannel(control)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.close()
	s := &linuxSupervisor{runtime: runtime, cgroup: cgroup, setup: linuxSupervisorSetup{Config: LinuxSupervisorConfig{HelperPath: filepath.Join(root, "missing-helper"), BubblewrapPath: filepath.Join(root, "unused-bwrap")}, Handle: role.Handle{Socket: filepath.Join(control, "control.sock")}, Spec: role.Spec{View: role.View{ReadOnly: []string{executable}, ReadWrite: []string{work}, Workdir: work}, Network: role.NetSpec{Policy: "public_no_lan"}}}}
	if _, err := s.start([]string{executable}, nil); err == nil {
		t.Fatal("missing helper unexpectedly started")
	}
	if s.egress == nil {
		t.Fatal("fixture did not reach proxy startup")
	}
	if _, err := s.egress.mounts("unused"); err == nil {
		t.Fatal("failed startup left a live proxy")
	}
	if _, err := os.Stat(filepath.Join(control, "egress.sock")); !os.IsNotExist(err) {
		t.Fatalf("failed startup retained socket: %v", err)
	}
	if s.started {
		t.Fatal("failure before process creation marked worker started")
	}
}
