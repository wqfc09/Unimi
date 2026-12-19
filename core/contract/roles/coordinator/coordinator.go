// Package coordinator 定义由协调者统筹并行 Replica 的最小合同。
// 它只管理绑定、改动集接收和状态边界，不执行 git merge/commit，也不拥有 Workspace 权威。
package coordinator

import (
	"context"
	"errors"
	"path"
	"sort"
	"strings"
	"sync"

	"github.com/wqfc09/unimi/core/contract/roles/replica"
)

const (
	Role    = "workspace.coordinator"
	Version = "1"

	ModeExclusive   = "exclusive"
	ModeCoordinator = "coordinator"

	StateActive    = "active"
	StateSubmitted = "submitted"
	StateReleased  = "released"
)

var (
	ErrInvalid          = errors.New("coordinator input is invalid")
	ErrBusy             = errors.New("workspace is already claimed")
	ErrNotCoordinator   = errors.New("claim is not in coordinator mode")
	ErrUnknownChild     = errors.New("coordinator child is unknown")
	ErrOwnerMismatch    = errors.New("coordinator child owner mismatch")
	ErrBaselineMismatch = errors.New("coordinator baseline mismatch")
	ErrAlreadySubmitted = errors.New("coordinator child already submitted a changeset")
	ErrIncomplete       = errors.New("coordinator still has active children")
)

// ClaimInput freezes the workspace and Snapshot used by one coordinator run.
type ClaimInput struct {
	Workspace   string
	Coordinator string
	Mode        string
	Baseline    string
}

// Claim is an opaque coordinator ownership record. The coordinator owns the
// plan; it does not become Workspace authority.
type Claim struct {
	ID          string
	Workspace   string
	Coordinator string
	Mode        string
	Baseline    string
}

// ChildInput binds one Agent Instance to one independently materialized Replica.
type ChildInput struct {
	Instance string
	Thread   string
	Owner    string
	Replica  string
	Baseline string
}

// ChildBinding is the only binding a child needs. It deliberately has no host
// path, provider credential, git branch, or commit operation.
type ChildBinding struct {
	ID        string
	Instance  string
	Thread    string
	Owner     string
	Workspace string
	Replica   string
	Baseline  string
	State     string
}

// ChangeSetEnvelope carries an opaque child result to its coordinator. The
// provider's neutral ChangeSet remains the payload; merge and candidate
// creation stay above this contract.
type ChangeSetEnvelope struct {
	Submission string
	ChildID    string
	Instance   string
	Replica    string
	Owner      string
	Baseline   string
	ChangeSet  replica.ChangeSet
}

// Receipt reports acceptance without claiming that a Workspace merge happened.
type Receipt struct {
	Submission string
	ChildID    string
	Replica    string
	State      string
}

// Coordinator is the narrow orchestration boundary used by trusted Core code.
// Implementations must persist these facts before external side effects.
type Coordinator interface {
	Claim(context.Context, ClaimInput) (Claim, error)
	AddChild(context.Context, string, ChildInput) (ChildBinding, error)
	Receive(context.Context, ChangeSetEnvelope) (Receipt, error)
	Collect(context.Context, string) ([]ChangeSetEnvelope, error)
	Release(context.Context, string, string) error
}

// Plan is a small in-process implementation for the local Prepare path. It
// proves ownership and idempotency semantics without pretending to implement
// cross-node storage or merge. A durable Core adapter can use the same rules.
type Plan struct {
	mu        sync.Mutex
	claim     Claim
	children  map[string]ChildBinding
	submitted map[string]Receipt
	envelopes map[string]ChangeSetEnvelope
}

// NewPlan creates a coordinator claim. A non-coordinator mode is rejected so a
// normal exclusive Workspace cannot accidentally fan out child Agents.
func NewPlan(in ClaimInput) (*Plan, Claim, error) {
	if err := validateClaim(in); err != nil {
		return nil, Claim{}, err
	}
	claim := Claim{ID: in.Workspace + ":" + in.Coordinator, Workspace: in.Workspace, Coordinator: in.Coordinator, Mode: in.Mode, Baseline: in.Baseline}
	return &Plan{claim: claim, children: make(map[string]ChildBinding), submitted: make(map[string]Receipt), envelopes: make(map[string]ChangeSetEnvelope)}, claim, nil
}

