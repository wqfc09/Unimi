package authz

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/store"
)

type delegationFixture struct {
	state  *store.Store
	policy *Delegations
	path   string
	owner  context.Context
}

func newDelegationFixture(t *testing.T) *delegationFixture {
	t.Helper()
	f := &delegationFixture{path: filepath.Join(t.TempDir(), "state.db"), owner: WithPrincipal(context.Background(), Principal{ID: "prn_owner", Access: Access{Owner: true}})}
	var err error
	f.state, err = store.Open(context.Background(), f.path, "node_self")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.state.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, node := range []string{"node_self", "node_peer", "node_other"} {
		_, err = f.state.DB().Exec(`INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES(?,?,?,'fixture','minimal','linux',?,'trusted',1)`, node, node, node, node == "node_self")
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"prn_owner", "prn_other", "prn_reader"} {
		_, err = f.state.DB().Exec(`INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,?,?,1)`, id, id, id != "prn_reader")
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"ws_a", "ws_b", "ws_new", "ws_remote", "ws_archived"} {
		node, state := "node_self", "active"
		if id == "ws_remote" {
			node = "node_other"
		}
		if id == "ws_archived" {
			state = "archived"
		}
		_, err = f.state.DB().Exec(`INSERT INTO res_workspace(id,label,path_name,kind,authority_node,source_kind,source_path,state,created_at) VALUES(?,?,?,'plain',?,'local','/fixture',?,1)`, id, id, id, node, state)
		if err != nil {
			t.Fatal(err)
		}
	}
	f.policy = NewDelegations(f.state, "node_self")
	return f
}

func (f *delegationFixture) set(t *testing.T, node, principal, workspace string, allow ...op.Risk) {
	t.Helper()
	input := []string{}
	for _, risk := range allow {
		input = append(input, string(risk))
	}
	if _, err := f.policy.Set(f.owner, DelegationSetInput{node, principal, workspace, input}); err != nil {
		t.Fatal(err)
	}
}

func delegatedContext(node, principal string) context.Context {
	return WithPrincipal(context.Background(), Principal{ID: principal, ViaNode: node, Access: Access{Owner: true}})
}

func (f *delegationFixture) check(t *testing.T, node, principal, workspace string, risk op.Risk, allowed bool) {
	t.Helper()
	err := f.policy.Check(delegatedContext(node, principal), Request{Node: "node_self", Risk: risk, Resources: []string{workspace}})
	if allowed && err != nil {
		t.Fatalf("%s/%s/%s/%s unexpectedly denied: %v", node, principal, workspace, risk, err)
	}
	if !allowed && (err == nil || errs.Normalize(err).Code != errs.PermissionDenied) {
		t.Fatalf("%s/%s/%s/%s should deny: %v", node, principal, workspace, risk, err)
	}
}

func (f *delegationFixture) representatives(t *testing.T, node string) []string {
	t.Helper()
	var raw string
	if err := f.state.DB().QueryRow(`SELECT can_act_for FROM res_node WHERE id=?`, node).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var principals []string
	if err := json.Unmarshal([]byte(raw), &principals); err != nil {
		t.Fatal(err)
	}
	return principals
}

