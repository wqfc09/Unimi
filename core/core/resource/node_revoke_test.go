package resource

import (
	"context"
	"testing"

	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/authz"
)

func TestRevokeNodeClearsAuthorityAndKeepsHistory(t *testing.T) {
	f := setup(t)
	principal := string(ids.NewPrincipal())
	if _, err := f.state.DB().Exec(`INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,'owner',1,1)`, principal); err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES('node_peer','peer','Peer','public-key-fixture','minimal','linux',0,'trusted',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Register(f.ctx, RegisterInput{Workspace: "ws_project", Label: "project", Kind: "plain", Node: "node_test_mac", Path: ".", PathName: "Project"}); err != nil {
		t.Fatal(err)
	}
	owner := authz.WithPrincipal(context.Background(), authz.Principal{ID: principal, Access: authz.Access{Owner: true}})
	policy := authz.NewDelegations(f.state, "node_test_mac")
	for _, ws := range []string{"", "ws_project"} {
		if _, err := policy.Set(owner, authz.DelegationSetInput{DelegateNode: "node_peer", Principal: principal, Workspace: ws, Allow: []string{"read", "write"}}); err != nil {
			t.Fatal(err)
		}
	}
	closed := 0
	f.manager.BindNodeRevoker(func(node string) {
		if node != "node_peer" {
			t.Fatalf("closed wrong node: %s", node)
		}
		closed++
	})
	for range 2 {
		if err := f.manager.RevokeNode(owner, "node_peer"); err != nil {
			t.Fatal(err)
		}
	}
	var state, canAct, key string
	if err := f.state.DB().QueryRow(`SELECT state,can_act_for,pubkey FROM res_node WHERE id='node_peer'`).Scan(&state, &canAct, &key); err != nil {
		t.Fatal(err)
	}
	if state != "revoked" || canAct != "[]" || key != "public-key-fixture" || closed != 2 {
		t.Fatalf("revoke state=%s representatives=%s key=%s closed=%d", state, canAct, key, closed)
	}
	for _, table := range []string{"authz_node_delegation", "authz_workspace_delegation"} {
		var n int
		if err := f.state.DB().QueryRow(`SELECT count(*) FROM ` + table + ` WHERE delegate_node='node_peer'`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("stale rule table=%s count=%d error=%v", table, n, err)
		}
	}
	if err := f.manager.RevokeNode(owner, "node_test_mac"); err == nil {
		t.Fatal("self revocation accepted")
	}
}
