package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

func TestLinuxStopRequiresConfirmedEmptyCgroup(t *testing.T) {
	for _, scenario := range []string{"kill-failed", "observation-failed", "still-populated", "empty"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			if scenario == "kill-failed" {
				if err := os.Mkdir(filepath.Join(dir, "cgroup.kill"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "still-populated" || scenario == "empty" {
				value := "1"
				if scenario == "empty" {
					value = "0"
				}
				if err := os.WriteFile(filepath.Join(dir, "cgroup.events"), []byte("populated "+value+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			s := &linuxSupervisor{cgroup: dir}
			err := s.stop(0)
			if scenario == "empty" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var typed *errs.Error
			if !errors.As(err, &typed) || typed.Code != errs.UnknownOutcome {
				t.Fatalf("must not claim successful stop: %v", err)
			}
			if _, err := s.inspect(); err == nil && scenario != "still-populated" {
				t.Fatal("unobservable cgroup must not inspect successfully")
			}
		})
	}
}

func TestLinuxSupervisorRejectsControlViews(t *testing.T) {
	dir := t.TempDir()
	control := filepath.Join(dir, "control")
	for _, view := range []role.View{
		{ReadOnly: []string{dir}},
		{ReadWrite: []string{control}},
		{ReadOnly: []string{"/sys/fs/cgroup"}},
	} {
		if err := linuxControlViewCheck(view, control, "/sys/fs/cgroup/example"); err == nil {
			t.Fatalf("control path exposed: %+v", view)
		}
	}
	if err := linuxControlViewCheck(role.View{ReadOnly: []string{filepath.Join(dir, "worker")}}, control, "/sys/fs/cgroup/example"); err != nil {
		t.Fatal(err)
	}
	if err := (&linuxSupervisor{}).stop(-time.Second); err == nil {
		t.Fatal("negative confirmation timeout accepted")
	}
}
