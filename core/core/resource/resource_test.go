package resource

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/source"
	"github.com/wqfc09/unimi/core/core/store"
)

// fixtureSource 只提供本模块使用的元数据边界，不模拟快照或变化观察。
type fixtureSource struct{ root string }

func (s fixtureSource) Kind() string { return "local" }
func (s fixtureSource) Stat(_ context.Context, path string) (source.Info, error) {
	if !inside(s.root, path) {
		return source.Info{}, errs.New(errs.PermissionDenied, "outside_root", "越界")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return source.Info{}, err
	}
	return source.Info{Path: path, IsDir: info.IsDir(), Mode: info.Mode()}, nil
}
func (fixtureSource) List(context.Context, string, source.ListOpt) ([]source.Info, error) {
	panic("unexpected List")
}
func (fixtureSource) Open(context.Context, string) (io.ReadCloser, source.Info, error) {
	panic("unexpected Open")
}
func (fixtureSource) Write(context.Context, string, io.Reader, string) (source.Info, error) {
	panic("unexpected Write")
}
func (fixtureSource) Watch(context.Context, string) (<-chan source.Change, error) {
	panic("unexpected Watch")
}

type fixture struct {
	ctx        context.Context
	home, root string
	state      *store.Store
	manager    *Manager
}

func setup(t *testing.T) fixture {
	t.Helper()
	f := fixture{ctx: context.Background(), home: t.TempDir(), root: t.TempDir()}
	var err error
	f.state, err = store.Open(f.ctx, filepath.Join(f.home, "state", "unimi.db"), "node_test_mac")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.state.Close(); err != nil {
			t.Error(err)
		}
	})
	f.manager, err = New(f.ctx, f.state, f.home, "node_test_mac", "minimal", f.root, fixtureSource{f.root})
	if err != nil {
		t.Fatal(err)
	}
	return f
}
func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
}
func input(path, name string) RegisterInput {
	return RegisterInput{Workspace: "ws_" + strings.ReplaceAll(name, "-", "_"), Label: name, Kind: "plain", Node: "node_test_mac", Path: path, PathName: name}
}
func reason(err error) string {
	var standard *errs.Error
	if errors.As(err, &standard) {
		return standard.Reason
	}
	if err == nil {
		return ""
	}
	return err.Error()
}
func count(t *testing.T, state *store.Store, query string) int {
	t.Helper()
	var n int
	if err := state.DB().QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRegistrationRestartIdentityAndEvents(t *testing.T) {
	f := setup(t)
	mkdir(t, filepath.Join(f.root, "project"))
	w, err := f.manager.Register(f.ctx, RegisterInput{Workspace: "ws_1_project", Label: "项目", Kind: "plain", Node: "node_test_mac", Path: "project"})
	if err != nil {
		t.Fatal(err)
	}
	if kind, _, err := ids.Parse(w.ID); err != nil || kind != ids.KindWorkspace {
		t.Fatalf("workspace ID: %s %v", w.ID, err)
	}
	if w.PathName != "ws-1-project" || !pathName.MatchString(w.PathName) {
		t.Fatalf("unstable path name: %s", w.PathName)
	}
	nodes, err := f.manager.Nodes(f.ctx)
	if err != nil || len(nodes) != 1 || nodes[0].PathName != "test-mac" || len(nodes[0].CanActFor) != 0 || !strings.HasPrefix(nodes[0].PublicKey, "ed25519:") {
		t.Fatalf("nodes=%+v err=%v", nodes, err)
	}
	events, err := f.state.Pending(f.ctx, 10)
	if err != nil || len(events) != 2 || events[0].Type != event.NodeStateChanged || events[1].Type != event.WorkspaceUpdated || events[1].Resource != w.ID {
		t.Fatalf("events=%+v err=%v", events, err)
	}
	if strings.Contains(string(events[1].Data), f.root) {
		t.Fatal("event persisted a native path")
	}
	restarted, err := New(f.ctx, f.state, f.home, "node_test_mac", "minimal", f.root, fixtureSource{f.root})
	if err != nil {
		t.Fatal(err)
	}
	restored, err := restarted.Workspace(f.ctx, w.ID)
	if err != nil || restored.PathName != w.PathName || restored.SourcePath != w.SourcePath {
		t.Fatalf("restored=%+v err=%v", restored, err)
	}
	if count(t, f.state, `SELECT count(*) FROM outbox`) != 2 {
		t.Fatal("restart emitted duplicate events")
	}
	status, err := restarted.Status(f.ctx, w.ID)
	if err != nil || !status.SourceAvailable || status.ExternalChanges != nil || status.Observation != "not_monitored" || len(status.Snapshots) != 0 || len(status.OpenCandidates) != 0 {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	if _, err := restarted.Register(f.ctx, RegisterInput{Workspace: w.ID, Label: "重命名", Kind: "plain", Node: "node_test_mac", Path: "project"}); reason(err) != "workspace_exists" {
		t.Fatalf("duplicate workspace ID: %v", err)
	}
	for _, def := range restarted.Definitions() {
		if def.Name == "workspace.register" && (def.Risk != op.RiskAdmin || def.Idempotency != op.IdemKeyed) {
			t.Fatal("register policy is not admin/keyed")
		}
	}
	if _, err := f.state.DB().Exec(`UPDATE res_node SET pubkey='ed25519:different' WHERE is_self=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := New(f.ctx, f.state, f.home, "node_test_mac", "minimal", f.root, fixtureSource{f.root}); reason(err) != "node_key_mismatch" {
		t.Fatalf("mismatched key accepted: %v", err)
	}
	if err := os.Remove(filepath.Join(f.home, "state", "node-key.pem")); err != nil {
		t.Fatal(err)
	}
	if _, err := New(f.ctx, f.state, f.home, "node_test_mac", "minimal", f.root, fixtureSource{f.root}); reason(err) != "node_key_missing" {
		t.Fatalf("missing key recreated: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.home, "state", "node-key.pem")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing identity was replaced: %v", err)
	}
}

func TestCandidateListReturnsSafeSummaries(t *testing.T) {
	f := setup(t)
	mkdir(t, filepath.Join(f.root, "project"))
	ws, err := f.manager.Register(f.ctx, input("project", "project"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.state.DB().Exec(`INSERT INTO res_candidate(id,workspace,base_snapshot,origin_kind,payload_kind,payload_ref,summary,state,created_op,created_at) VALUES
		('cand_01JC8Z4K000000000000000000',?,'S-0001','agent','patch','private.patch','hidden summary','submitted','op_fixture_1',20),
		('cand_01JC8Z4K000000000000000001',?,'S-0002','offline','snapshot_chain','private.chain',NULL,'merged','op_fixture_2',10)`, ws.ID, ws.ID); err != nil {
		t.Fatal(err)
	}
	candidates, err := f.manager.Candidates(f.ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 2 || candidates[0].ID != "cand_01JC8Z4K000000000000000001" || candidates[0].State != "merged" || candidates[1].State != "submitted" {
		t.Fatalf("candidates=%+v", candidates)
	}
	if candidates[0].ResultSnapshot != nil || candidates[0].BaseSnapshot != "S-0002" || candidates[0].PayloadKind != "snapshot_chain" {
		t.Fatalf("summary=%+v", candidates[0])
	}
	if _, err := f.manager.Candidates(f.ctx, "ws_missing"); reason(err) != "workspace_not_found" {
		t.Fatalf("missing workspace: %v", err)
	}
	var found bool
	for _, def := range f.manager.Definitions() {
		if def.Name == "candidate.list" {
			found = true
			if def.Risk != op.RiskRead || def.Mode != op.ModeSync || def.Resource == nil {
				t.Fatalf("candidate.list policy=%+v", def)
			}
		}
	}
	if !found {
		t.Fatal("candidate.list definition missing")
	}
}

func TestAddressRoundTripAndWorkspaceBoundaries(t *testing.T) {
	f := setup(t)
	project := filepath.Join(f.root, "alpha")
	mkdir(t, filepath.Join(project, "sub"))
	mkdir(t, filepath.Join(f.root, "beta"))
	path := filepath.Join(project, "sub", "a #雪.txt")
	if err := os.WriteFile(path, []byte("example"), 0600); err != nil {
		t.Fatal(err)
	}
	w, err := f.manager.Register(f.ctx, input("alpha", "alpha"))
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := f.manager.Resolve(f.ctx, path, "")
	if err != nil || resolved.Workspace.ID != w.ID || resolved.RelativePath != "sub/a #雪.txt" || !strings.Contains(resolved.LogicalPath, "%23") {
		t.Fatalf("resolved=%+v err=%v", resolved, err)
	}
	back, err := f.manager.Resolve(f.ctx, resolved.LogicalPath, "")
	if err != nil || back.NativePath != path || back.LogicalPath != resolved.LogicalPath {
		t.Fatalf("roundtrip=%+v err=%v", back, err)
	}
	if filepath.Separator == '/' {
		backslashPath := filepath.Join(project, `a\b.txt`)
		if err := os.WriteFile(backslashPath, []byte("literal backslash"), 0600); err != nil {
			t.Fatal(err)
		}
		logical, err := f.manager.Resolve(f.ctx, backslashPath, "")
		if err != nil || !strings.Contains(logical.LogicalPath, "%5C") {
			t.Fatalf("backslash logical=%+v err=%v", logical, err)
		}
		native, err := f.manager.Resolve(f.ctx, logical.LogicalPath, "")
		if err != nil || native.NativePath != backslashPath || native.RelativePath != `a\b.txt` {
			t.Fatalf("backslash roundtrip=%+v err=%v", native, err)
		}
	}
	relative, err := f.manager.Resolve(f.ctx, "new/file.txt", w.ID)
	if err != nil || relative.NativePath != filepath.Join(project, "new", "file.txt") {
		t.Fatalf("new leaf=%+v err=%v", relative, err)
	}
	if err := os.Symlink(filepath.Join(f.root, "beta"), filepath.Join(project, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", filepath.Join(project, "alias")); err != nil {
		t.Fatal(err)
	}
	alias, err := f.manager.Resolve(f.ctx, filepath.Join(project, "alias", "a #雪.txt"), "")
	if err != nil || alias.LogicalPath != resolved.LogicalPath {
		t.Fatalf("internal alias=%+v err=%v", alias, err)
	}
	cases := []struct{ path, workspace, reason string }{
		{"../beta", w.ID, "outside_workspace"},
		{"unimi://test-mac/alpha/../../beta", "", "outside_workspace"},
		{"unimi://test-mac/alpha/%2e%2e/beta", "", "outside_workspace"},
		{filepath.Join(project, "escape", "file.txt"), "", "outside_workspace"},
		{filepath.Join(f.root, "beta"), "", "outside_workspace"},
		{"unimi://remote/alpha/file.txt", "", "remote_node_unsupported"},
		{"unimi://test-mac/missing/file.txt", "", "not_in_view"},
		{"file.txt", "", "workspace_required"},
	}
	for _, c := range cases {
		if _, err := f.manager.Resolve(f.ctx, c.path, c.workspace); reason(err) != c.reason {
			t.Errorf("%s: reason=%s err=%v", c.path, reason(err), err)
		}
	}
	// 真实目录被移走后，status 保留登记且报告不可用。
	if err := os.Rename(project, filepath.Join(f.root, "moved")); err != nil {
		t.Fatal(err)
	}
	status, err := f.manager.Status(f.ctx, w.ID)
	if err != nil || status.SourceAvailable || status.SourceReason != "workspace_unavailable" {
		t.Fatalf("missing source=%+v err=%v", status, err)
	}
	if err := os.Symlink(filepath.Join(f.root, "beta"), project); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Resolve(f.ctx, resolved.LogicalPath, ""); reason(err) != "workspace_unavailable" {
		t.Fatalf("replaced workspace root accepted: %v", err)
	}
}

func TestRegistrationOverlapConcurrencyAndAtomicFailure(t *testing.T) {
	f := setup(t)
	mkdir(t, filepath.Join(f.root, "parent", "child"))
	mkdir(t, filepath.Join(f.root, "other"))
	mkdir(t, filepath.Join(f.root, "failure"))
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, name := range []string{"parent", "parent/child"} {
		wg.Add(1)
		go func(path string) {
			defer wg.Done()
			<-start
			_, err := f.manager.Register(f.ctx, input(path, strings.ReplaceAll(path, "/", "-")))
			results <- err
		}(name)
	}
	close(start)
	wg.Wait()
	close(results)
	success, conflicts := 0, 0
	for err := range results {
		if err == nil {
			success++
		} else if reason(err) == "path_inside_other_workspace" {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || conflicts != 1 || count(t, f.state, `SELECT count(*) FROM res_workspace`) != 1 {
		t.Fatalf("success=%d conflicts=%d", success, conflicts)
	}
	before := count(t, f.state, `SELECT count(*) FROM outbox`)
	bad := input("other", "other")
	bad.Kind = "git"
	if _, err := f.manager.Register(f.ctx, bad); reason(err) != "git_repository_unavailable" {
		t.Fatal(err)
	}
	bad = input("other", "other")
	bad.Node = "node_remote"
	if _, err := f.manager.Register(f.ctx, bad); reason(err) != "remote_node_unsupported" {
		t.Fatal(err)
	}
	bad = input("../outside", "outside")
	if _, err := f.manager.Register(f.ctx, bad); reason(err) != "outside_root" {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(f.root, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Register(f.ctx, input("escape", "escape")); reason(err) != "not_directory" {
		t.Fatalf("linked directory accepted: %v", err)
	}
	if _, err := f.state.DB().Exec(`CREATE TRIGGER reject_workspace_event BEFORE INSERT ON outbox WHEN NEW.type='workspace.updated' BEGIN SELECT RAISE(FAIL, 'fixture outbox failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Register(f.ctx, input("failure", "failure")); err == nil {
		t.Fatal("event failure accepted")
	}
	if count(t, f.state, `SELECT count(*) FROM res_workspace`) != 1 || count(t, f.state, `SELECT count(*) FROM outbox`) != before || count(t, f.state, `SELECT count(*) FROM resource_seq`) != 2 {
		t.Fatal("failed transaction left a workspace/event/sequence")
	}
	var saved string
	if err := f.state.DB().QueryRow(`SELECT id FROM res_workspace WHERE path_name='failure'`).Scan(&saved); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("workspace committed without event")
	}
	for _, c := range []struct {
		name, first, second string
		missingSource       bool
	}{
		{"same_directory_case_alias", "Alpha", "alpha", false},
		{"child_case_alias", "Alpha", "alpha/Child", false},
		{"parent_case_alias", "Alpha/Child", "alpha", false},
		{"missing_child_parent_case_alias", "Alpha/Child", "alpha", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			aliasFixture := setup(t)
			mkdir(t, filepath.Join(aliasFixture.root, "Alpha", "Child"))
			upper, err := os.Stat(filepath.Join(aliasFixture.root, "Alpha"))
			if err != nil {
				t.Fatal(err)
			}
			lower, err := os.Stat(filepath.Join(aliasFixture.root, "alpha"))
			if errors.Is(err, os.ErrNotExist) {
				t.Skip("当前临时卷区分文件名大小写")
			}
			if err != nil {
				t.Fatal(err)
			}
			if !os.SameFile(upper, lower) {
				t.Skip("当前临时卷的大小写路径没有指向同一目录")
			}
			if _, err := aliasFixture.manager.Register(aliasFixture.ctx, input(c.first, "first")); err != nil {
				t.Fatal(err)
			}
			if c.missingSource {
				if err := os.Remove(filepath.Join(aliasFixture.root, c.first)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := aliasFixture.manager.Register(aliasFixture.ctx, input(c.second, "second")); reason(err) != "path_inside_other_workspace" {
				t.Fatalf("case alias accepted: %v", err)
			}
			if count(t, aliasFixture.state, `SELECT count(*) FROM res_workspace`) != 1 || count(t, aliasFixture.state, `SELECT count(*) FROM outbox`) != 2 {
				t.Fatal("rejected alias left registration or events")
			}
		})
	}
}
