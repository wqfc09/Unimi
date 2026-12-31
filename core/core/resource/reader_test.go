package resource

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
)

type readerPolicy func(context.Context, authz.Request) error

func (p readerPolicy) Check(ctx context.Context, req authz.Request) error { return p(ctx, req) }

func readerFixture(t *testing.T) (fixture, string) {
	t.Helper()
	f := setup(t)
	for _, workspace := range []string{"ws_a", "ws_b"} {
		if _, err := f.state.DB().Exec(`INSERT INTO res_workspace(id,label,path_name,kind,authority_node,source_kind,source_path,state,created_at) VALUES (?,?,?,'plain','node_test_mac','local','/private/secret/source','active',1)`, workspace, workspace, workspace); err != nil {
			t.Fatal(err)
		}
		if _, err := f.state.DB().Exec(`INSERT INTO res_snapshot(id,workspace,reason,created_op,created_at) VALUES ('S-0001',?,?,'op_fixture',1)`, workspace, map[string]string{"ws_a": "manual", "ws_b": "agent"}[workspace]); err != nil {
			t.Fatal(err)
		}
	}
	candidate := string(ids.NewCandidate())
	if _, err := f.state.DB().Exec(`INSERT INTO res_candidate(id,workspace,base_snapshot,origin_kind,payload_kind,payload_ref,summary,state,created_op,created_at) VALUES (?,'ws_a','S-0001','agent','patch','/private/secret/patch','secret-value','submitted','op_fixture',1)`, candidate); err != nil {
		t.Fatal(err)
	}
	return f, candidate
}

func TestReaderCompositeKeysAndSafeProjections(t *testing.T) {
	f, candidate := readerFixture(t)
	ctx := authz.WithPrincipal(f.ctx, authz.Principal{ID: "prn_owner", Access: authz.Access{Owner: true, ReadOnly: true}})
	r := NewReader(f.manager, authz.LocalPolicy{})
	other := authz.WithPrincipal(f.ctx, authz.Principal{ID: "prn_other"})
	for _, ref := range []host.ResourceRef{{Kind: "workspace", ID: "ws_a"}, {Kind: "snapshot", ID: "S-0001", Workspace: "ws_a"}, {Kind: "candidate", ID: candidate}} {
		if got, err := r.Get(other, ref); reason(err) != "local_owner_required" || got.Data != nil {
			t.Fatalf("ungranted principal read %s: %+v %v", ref.Kind, got, err)
		}
	}
	for workspace, want := range map[string]string{"ws_a": "manual", "ws_b": "agent"} {
		got, err := r.Get(ctx, host.ResourceRef{Kind: "snapshot", ID: "S-0001", Workspace: workspace})
		if err != nil {
			t.Fatal(err)
		}
		var data host.SnapshotData
		if err := json.Unmarshal(got.Data, &data); err != nil || data.Reason != want || data.Workspace != workspace {
			t.Fatalf("wrong composite lookup: %s %v", got.Data, err)
		}
	}
	for _, ref := range []host.ResourceRef{{Kind: "node", ID: "node_test_mac"}, {Kind: "workspace", ID: "ws_a"}, {Kind: "candidate", ID: candidate}} {
		got, err := r.Get(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(got.Data), "/private/") || strings.Contains(string(got.Data), "secret-value") || strings.Contains(string(got.Data), "payload_ref") || strings.Contains(string(got.Data), "source_path") {
			t.Fatalf("private projection: %s", got.Data)
		}
		if ref.Kind == "node" {
			var node host.NodeData
			if err := json.Unmarshal(got.Data, &node); err != nil {
				t.Fatal(err)
			}
			nodes, err := f.manager.Nodes(ctx)
			if err != nil || len(nodes) != 1 || node.PublicKey != nodes[0].PublicKey || !strings.HasPrefix(node.PublicKey, "ed25519:") {
				t.Fatalf("public identity key missing: %s %v", node.PublicKey, err)
			}
		}
	}
	if _, err := r.Get(ctx, host.ResourceRef{Kind: "snapshot", ID: "S-0001"}); reason(err) != "snapshot_workspace_required" {
		t.Fatalf("unscoped snapshot: %v", err)
	}
	if _, err := r.Get(ctx, host.ResourceRef{Kind: "snapshot", ID: "S-9999", Workspace: "ws_b"}); reason(err) != "resource_not_found" {
		t.Fatalf("missing snapshot: %v", err)
	}
}

