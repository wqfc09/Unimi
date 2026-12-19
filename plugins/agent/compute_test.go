package agent

import (
	"context"
	"testing"

	"github.com/wqfc09/unimi/core/contract/slots"
)

func TestAgentComputeSelectionMayChooseAuthorizedCandidateWithoutRequest(t *testing.T) {
	record := slots.SelectionRecord{
		Slot:         "compute",
		Mode:         slots.ModeAgent,
		SelectedNode: "node_a",
		Rule:         "test_authorized_candidates",
		Cost:         "local",
		Candidates: []slots.Candidate{{
			Node: "node_a", Capability: true, Authorized: true, Healthy: true, Credentials: true, Replica: true, Reason: "selected",
		}},
	}
	input := ComputeSelectionInput{Mode: slots.ModeAgent, InstanceNode: "node_a", StorageNode: "node_a", CandidateNodes: []string{"node_a"}, AuthorizedNodes: []string{"node_a"}, RuntimeReady: true, SandboxReady: true}
	if err := validateComputeSelection(input, ComputeSelectionResult{Node: "node_a", Record: record}); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Module{config: Config{ComputeSelector: func(context.Context, ComputeSelectionInput) (ComputeSelectionResult, error) {
		return ComputeSelectionResult{Node: "node_a", Record: record}, nil
	}}}).selectCompute(context.Background(), input); err != nil {
		t.Fatal(err)
	}
}

func TestComputeSelectorCannotInventCandidates(t *testing.T) {
	record := slots.SelectionRecord{Slot: "compute", Mode: slots.ModeAgent, SelectedNode: "node_forged", Rule: "forged", Cost: "local", Candidates: []slots.Candidate{{Node: "node_forged", Capability: true, Authorized: true, Healthy: true, Credentials: true, Replica: true}}}
	input := ComputeSelectionInput{Mode: slots.ModeAgent, RequestedNode: "", InstanceNode: "node_forged", StorageNode: "node_forged", RuntimeReady: true, SandboxReady: true}
	if err := validateComputeSelection(input, ComputeSelectionResult{Node: "node_forged", Record: record}); err == nil || reason(err) != "capability_unavailable" {
		t.Fatalf("空候选集仍接受 selector 结果: %v", err)
	}
}

func TestComputeSelectorCannotOverrideCoreChecks(t *testing.T) {
	input := ComputeSelectionInput{Mode: slots.ModeAgent, InstanceNode: "node_a", StorageNode: "node_a", CandidateNodes: []string{"node_a"}, AuthorizedNodes: []string{"node_a"}, RuntimeReady: true, SandboxReady: true}
	record := slots.SelectionRecord{Slot: "compute", Mode: slots.ModeAgent, SelectedNode: "node_a", Rule: "forged", Cost: "local", Candidates: []slots.Candidate{{Node: "node_a", Capability: true, Authorized: true, Healthy: false, Credentials: true, Replica: true}}}
	if err := validateComputeSelection(input, ComputeSelectionResult{Node: "node_a", Record: record}); reason(err) != "compute_selection_unverified" {
		t.Fatalf("selector 覆盖 Core 健康检查: %v", err)
	}
}
