package app

import (
	"context"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/plugins/agent"
	"os"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
)

func TestAgentPackageRejectsBothSourceOverlapDirections(t *testing.T) {
	root := t.TempDir()
	packageRoot, source := filepath.Join(root, "environment"), filepath.Join(root, "project")
	for _, path := range []string{packageRoot, source, filepath.Join(packageRoot, "bridge", "project")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := agentPackageRoot(packageRoot, source); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{packageRoot, root}, {packageRoot, filepath.Join(packageRoot, "bridge", "project")}} {
		if _, err := agentPackageRoot(pair[0], pair[1]); err == nil || errs.Normalize(err).Reason != "agent_package_in_workspace" {
			t.Fatalf("环境包与源目录重叠未拒绝：%v %v", pair, err)
		}
	}
}

func TestAgentCollabSessionPreservesUserAndCreatorBoundary(t *testing.T) {
	binding := agent.RunBinding{ID: "thr_child", Workspace: "ws_shared", CreatorRef: "thr_parent", State: "idle"}
	original := host.WorkRecord{Principal: "prn_owner", Workspace: binding.Workspace}
	for _, test := range []struct {
		principal, thread string
		allowed           bool
	}{
		{"prn_owner", "", true}, {"prn_other", "", false}, {"prn_owner", "thr_child", true}, {"prn_owner", "thr_parent", true}, {"prn_owner", "thr_sibling", false},
	} {
		ctx := authz.WithPrincipal(context.Background(), authz.Principal{ID: test.principal, AgentThread: test.thread})
		result, err := agentCollabSession(ctx, binding, original)
		if (err == nil) != test.allowed {
			t.Fatalf("用户/创建者边界不符: %+v %v", test, err)
		}
		if err == nil && (!result.Active || result.Workspace != binding.Workspace) {
			t.Fatal("丢失会话归属", result)
		}
	}
}