func TestReaderAuthorizesActualParent(t *testing.T) {
	f, candidate := readerFixture(t)
	var actual string
	r := NewReader(f.manager, readerPolicy(func(_ context.Context, req authz.Request) error {
		if len(req.Resources) != 1 || req.Node != "node_test_mac" {
			t.Fatalf("wrong authorization scope: %+v", req)
		}
		actual = req.Resources[0]
		return errs.New(errs.PermissionDenied, "test_denied", "denied")
	}))
	if _, err := r.Get(f.ctx, host.ResourceRef{Kind: "candidate", ID: candidate, Workspace: "ws_b"}); reason(err) != "test_denied" || actual != "ws_a" {
		t.Fatalf("client parent used as authority: %s %v", actual, err)
	}
	r = NewReader(f.manager, authz.LocalPolicy{})
	ctx := authz.WithPrincipal(f.ctx, authz.Principal{ID: "prn_owner", Access: authz.Access{Owner: true, ReadOnly: true}})
	if _, err := r.Get(ctx, host.ResourceRef{Kind: "candidate", ID: candidate, Workspace: "ws_b"}); reason(err) != "resource_parent_mismatch" {
		t.Fatalf("wrong candidate parent accepted: %v", err)
	}
	if _, err := r.Get(f.ctx, host.ResourceRef{Kind: "workspace", ID: "ws_a"}); reason(err) != "principal_required" {
		t.Fatalf("anonymous read accepted: %v", err)
	}
	remote := authz.WithPrincipal(f.ctx, authz.Principal{ID: "prn_reader", ViaNode: "node_remote"})
	if _, err := r.Get(remote, host.ResourceRef{Kind: "node", ID: "node_test_mac"}); reason(err) != "resource_scope_required" {
		t.Fatalf("remote unscoped node accepted: %v", err)
	}
	if _, err := r.Get(ctx, host.ResourceRef{Kind: "node", ID: "node_other", Workspace: "ws_a"}); reason(err) != "resource_parent_mismatch" {
		t.Fatalf("node outside parent accepted: %v", err)
	}
}

func TestReaderMissingIntegration(t *testing.T) {
	if _, err := NewReader(nil, nil).Get(context.Background(), host.ResourceRef{Kind: "workspace", ID: "ws_a"}); reason(err) != "resources_not_integrated" {
		t.Fatal(err)
	}
}

func TestReaderAPITokenRequiresMatchingWorkspaceAuthority(t *testing.T) {
	f, _ := readerFixture(t)
	if _, err := f.state.DB().Exec(`INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES('prn_owner','owner',1,1); INSERT INTO authz_client(id,principal,label,auth_kind,created_at) VALUES('cli_owner','prn_owner','owner','local',1)`); err != nil {
		t.Fatal(err)
	}
	tokens := authz.NewTokens(f.state, "node_test_mac")
	owner := authz.WithPrincipal(f.ctx, authz.Principal{ID: "prn_owner", Client: "cli_owner", Access: authz.Access{Owner: true}})
	issued, err := tokens.Issue(owner, authz.TokenIssueOptions{Label: "workspace-a", Scopes: []authz.TokenScope{{Workspace: "ws_a", Risk: []op.Risk{op.RiskRead}}}, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	p, err := tokens.Authenticate(f.ctx, issued.Key)
	if err != nil {
		t.Fatal(err)
	}
	ctx := authz.WithPrincipal(f.ctx, p)
	r := NewReader(f.manager, authz.NewScopedPolicy(tokens, authz.LocalPolicy{}))
	got, err := r.Get(ctx, host.ResourceRef{Kind: "node", ID: "node_test_mac", Workspace: "ws_a"})
	if err != nil {
		t.Fatal(err)
	}
	var node host.NodeData
	if err := json.Unmarshal(got.Data, &node); err != nil || !node.IsSelf || node.Lifecycle != "long_term" {
		t.Fatalf("authority projection: %s %v", got.Data, err)
	}
	for _, ref := range []host.ResourceRef{
		{Kind: "node", ID: "node_test_mac"},
		{Kind: "node", ID: "node_test_mac", Workspace: "ws_b"},
		{Kind: "workspace", ID: "ws_b"},
		{Kind: "node", ID: "node_other", Workspace: "ws_a"},
	} {
		if _, err := r.Get(ctx, ref); err == nil {
			t.Fatalf("scoped key crossed resource boundary: %+v", ref)
		}
	}
	if _, err := r.Get(owner, host.ResourceRef{Kind: "node", ID: "node_test_mac"}); err != nil {
		t.Fatalf("CLI owner authority read regressed: %v", err)
	}
}