func TestDelegationInheritanceOverridesAndPersistence(t *testing.T) {
	f := newDelegationFixture(t)
	f.check(t, "node_peer", "prn_owner", "ws_a", op.RiskRead, false)
	f.set(t, "node_peer", "prn_owner", "", op.RiskRead)
	f.check(t, "node_peer", "prn_owner", "ws_new", op.RiskRead, true)
	f.check(t, "node_peer", "prn_owner", "ws_a", op.RiskWrite, false)
	f.set(t, "node_peer", "prn_owner", "ws_a", op.RiskRead, op.RiskWrite, op.RiskExec)
	f.check(t, "node_peer", "prn_owner", "ws_a", op.RiskWrite, true)
	f.check(t, "node_peer", "prn_owner", "ws_a", op.RiskExec, true)
	f.check(t, "node_peer", "prn_owner", "ws_b", op.RiskWrite, false)
	f.set(t, "node_peer", "prn_owner", "", op.RiskRead, op.RiskWrite)
	f.set(t, "node_peer", "prn_owner", "ws_a", op.RiskRead)
	f.check(t, "node_peer", "prn_owner", "ws_a", op.RiskWrite, false)
	f.check(t, "node_peer", "prn_owner", "ws_b", op.RiskWrite, true)
	f.set(t, "node_peer", "prn_owner", "ws_a")
	f.check(t, "node_peer", "prn_owner", "ws_a", op.RiskRead, false)
	if err := f.state.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	f.state, err = store.Open(context.Background(), f.path, "node_self")
	if err != nil {
		t.Fatal(err)
	}
	f.policy = NewDelegations(f.state, "node_self")
	f.check(t, "node_peer", "prn_owner", "ws_a", op.RiskRead, false)
	rules, err := f.policy.List(f.owner, DelegationListInput{"node_peer", "prn_owner"})
	if err != nil || len(rules) != 2 || rules[0].Scope != "default" || rules[1].Scope != "project" || rules[1].Allow == nil || len(rules[1].Allow) != 0 {
		t.Fatalf("persisted rules: %#v, %v", rules, err)
	}
	if err := f.policy.Reset(f.owner, DelegationTargetInput{"node_peer", "prn_owner", "ws_a"}); err != nil {
		t.Fatal(err)
	}
	f.check(t, "node_peer", "prn_owner", "ws_a", op.RiskWrite, true)
	f.set(t, "node_peer", "prn_owner", "ws_b", op.RiskExec)
	if err := f.policy.Reset(f.owner, DelegationTargetInput{"node_peer", "prn_owner", ""}); err != nil {
		t.Fatal(err)
	}
	f.check(t, "node_peer", "prn_owner", "ws_a", op.RiskRead, false)
	f.check(t, "node_peer", "prn_owner", "ws_b", op.RiskExec, true)
	if !slices.Contains(f.representatives(t, "node_peer"), "prn_owner") {
		t.Fatal("project grant must retain representative")
	}
	if err := f.policy.Reset(f.owner, DelegationTargetInput{"node_peer", "prn_owner", "ws_b"}); err != nil {
		t.Fatal(err)
	}
	if len(f.representatives(t, "node_peer")) != 0 {
		t.Fatal("last grant reset must clear representative")
	}
	f.set(t, "node_peer", "prn_owner", "")
	f.check(t, "node_peer", "prn_owner", "ws_new", op.RiskRead, false)
	if len(f.representatives(t, "node_peer")) != 0 {
		t.Fatal("empty grant must not create representative")
	}
}

