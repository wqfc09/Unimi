package slots

import "testing"

func TestComputeModeAndSelectionRecord(t *testing.T) {
	for _, mode := range []ComputeMode{ModeAuto, ModeExplicit, ModeAgent} {
		if !mode.Valid() {
			t.Fatalf("mode %q should be valid", mode)
		}
	}
	if ComputeMode("node").Valid() {
		t.Fatal("Node must not be a Compute mode")
	}
	record := SelectionRecord{Slot: "compute", Mode: ModeAuto, Candidates: []Candidate{{Node: "n1", Capability: true, Authorized: true, Healthy: true, Credentials: true, Replica: true}}, SelectedNode: "n1", Rule: "legacy_local_only"}
	if record.Slot != "compute" || record.SelectedNode != "n1" || len(record.Candidates) != 1 {
		t.Fatalf("unexpected selection record: %+v", record)
	}
}
