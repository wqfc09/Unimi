package echo_test

import (
	"context"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/plugins/testing-echo"
)

func TestReconcileRetainsUnknownWithoutEvidence(t *testing.T) {
	m := &echo.Module{}
	if _, err := m.Reconcile(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	open := []host.WorkRecord{{ID: "w_test", State: "unknown"}}
	observations, err := m.Reconcile(context.Background(), open)
	if err != nil || len(observations) != 1 || observations[0].State != host.ObservationUnknown || observations[0].Err.Code != errs.UnknownOutcome {
		t.Fatalf("reconcile: %+v %v", observations, err)
	}

	if open[0].State != "unknown" {
		t.Fatalf("reconcile invented a result: %+v", open[0])
	}
}