func TestDelegationIsolationAndAuthorization(t *testing.T) {
	f := newDelegationFixture(t)
	f.set(t, "node_peer", "prn_owner", "", op.RiskRead, op.RiskWrite, op.RiskExec)
	if _, err := f.state.DB().Exec(`UPDATE res_node SET can_act_for='["prn_owner"]' WHERE id='node_other'`); err != nil {
		t.Fatal(err)
	}
	f.check(t, "node_other", "prn_owner", "ws_a", op.RiskRead, false)
	f.check(t, "node_peer", "prn_other", "ws_a", op.RiskRead, false)
	f.set(t, "node_other", "prn_owner", "", op.RiskRead)
	f.set(t, "node_peer", "prn_other", "", op.RiskExec)
	f.check(t, "node_other", "prn_owner", "ws_a", op.RiskWrite, false)
	f.check(t, "node_peer", "prn_other", "ws_a", op.RiskRead, false)
	f.check(t, "node_peer", "prn_other", "ws_a", op.RiskExec, true)
	f.set(t, "node_peer", "prn_reader", "", op.RiskRead, op.RiskWrite)
	f.check(t, "node_peer", "prn_reader", "ws_a", op.RiskRead, true)
	f.check(t, "node_peer", "prn_reader", "ws_a", op.RiskWrite, false)
	readOnly := WithPrincipal(context.Background(), Principal{ID: "prn_owner", ViaNode: "node_peer", Access: Access{Owner: true, ReadOnly: true}})
	if err := f.policy.Check(readOnly, Request{Node: "node_self", Risk: op.RiskWrite, Resources: []string{"ws_a"}}); err == nil {
		t.Fatal("read-only context gained write")
	}
	for _, workspace := range []string{"ws_unknown", "ws_remote", "ws_archived", "w_any", "ws"} {
		f.check(t, "node_peer", "prn_owner", workspace, op.RiskRead, false)
	}
	for _, risk := range []op.Risk{op.RiskAdmin, op.RiskExternal, op.RiskDestructive} {
		f.check(t, "node_peer", "prn_owner", "ws_a", risk, false)
	}
	for _, request := range []Request{{Node: "node_self", Risk: op.RiskRead}, {Node: "node_other", Risk: op.RiskRead, Resources: []string{"ws_a"}}} {
		if err := f.policy.Check(delegatedContext("node_peer", "prn_owner"), request); err == nil {
			t.Fatalf("unscoped request allowed: %#v", request)
		}
	}
	f.set(t, "node_peer", "prn_owner", "ws_b")
	if err := f.policy.Check(delegatedContext("node_peer", "prn_owner"), Request{Node: "node_self", Risk: op.RiskRead, Resources: []string{"ws_a", "ws_b"}}); err == nil {
		t.Fatal("one denied resource must reject whole request")
	}
	if _, err := f.state.DB().Exec(`UPDATE res_node SET can_act_for='["prn_missing"]' WHERE id='node_other'`); err != nil {
		t.Fatal(err)
	}
	f.check(t, "node_other", "prn_missing", "ws_a", op.RiskRead, false)
	if _, err := f.state.DB().Exec(`UPDATE res_node SET state='revoked' WHERE id='node_peer'`); err != nil {
		t.Fatal(err)
	}
	f.check(t, "node_peer", "prn_owner", "ws_a", op.RiskRead, false)
	if err := f.policy.Check(f.owner, Request{Node: "node_self", Risk: op.RiskAdmin}); err != nil {
		t.Fatalf("local policy changed: %v", err)
	}
}

func TestSnapshotFetchUsesProjectDelegation(t *testing.T) {
	f := newDelegationFixture(t)
	remote := delegatedContext("node_peer", "prn_owner")
	request := Request{Node: "node_self", Operation: "snapshot.fetch", Risk: op.RiskWrite, Resources: []string{"ws_a"}}
	f.set(t, "node_peer", "prn_owner", "", op.RiskRead)
	if err := f.policy.Check(remote, request); err == nil || errs.Normalize(err).Reason != "delegation_action_denied" {
		t.Fatalf("snapshot.fetch bypassed ordinary project delegation: %v", err)
	}
	f.set(t, "node_peer", "prn_owner", "ws_a", op.RiskRead, op.RiskWrite)
	if err := f.policy.Check(remote, request); err != nil {
		t.Fatalf("snapshot.fetch project delegation denied: %v", err)
	}
}

