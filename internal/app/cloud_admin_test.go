package app

import (
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
)

func TestCloudAdminOAuthWork(t *testing.T) {
	ctx := t.Context()
	state, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "node_entry")
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	admin := cloudAdmin{db: state.DB(), env: &cloud.Module{}}
	b := cloud.Binding{ID: "sample", Client: "oauth:app", Node: "node_peer", Workspace: "ws_test"}
	principal := authz.Principal{ID: "owner", Client: "client_delegate"}
	ref := "unimi-tools:" + bindingRef(principal, b) + ":plan"
	if _, err := admin.db.ExecContext(ctx, `INSERT INTO op_log(id,name,node,entry,principal,client,started_at,work)
        VALUES ('op_test','env.batchrun','node_entry','mcp',?,?,1,'w_test')`, principal.ID, principal.Client); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.db.ExecContext(ctx, `INSERT INTO work(id,op,name,plugin,principal,provider_ref,config_version,state,created_at,updated_at)
        VALUES ('w_test','op_test','env.batchrun','unimi-tools',?,?,1,'unknown',1,1)`, principal.ID, ref); err != nil {
		t.Fatal(err)
	}
	if tasks, err := admin.open(ctx, b, ""); err != nil || len(tasks) != 1 {
		t.Fatal(tasks, err)
	}
	for _, client := range []string{"oauth:other", principal.Client} {
		b.Client = client
		if tasks, err := admin.open(ctx, b, "w_test"); err != nil || len(tasks) != 0 {
			t.Fatal("changed binding", tasks, err)
		}
	}
}
