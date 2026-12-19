package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

func TestRulesValidationAndPlanning(t *testing.T) {
	root := t.TempDir()
	ro, rw, hidden := filepath.Join(root, `read "quoted"`), filepath.Join(root, "work"), filepath.Join(root, `read "quoted"`, "secret")
	for _, path := range []string{ro, rw, hidden} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	spec := role.Spec{View: role.View{ReadOnly: []string{ro}, ReadWrite: []string{rw}, Hidden: []string{hidden}, Workdir: rw}, Network: role.NetSpec{Policy: "none"}}
	profile, err := SeatbeltProfile(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(profile, `(deny default)`) || !strings.Contains(profile, `\"quoted\"`) || strings.Contains(profile, `(allow network`) {
		t.Fatalf("unexpected profile: %s", profile)
	}
	plan, err := PlanBubblewrap(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(plan.Args, " "), "--unshare-net") || len(plan.Preconditions) == 0 {
		t.Fatalf("unsafe plan: %+v", plan)
	}
	if !strings.Contains(strings.Join(plan.Args, " "), "--dev /dev") || strings.Contains(strings.Join(plan.Args, " "), "--dev-bind") {
		t.Fatalf("private devices missing or host devices exposed: %v", plan.Args)
	}
	t.Run("private_device_conflict", func(t *testing.T) {
		for _, layer := range []string{"read_only", "read_write", "hidden"} {
			input := spec
			switch layer {
			case "read_only":
				input.View.ReadOnly = []string{"/dev"}
			case "read_write":
				input.View.ReadWrite = []string{rw, "/dev"}
			case "hidden":
				input.View.Hidden = []string{"/dev"}
			}
			_, err := PlanBubblewrap(input)
			var failure *errs.Error
			if !errors.As(err, &failure) || failure.Code != errs.InvalidInput || failure.Reason != "private_devices_conflict" {
				t.Fatalf("%s: private device layer can be overwritten: %v", layer, err)
			}
		}
	})
	t.Run("hidden_ancestor_of_mount", func(t *testing.T) {
		input := spec
		input.View.ReadOnly = []string{hidden}
		input.View.Hidden = []string{ro}
		_, err := PlanBubblewrap(input)
		var failure *errs.Error
		if !errors.As(err, &failure) || failure.Code != errs.InvalidInput || failure.Reason != "hidden_visible_overlap" {
			t.Fatalf("hidden ancestor exposed by mount: %v", err)
		}
	})
	for _, tc := range []struct {
		name   string
		modify func(*role.Spec)
		code   errs.Code
	}{
		{"proxy_pending", func(s *role.Spec) { s.Network.Policy = "public_no_lan"; s.Network.Proxy = "127.0.0.1:1234" }, errs.Precondition},
		{"limits_pending", func(s *role.Spec) { s.Limits.Processes = 10 }, errs.Precondition},
		{"negative_limits", func(s *role.Spec) { s.Limits.MemoryBytes = -1 }, errs.InvalidInput},
		{"overlap", func(s *role.Spec) { s.View.ReadWrite = []string{ro}; s.View.Workdir = ro }, errs.InvalidInput},
		{"hidden_writable_overlap", func(s *role.Spec) { s.View.Hidden = []string{rw} }, errs.InvalidInput},
		{"hidden_workdir", func(s *role.Spec) { s.View.Workdir = hidden }, errs.InvalidInput},
		{"missing_policy", func(s *role.Spec) { s.Network.Policy = "" }, errs.InvalidInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := spec
			tc.modify(&input)
			_, err := SeatbeltProfile(input)
			var failure *errs.Error
			if !errors.As(err, &failure) || failure.Code != tc.code {
				t.Fatalf("got %v; want %s", err, tc.code)
			}
		})
	}
}

func TestBackendGuardAndProbe(t *testing.T) {
	backend := &Backend{}
	status, err := backend.Probe(context.Background())
	if status.Ready {
		t.Fatal("incomplete backend reported ready")
	}
	if err != nil {
		t.Logf("dependency probe: %v", err)
	}
	caps := Implemented()
	if !caps.SeatbeltRules || !caps.BubblewrapPlan || caps.AgentExecution || caps.WholeTreeStop || caps.DurableSupervisor || caps.ResourceLimits || caps.ProxyOnlyNetwork {
		t.Fatalf("incorrect capabilities: %+v", caps)
	}
	_, err = backend.Start(context.Background(), role.Handle{}, []string{"/bin/true"}, nil)
	var failure *errs.Error
	if !errors.As(err, &failure) || failure.Code != errs.Precondition {
		t.Fatalf("unsafe start: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = ProbeHost(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled probe: %v", err)
	}
}
