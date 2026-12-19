package coordinator

import (
	"context"
	"errors"
	"testing"

	"github.com/wqfc09/unimi/core/contract/roles/replica"
)

func TestPlanRequiresCoordinatorAndBindsChildToBaseline(t *testing.T) {
	plan, claim, err := NewPlan(ClaimInput{Workspace: "ws", Coordinator: "agt", Mode: ModeCoordinator, Baseline: "snap"})
	if err != nil {
		t.Fatal(err)
	}
	child, err := plan.AddChild(context.Background(), claim.ID, ChildInput{Instance: "inst", Thread: "thr", Owner: "owner", Replica: "rep", Baseline: "snap"})
	if err != nil || child.State != StateActive {
		t.Fatalf("child=%+v err=%v", child, err)
	}
	if _, err := plan.AddChild(context.Background(), claim.ID, ChildInput{Instance: "inst2", Thread: "thr2", Owner: "owner2", Replica: "rep2", Baseline: "other"}); !errors.Is(err, ErrBaselineMismatch) {
		t.Fatalf("err=%v", err)
	}
}

func TestPlanRejectsSecondOwnerAndMakesReceiveIdempotent(t *testing.T) {
	plan, claim, err := NewPlan(ClaimInput{Workspace: "ws", Coordinator: "agt", Mode: ModeCoordinator, Baseline: "snap"})
	if err != nil {
		t.Fatal(err)
	}
	child, err := plan.AddChild(context.Background(), claim.ID, ChildInput{Instance: "inst", Thread: "thr", Owner: "owner", Replica: "rep", Baseline: "snap"})
	if err != nil {
		t.Fatal(err)
	}
	in := ChangeSetEnvelope{Submission: "sub", ChildID: child.ID, Instance: "inst", Replica: "rep", Owner: "owner", Baseline: "snap", ChangeSet: replica.ChangeSet{BaselineRef: "snap", Changed: []replica.Change{{Path: "src/main.go"}}}}
	first, err := plan.Receive(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	second, err := plan.Receive(context.Background(), in)
	if err != nil || second != first {
		t.Fatalf("first=%+v second=%+v err=%v", first, second, err)
	}
	if err := plan.Release(context.Background(), child.ID, "owner"); err != nil {
		t.Fatal(err)
	}
	in.Submission = "sub-2"
	if _, err := plan.Receive(context.Background(), in); !errors.Is(err, ErrAlreadySubmitted) {
		t.Fatalf("err=%v", err)
	}
	items, err := plan.Collect(context.Background(), claim.ID)
	if err != nil || len(items) != 1 || items[0].Submission != "sub" {
		t.Fatalf("items=%+v err=%v", items, err)
	}
}

func TestPlanRejectsHostPathsInChangeSet(t *testing.T) {
	plan, claim, err := NewPlan(ClaimInput{Workspace: "ws", Coordinator: "agt", Mode: ModeCoordinator, Baseline: "snap"})
	if err != nil {
		t.Fatal(err)
	}
	child, err := plan.AddChild(context.Background(), claim.ID, ChildInput{Instance: "inst", Thread: "thr", Owner: "owner", Replica: "rep", Baseline: "snap"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = plan.Receive(context.Background(), ChangeSetEnvelope{Submission: "sub", ChildID: child.ID, Instance: "inst", Replica: "rep", Owner: "owner", Baseline: "snap", ChangeSet: replica.ChangeSet{BaselineRef: "snap", Changed: []replica.Change{{Path: "/tmp/escape"}}}})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err=%v", err)
	}
	_, err = plan.Receive(context.Background(), ChangeSetEnvelope{Submission: "sub-2", ChildID: child.ID, Instance: "inst", Replica: "rep", Owner: "owner", Baseline: "snap", ChangeSet: replica.ChangeSet{BaselineRef: "snap", Changed: []replica.Change{{Path: "src/../escape"}}}})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("traversal err=%v", err)
	}
}

func TestPlanCollectsIndependentReplicasFromMultipleChildren(t *testing.T) {
	plan, claim, err := NewPlan(ClaimInput{Workspace: "ws", Coordinator: "agt", Mode: ModeCoordinator, Baseline: "snap"})
	if err != nil {
		t.Fatal(err)
	}
	// Two child Instances receive separate Replicas from one immutable
	// Snapshot. Their submissions are accepted independently; the coordinator
	// is the only place that can later decide how to merge them.
	childA, err := plan.AddChild(context.Background(), claim.ID, ChildInput{Instance: "inst-a", Thread: "thr-a", Owner: "owner-a", Replica: "rep-a", Baseline: "snap"})
	if err != nil {
		t.Fatal(err)
	}
	childB, err := plan.AddChild(context.Background(), claim.ID, ChildInput{Instance: "inst-b", Thread: "thr-b", Owner: "owner-b", Replica: "rep-b", Baseline: "snap"})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		child coordinatorChildFixture
		path  string
	}{{coordinatorChildFixture{childA, "owner-a"}, "a.txt"}, {coordinatorChildFixture{childB, "owner-b"}, "b.txt"}} {
		_, err := plan.Receive(context.Background(), ChangeSetEnvelope{
			Submission: "sub-" + item.child.binding.Instance,
			ChildID:    item.child.binding.ID, Instance: item.child.binding.Instance,
			Replica: item.child.binding.Replica, Owner: item.child.owner, Baseline: "snap",
			ChangeSet: replica.ChangeSet{BaselineRef: "snap", Changed: []replica.Change{{Path: item.path}}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	items, err := plan.Collect(context.Background(), claim.ID)
	if err != nil || len(items) != 2 {
		t.Fatalf("items=%+v err=%v", items, err)
	}
	if items[0].ChildID != childA.ID || items[1].ChildID != childB.ID {
		t.Fatalf("child order is not deterministic: %+v", items)
	}
	if items[0].ChangeSet.Changed[0].Path != "a.txt" || items[1].ChangeSet.Changed[0].Path != "b.txt" {
		t.Fatalf("changesets were not kept with their child Replica: %+v", items)
	}
}

type coordinatorChildFixture struct {
	binding ChildBinding
	owner   string
}