func TestDelegationManagementValidationAndAtomicity(t *testing.T) {
	f := newDelegationFixture(t)
	f.set(t, "node_peer", "prn_owner", "", op.RiskRead)
	before, err := f.policy.List(f.owner, DelegationListInput{})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []DelegationSetInput{
		{"node_peer", "prn_owner", "", nil},
		{"node_peer", "prn_owner", "", []string{"admin"}},
		{"node_unknown", "prn_owner", "", []string{"read"}},
		{"node_peer", "prn_unknown", "", []string{"read"}},
		{"node_peer", "prn_owner", "ws_remote", []string{"read"}},
		{"node_peer", "prn_owner", "ws_archived", []string{"read"}},
	} {
		if _, err := f.policy.Set(f.owner, in); err == nil {
			t.Fatalf("invalid input accepted: %#v", in)
		}
	}
	for _, ctx := range []context.Context{context.Background(), delegatedContext("node_peer", "prn_owner"), WithPrincipal(context.Background(), Principal{ID: "prn_reader", Access: Access{Owner: true}}), WithPrincipal(context.Background(), Principal{ID: "prn_owner", Access: Access{Owner: true, ReadOnly: true}})} {
		if _, err := f.policy.Set(ctx, DelegationSetInput{"node_peer", "prn_owner", "", []string{"write"}}); err == nil {
			t.Fatal("non-local-owner set accepted")
		}
		if err := f.policy.Reset(ctx, DelegationTargetInput{"node_peer", "prn_owner", ""}); err == nil {
			t.Fatal("non-local-owner reset accepted")
		}
		if _, err := f.policy.List(ctx, DelegationListInput{}); err == nil {
			t.Fatal("non-local-owner list accepted")
		}
	}
	after, err := f.policy.List(f.owner, DelegationListInput{})
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := json.Marshal(before)
	b2, _ := json.Marshal(after)
	if string(b1) != string(b2) || len(f.representatives(t, "node_peer")) != 1 {
		t.Fatal("validation changed rules or representatives")
	}
	if _, err := f.state.DB().Exec(`CREATE TRIGGER reject_delegation_representative BEFORE UPDATE OF can_act_for ON res_node BEGIN SELECT RAISE(ABORT,'fixture failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.policy.Set(f.owner, DelegationSetInput{"node_peer", "prn_owner", "ws_a", []string{"write"}}); err == nil {
		t.Fatal("representative failure should rollback rule")
	}
	var count int
	if err := f.state.DB().QueryRow(`SELECT count(*) FROM authz_workspace_delegation`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("partial grant persisted: %d, %v", count, err)
	}
	if _, err := f.state.DB().Exec(`INSERT INTO authz_node_delegation VALUES('node_peer','prn_other','["admin"]',1,'prn_owner')`); err == nil {
		t.Fatal("SQL accepted invalid action")
	}
	if _, err := decodeDelegationActions(`["read","admin"]`); err == nil {
		t.Fatal("unknown stored action ignored")
	}
	if _, err := f.state.DB().Exec(`DROP TRIGGER reject_delegation_representative; UPDATE res_node SET state='revoked' WHERE id='node_peer'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.policy.Set(f.owner, DelegationSetInput{"node_peer", "prn_owner", "", []string{"read"}}); err == nil {
		t.Fatal("revoked node grant accepted")
	}
	for range 2 {
		if err := f.policy.Reset(f.owner, DelegationTargetInput{"node_peer", "prn_owner", ""}); err != nil {
			t.Fatalf("reset revoked node rule: %v", err)
		}
	}
	if len(f.representatives(t, "node_peer")) != 0 {
		t.Fatal("reset revoked node must clear representative")
	}
	if _, err := f.state.DB().Exec(`UPDATE res_node SET state='trusted' WHERE id='node_peer'`); err != nil {
		t.Fatal(err)
	}
	f.check(t, "node_peer", "prn_owner", "ws_a", op.RiskRead, false)
	f.set(t, "node_peer", "prn_owner", "ws_a", op.RiskRead)
	if _, err := f.state.DB().Exec(`UPDATE res_workspace SET state='archived' WHERE id='ws_a'`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.policy.Reset(f.owner, DelegationTargetInput{"node_peer", "prn_owner", "ws_a"}); err != nil {
			t.Fatalf("reset archived workspace rule: %v", err)
		}
	}
	if len(f.representatives(t, "node_peer")) != 0 {
		t.Fatal("reset archived workspace must clear representative")
	}
	if _, err := f.state.DB().Exec(`UPDATE res_workspace SET state='active' WHERE id='ws_a'`); err != nil {
		t.Fatal(err)
	}
	f.check(t, "node_peer", "prn_owner", "ws_a", op.RiskRead, false)
}