func (p *Plan) Claim(_ context.Context, in ClaimInput) (Claim, error) {
	if err := validateClaim(in); err != nil {
		return Claim{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.claim.Workspace != "" && (p.claim.Workspace != in.Workspace || p.claim.Coordinator != in.Coordinator || p.claim.Baseline != in.Baseline || p.claim.Mode != in.Mode) {
		return Claim{}, ErrBusy
	}
	if p.claim.Workspace == "" {
		p.claim = Claim{ID: in.Workspace + ":" + in.Coordinator, Workspace: in.Workspace, Coordinator: in.Coordinator, Mode: in.Mode, Baseline: in.Baseline}
	}
	return p.claim, nil
}

func (p *Plan) AddChild(_ context.Context, claimID string, in ChildInput) (ChildBinding, error) {
	if strings.TrimSpace(claimID) == "" || strings.TrimSpace(in.Instance) == "" || strings.TrimSpace(in.Thread) == "" || strings.TrimSpace(in.Owner) == "" || strings.TrimSpace(in.Replica) == "" || strings.TrimSpace(in.Baseline) == "" {
		return ChildBinding{}, ErrInvalid
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.claim.ID != claimID {
		return ChildBinding{}, ErrBusy
	}
	if p.claim.Mode != ModeCoordinator {
		return ChildBinding{}, ErrNotCoordinator
	}
	if in.Baseline != p.claim.Baseline {
		return ChildBinding{}, ErrBaselineMismatch
	}
	for _, child := range p.children {
		if child.Instance == in.Instance || child.Thread == in.Thread || child.Replica == in.Replica {
			return ChildBinding{}, ErrBusy
		}
	}
	id := claimID + ":" + in.Instance
	binding := ChildBinding{ID: id, Instance: in.Instance, Thread: in.Thread, Owner: in.Owner, Workspace: p.claim.Workspace, Replica: in.Replica, Baseline: in.Baseline, State: StateActive}
	p.children[id] = binding
	return binding, nil
}

func (p *Plan) Receive(_ context.Context, in ChangeSetEnvelope) (Receipt, error) {
	if err := validateEnvelope(in); err != nil {
		return Receipt{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	child, ok := p.children[in.ChildID]
	if !ok {
		return Receipt{}, ErrUnknownChild
	}
	if child.Owner != in.Owner || child.Replica != in.Replica || child.Instance != in.Instance {
		return Receipt{}, ErrOwnerMismatch
	}
	if child.Baseline != in.Baseline || in.ChangeSet.BaselineRef != p.claim.Baseline {
		return Receipt{}, ErrBaselineMismatch
	}
	if existing, ok := p.submitted[in.Submission]; ok {
		return existing, nil
	}
	if child.State != StateActive {
		return Receipt{}, ErrAlreadySubmitted
	}
	receipt := Receipt{Submission: in.Submission, ChildID: in.ChildID, Replica: in.Replica, State: StateSubmitted}
	p.submitted[in.Submission] = receipt
	p.envelopes[in.Submission] = in
	child.State = StateSubmitted
	p.children[in.ChildID] = child
	return receipt, nil
}

// Collect returns all accepted child ChangeSets in deterministic child order.
// It is an aggregation boundary only: callers still perform merge, conflict
// resolution and one final Candidate submission through Core.
func (p *Plan) Collect(_ context.Context, claimID string) ([]ChangeSetEnvelope, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.claim.ID != claimID {
		return nil, ErrBusy
	}
	if p.claim.Mode != ModeCoordinator {
		return nil, ErrNotCoordinator
	}
	for _, child := range p.children {
		if child.State == StateActive {
			return nil, ErrIncomplete
		}
	}
	result := make([]ChangeSetEnvelope, 0, len(p.envelopes))
	for _, envelope := range p.envelopes {
		result = append(result, envelope)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].ChildID == result[j].ChildID {
			return result[i].Submission < result[j].Submission
		}
		return result[i].ChildID < result[j].ChildID
	})
	return result, nil
}

func (p *Plan) Release(_ context.Context, childID, owner string) error {
	if strings.TrimSpace(childID) == "" || strings.TrimSpace(owner) == "" {
		return ErrInvalid
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	child, ok := p.children[childID]
	if !ok {
		return ErrUnknownChild
	}
	if child.Owner != owner {
		return ErrOwnerMismatch
	}
	if child.State != StateSubmitted {
		return ErrInvalid
	}
	child.State = StateReleased
	p.children[childID] = child
	return nil
}

func validateClaim(in ClaimInput) error {
	if strings.TrimSpace(in.Workspace) == "" || strings.TrimSpace(in.Coordinator) == "" || strings.TrimSpace(in.Baseline) == "" {
		return ErrInvalid
	}
	if in.Mode != ModeExclusive && in.Mode != ModeCoordinator {
		return ErrInvalid
	}
	return nil
}

func validateEnvelope(in ChangeSetEnvelope) error {
	if strings.TrimSpace(in.Submission) == "" || strings.TrimSpace(in.ChildID) == "" || strings.TrimSpace(in.Instance) == "" || strings.TrimSpace(in.Replica) == "" || strings.TrimSpace(in.Owner) == "" || strings.TrimSpace(in.Baseline) == "" {
		return ErrInvalid
	}
	if in.ChangeSet.BaselineRef == "" {
		return ErrInvalid
	}
	for _, change := range in.ChangeSet.Changed {
		if !validRelative(change.Path) {
			return ErrInvalid
		}
	}
	for _, deleted := range in.ChangeSet.Deleted {
		if !validRelative(deleted) {
			return ErrInvalid
		}
	}
	return nil
}

func validRelative(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || path.IsAbs(name) || strings.Contains(name, "\\") {
		return false
	}
	// Keep the wire path canonical. This rejects traversal segments such as
	// a/../b as well as ambiguous ./ and duplicate-separator spellings.
	return path.Clean(name) == name
}
