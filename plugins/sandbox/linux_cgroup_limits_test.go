package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

func TestLinuxCgroupLimitConfiguration(t *testing.T) {
	t.Run("zero-does-not-require-controllers", func(t *testing.T) {
		dir := t.TempDir()
		if err := configureLinuxCgroupLimits(dir, role.Limits{}); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("zero limits created controller files: %v %v", entries, err)
		}
	})
	t.Run("write-both-child-limits", func(t *testing.T) {
		dir := t.TempDir()
		for _, name := range []string{"memory.max", "pids.max"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("max\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := configureLinuxCgroupLimits(dir, role.Limits{MemoryBytes: 64 << 20, Processes: 64}); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{"memory.max": "67108864", "pids.max": "64"} {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil || string(data) != want {
				t.Fatalf("%s: got %q, want %q, err %v", name, data, want, err)
			}
		}
	})
	t.Run("missing-controller-is-precondition", func(t *testing.T) {
		dir := t.TempDir()
		for _, limits := range []role.Limits{{MemoryBytes: 64 << 20}, {Processes: 64}} {
			err := configureLinuxCgroupLimits(dir, limits)
			var typed *errs.Error
			if !errors.As(err, &typed) || typed.Code != errs.Precondition {
				t.Fatalf("missing controller must fail explicitly: %v", err)
			}
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("configuration created absent controller files: %v %v", entries, err)
		}
	})
}

func TestLinuxSupervisorLimitInput(t *testing.T) {
	dir := t.TempDir()
	base := role.Spec{View: role.View{ReadWrite: []string{dir}, Workdir: dir}, Network: role.NetSpec{Policy: "none"}}
	for _, limits := range []role.Limits{{MemoryBytes: -1}, {Processes: -1}, {CPUSeconds: -1}} {
		spec := base
		spec.Limits = limits
		err := validateLinuxSupervisorSpec(spec)
		var typed *errs.Error
		if !errors.As(err, &typed) || typed.Code != errs.InvalidInput {
			t.Fatalf("negative limits must be invalid_input: %+v %v", limits, err)
		}
	}
	base.Limits.CPUSeconds = 1
	err := validateLinuxSupervisorSpec(base)
	var typed *errs.Error
	if !errors.As(err, &typed) || typed.Code != errs.Precondition {
		t.Fatalf("CPU cumulative time must remain unsupported: %v", err)
	}
	base.Limits = role.Limits{MemoryBytes: 64 << 20, Processes: 32}
	if err := validateLinuxSupervisorSpec(base); err != nil {
		t.Fatalf("supported limits must reach the supervised cgroup path: %v", err)
	}
}
