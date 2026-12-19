// Package slots 定义线程的 Instance、Compute 与 Storage 槽位绑定合同。
package slots

// ComputeMode 是算力槽位的选择入口。
type ComputeMode string

const (
	ModeAuto     ComputeMode = "auto"
	ModeExplicit ComputeMode = "explicit"
	ModeAgent    ComputeMode = "agent"
)

// Valid reports whether the mode is part of the frozen contract.
func (m ComputeMode) Valid() bool {
	switch m {
	case ModeAuto, ModeExplicit, ModeAgent:
		return true
	default:
		return false
	}
}

// Candidate records the boundary checks made before a Compute is selected.
// A failed check is retained so the selection is explainable and retryable.
type Candidate struct {
	Node        string `json:"node"`
	Capability  bool   `json:"capability"`
	Authorized  bool   `json:"authorized"`
	Healthy     bool   `json:"healthy"`
	Credentials bool   `json:"credentials"`
	Replica     bool   `json:"replica"`
	Reason      string `json:"reason,omitempty"`
}

// SelectionRecord is the durable explanation for one slot selection.
type SelectionRecord struct {
	Slot          string      `json:"slot"`
	Mode          ComputeMode `json:"mode"`
	RequestedNode string      `json:"requested_node,omitempty"`
	Candidates    []Candidate `json:"candidates"`
	SelectedNode  string      `json:"selected_node,omitempty"`
	Rule          string      `json:"rule,omitempty"`
	Cost          string      `json:"cost,omitempty"`
}

// Binding keeps the three independently placeable thread slots explicit.
// Node is intentionally absent: a Node can provide more than one slot.
type Binding struct {
	Instance    string            `json:"instance"`
	Compute     string            `json:"compute,omitempty"`
	Storage     string            `json:"storage,omitempty"`
	ComputeMode ComputeMode       `json:"compute_mode"`
	Selection   []SelectionRecord `json:"selection,omitempty"`
}
