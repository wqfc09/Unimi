package sandbox

import (
	"errors"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

func TestLinuxConfinementProcPlanning(t *testing.T) {
	for _, reserved := range []struct{ path, reason string }{
		{"/proc", "private_proc_conflict"},
		{linuxScratchRoot, "private_scratch_conflict"},
	} {
		for _, view := range []role.View{
			{ReadOnly: []string{reserved.path}},
			{ReadOnly: []string{reserved.path + "/child"}},
			{ReadWrite: []string{reserved.path}},
			{Hidden: []string{reserved.path}},
		} {
			_, err := planBubblewrap(role.Spec{Network: role.NetSpec{Policy: "none"}}, view)
			var failure *errs.Error
			if !errors.As(err, &failure) || failure.Reason != reserved.reason {
				t.Fatalf("explicit view can override private path: %+v %v", view, err)
			}
		}
	}
}
