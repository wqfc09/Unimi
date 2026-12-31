package agentenv

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/roles/agentenv"
	"github.com/wqfc09/unimi/core/contract/roles/model"
	"github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

func TestComposeBuildsAndReusesScopedPiEnvironment(t *testing.T) {
	ctx := context.Background()
	rootConfig := Config{
		EnvVersion: "fixed-test-env-v1", DefaultRoute: defaultRoute, Protocol: protoChat,
		IssueMCP:  func(context.Context, MCPRequest) (MCPGrant, error) { return MCPGrant{}, nil },
		RevokeMCP: func(context.Context, string) error { return nil },
	}
	overlapRoot := filepath.Join(t.TempDir(), "configs")
	rootConfig.RunRoot, rootConfig.SessionRoot = overlapRoot, filepath.Join(overlapRoot, "thr_a")
	if _, err := New(rootConfig); err == nil || errs.Normalize(err).Reason != "storage_roots_overlap" {
		t.Fatal("nested session root was accepted", err)
	}

	realParent := filepath.Join(t.TempDir(), "real")
	if err := os.MkdirAll(realParent, 0700); err != nil {
		t.Fatal(err)
	}
	aliasParent := filepath.Join(filepath.Dir(realParent), "alias")
	if err := os.Symlink(realParent, aliasParent); err != nil {
		t.Fatal(err)
	}
	rootConfig.RunRoot = filepath.Join(aliasParent, "configs")
	rootConfig.SessionRoot = filepath.Join(realParent, "configs", "thr_a")
	if _, err := New(rootConfig); err == nil || errs.Normalize(err).Reason != "storage_roots_overlap" {
		t.Fatal("overlap through a parent symlink was accepted", err)
	}

	root := filepath.Join(t.TempDir(), "agent-env")
	sessionRoot := filepath.Join(t.TempDir(), "private-homes")
	modelToken := "model-secret-one"
	mcpToken := "mcp-secret-one"
	issuedMCP := []MCPRequest{}
	revokedModel, revokedMCP := 0, 0
	grant := fakeGrant{baseURL: "http://127.0.0.1:40123/runs/a/v1", proto: protoChat, expires: time.Now().Add(time.Hour)}
	module := composeFixture(t, Config{
		EnvVersion: "fixed-test-env-v1", DefaultRoute: defaultRoute, Protocol: protoChat, RunRoot: root, SessionRoot: sessionRoot,
		IssueMCP: func(_ context.Context, req MCPRequest) (MCPGrant, error) {
			issuedMCP = append(issuedMCP, req)
			return MCPGrant{URL: "http://127.0.0.1:43210/mcp", AuthorizationHeader: "Bearer " + mcpToken}, nil
		},
		RevokeMCP: func(context.Context, string) error { revokedMCP++; return nil },
	}, &fakeSandbox{status: sandbox.Status{Ready: true}}, &fakeEndpoints{
		issue: func(_ context.Context, run, route, proto string) (model.Endpoint, error) {
			if run != "thr_01JC8Z4K000000000000000000" || route != defaultRoute || proto != protoChat {
				t.Fatalf("unexpected endpoint request: %q %q %q", run, route, proto)
			}
			return model.Endpoint{BaseURL: grant.baseURL, Proto: grant.proto, Token: modelToken, ExpiresAt: grant.expires}, nil
		},
		revoke: func(context.Context, string) error { revokedModel++; return nil },
	})
	req := agentenv.ComposeRequest{
		Run: "thr_01JC8Z4K000000000000000000", Identity: "agt_test_agent", Node: "node_test",
		Driver: "pi", Route: "default", Workspaces: []string{"ws_project_b", "ws_project_a"},
	}
	first, err := module.Compose(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := module.Release(context.Background(), req.Run); err != nil {
			t.Error(err)
		}
	})
	threadSpec, err := module.RuntimeSpec(ctx, req.Run, "/fixture/work", "approval-required")
	if err != nil || threadSpec.Identity != req.Identity || threadSpec.Model.Route != defaultRoute || threadSpec.Model.Model != "magpie/group/cheap" || threadSpec.Model.BaseURL != grant.baseURL || threadSpec.Model.Token != modelToken || threadSpec.Policy.Sandbox != "fixture" {
		t.Fatal("trusted runtime spec lost the issued environment binding", err)
	}
	threadSpec.MCP[0].Headers["Authorization"] = "caller mutation"
	if first.EnvVersion != "fixed-test-env-v1" || len(first.MCP) != 1 || first.MCP[0].Name != "unimi" {
		t.Fatalf("incomplete environment: %+v", first)
	}
	if len(issuedMCP) != 1 || strings.Join(issuedMCP[0].Workspaces, ",") != "ws_project_a,ws_project_b" {
		t.Fatalf("MCP scope was not canonical and exact: %+v", issuedMCP)
	}
	if first.Driver.Env[modelKeyEnv] != modelToken || first.MCP[0].Headers["Authorization"] != "Bearer "+mcpToken {
		t.Fatal("temporary credentials were not delivered to their runtime fields")
	}
	modelFile := first.Driver.Files["models.json"]
	if !strings.Contains(modelFile, `"apiKey": "$UNIMI_MODEL_API_KEY"`) || !strings.Contains(modelFile, `"api": "openai-completions"`) || strings.Contains(modelFile, modelToken) || strings.Contains(modelFile, mcpToken) {
		t.Fatal("Pi config does not use the environment token placeholder or contains a credential")
	}
	if strings.Contains(first.Hash, modelToken) || strings.Contains(first.Hash, mcpToken) || first.Hash == "" {
		t.Fatal("configuration hash is empty or contains a temporary credential")
	}
	configDir := first.Paths[0].Path
	if first.Paths[0].Mode != agentenv.PathReadWrite || first.Home == "" {
		t.Fatal("Pi config and private Home were not declared as writable paths")
	}
	skillDir := filepath.Join(filepath.Dir(configDir), "skills")
	if strings.Join(threadSpec.Skills, ",") != "unimi-run,unimi-checkpoint" || first.Paths[1].Mode != agentenv.PathReadOnly || first.Paths[1].Path != skillDir {
		t.Fatal("线程没有独立只读技能目录")
	}
	for _, id := range threadSpec.Skills {
		file := filepath.Join(skillDir, id, "SKILL.md")
		data, err := os.ReadFile(file)
		if err != nil || !strings.HasPrefix(string(data), "---\nname: "+id+"\n") || strings.Contains(string(data), modelToken) || strings.Contains(string(data), mcpToken) {
			t.Fatalf("技能 %s 内容或来源不符: %v", id, err)
		}
	}
	contents, err := os.ReadFile(filepath.Join(configDir, "models.json"))
	if err != nil || string(contents) != modelFile {
		t.Fatal("Pi model config was not materialized", err)
	}
	if info, err := os.Stat(filepath.Join(configDir, "models.json")); err != nil || info.Mode().Perm() != 0400 {
		t.Fatal("Pi config file is not read-only", err)
	}
	if info, err := os.Stat(filepath.Dir(first.Home)); err != nil || info.Mode().Perm() != 0700 {
		t.Fatal("session directory is not private", err)
	}

	first.Driver.Env[modelKeyEnv] = "caller-mutated"
	first.MCP[0].Headers["Authorization"] = "caller-mutated"
	first.Driver.Files["models.json"] = "caller-mutated"
	second, err := module.Compose(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if second.Driver.Env[modelKeyEnv] != modelToken || second.MCP[0].Headers["Authorization"] != "Bearer "+mcpToken || second.Driver.Files["models.json"] != modelFile {
		t.Fatal("caller mutation changed the cached authorization or config")
	}
	if revokedModel != 0 || revokedMCP != 0 || len(issuedMCP) != 1 {
		t.Fatal("same-run Compose did not reuse the issued environment")
	}
	changed := req
	changed.Workspaces = []string{"ws_project_c"}
	if _, err := module.Compose(ctx, changed); err == nil || errs.Normalize(err).Code != errs.Conflict {
		t.Fatal("changed run scope did not conflict", err)
	}
	state := module.runs[req.Run]
	state.endpointExpires = time.Now().Add(-time.Second)
	module.runs[req.Run] = state
	if _, err := module.Compose(ctx, req); err == nil || errs.Normalize(err).Reason != "run_endpoint_expired" {
		t.Fatal("expired run did not require an explicit end", err)
	}
	if _, err := os.Stat(filepath.Dir(first.Home)); err != nil {
		t.Fatal("expired Compose removed the existing Session directory", err)
	}
	if revokedModel != 0 || revokedMCP != 0 {
		t.Fatal("expired Compose revoked an active run", revokedModel, revokedMCP)
	}
	state.endpointExpires = time.Now().Add(time.Hour)
	module.runs[req.Run] = state
	if err := module.Release(ctx, req.Run); err != nil {
		t.Fatal(err)
	}
	if _, err := module.RuntimeSpec(ctx, req.Run, "/fixture/work", "approval-required"); err == nil {
		t.Fatal("released runtime spec remained accessible")
	}
	if revokedModel != 1 || revokedMCP != 1 {
		t.Fatal("release did not revoke both temporary capabilities", revokedModel, revokedMCP)
	}
	if _, err := os.Stat(filepath.Join(root, req.Run)); !os.IsNotExist(err) {
		t.Fatal("release left the run environment directory", err)
	}
	if _, err := os.Stat(filepath.Dir(first.Home)); err != nil {
		t.Fatal("Release removed persistent SDK Session data", err)
	}

	modelToken, mcpToken = "model-secret-two", "mcp-secret-two"
	grant.expires = time.Now().Add(2 * time.Hour)
	third, err := module.Compose(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if third.Hash != second.Hash {
		t.Fatal("hash changed when only temporary credentials changed", second.Hash, third.Hash)
	}
	if err := module.Close(ctx); err != nil {
		t.Fatal("plugin close failed", err)
	}
	if revokedModel != 1 || revokedMCP != 1 {
		t.Fatal("plugin close was mistaken for Agent completion", revokedModel, revokedMCP)
	}
	if err := module.Release(ctx, req.Run); err != nil {
		t.Fatal(err)
	}
}

func TestComposeProbeAndFailedMCPIssuanceCleanup(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "agent-env")
	sessionRoot := filepath.Join(t.TempDir(), "private-homes")
	modelRevokes, mcpRevokes := 0, 0
	backend := &fakeSandbox{status: sandbox.Status{Ready: false, Reason: "sandbox_execution_unavailable"}}
	endpoints := &fakeEndpoints{issue: func(context.Context, string, string, string) (model.Endpoint, error) {
		return model.Endpoint{BaseURL: "http://127.0.0.1:40123/runs/a/v1", Proto: protoChat, Token: "model-secret", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}, revoke: func(context.Context, string) error { modelRevokes++; return nil }}
	module := composeFixture(t, Config{
		EnvVersion: "fixed-test-env-v1", DefaultRoute: defaultRoute, Protocol: protoChat, RunRoot: root, SessionRoot: sessionRoot,
		IssueMCP: func(context.Context, MCPRequest) (MCPGrant, error) {
			return MCPGrant{URL: "http://127.0.0.1:43210/mcp", AuthorizationHeader: "Bearer mcp-secret"}, errs.New(errs.UnknownOutcome, "mcp_issue_unknown", "test")
		},
		RevokeMCP: func(context.Context, string) error {
			mcpRevokes++
			if mcpRevokes == 1 {
				return errors.New("revocation unavailable")
			}
			return nil
		},
	}, backend, endpoints)
	req := testComposeRequest()
	if _, err := module.Compose(ctx, req); err == nil || errs.Normalize(err).Reason != "sandbox_unavailable" {
		t.Fatal("unready sandbox did not block composition", err)
	}
	if endpoints.issues != 0 {
		t.Fatal("model endpoint issued before sandbox Probe passed", endpoints.issues)
	}
	backend.status.Ready = true
	if _, err := module.Compose(ctx, req); err == nil || errs.Normalize(err).Code != errs.UnknownOutcome {
		t.Fatal("failed compensation was reported as a clean failure", err)
	}
	if modelRevokes != 1 || mcpRevokes != 1 {
		t.Fatal("failed MCP issuance was not compensated", modelRevokes, mcpRevokes)
	}
	if err := module.Release(ctx, req.Run); err != nil {
		t.Fatal("release retry did not confirm cleanup", err)
	}
	if modelRevokes != 1 || mcpRevokes != 2 {
		t.Fatal("successful model revoke was needlessly repeated", modelRevokes, mcpRevokes)
	}
	if _, err := os.Stat(filepath.Join(root, req.Run)); !os.IsNotExist(err) {
		t.Fatal("confirmed release left the environment directory", err)
	}
}

func TestPiModelsFileMapsResponsesProtocol(t *testing.T) {
	data, err := piModelsFile(model.Endpoint{BaseURL: "http://127.0.0.1:40123/runs/a/v1", Proto: protoResponses}, defaultRoute)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, `"api": "openai-responses"`) || !strings.Contains(text, `"id": "group/cheap"`) || !strings.Contains(text, `"high": "high"`) {
		t.Fatal("responses protocol mapping is incomplete", text)
	}
}

func TestComposeCarriesOneConfiguredRouteIntoPiSelection(t *testing.T) {
	ctx := context.Background()
	run := "thr_01JC8Z4K000000000000000000"
	route := "group/test"
	root := filepath.Join(t.TempDir(), "agent-env")
	sessionRoot := filepath.Join(t.TempDir(), "private-homes")
	module := composeFixture(t, Config{
		EnvVersion: "fixed-test-env-v1", DefaultRoute: defaultRoute, Protocol: protoResponses,
		RunRoot: root, SessionRoot: sessionRoot,
		IssueMCP: func(context.Context, MCPRequest) (MCPGrant, error) {
			return MCPGrant{URL: "http://127.0.0.1:43210/mcp", AuthorizationHeader: "Bearer mcp-fixture"}, nil
		},
		RevokeMCP: func(context.Context, string) error { return nil },
	}, &fakeSandbox{status: sandbox.Status{Ready: true}}, &fakeEndpoints{
		issue: func(_ context.Context, gotRun, gotRoute, gotProto string) (model.Endpoint, error) {
			if gotRun != run || gotRoute != route || gotProto != protoResponses {
				t.Fatalf("unexpected single-source model request: %q %q %q", gotRun, gotRoute, gotProto)
			}
			return model.Endpoint{BaseURL: "http://127.0.0.1:40123/runs/a/v1", Proto: protoResponses, Token: "model-secret", ExpiresAt: time.Now().Add(time.Hour)}, nil
		},
		revoke: func(context.Context, string) error { return nil },
	})
	req := testComposeRequest()
	req.Run, req.Route = run, route
	spec, err := module.Compose(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = module.Release(context.Background(), run) })
	if spec.Driver.Env["UNIMI_MODEL_ID"] != route || spec.Driver.Env["UNIMI_MODEL_ROUTE"] != route || spec.Driver.Env["UNIMI_MODEL_PROTO"] != protoResponses {
		t.Fatalf("model selection did not carry the configured route: %#v", spec.Driver.Env)
	}
	if !strings.Contains(spec.Driver.Files["models.json"], `"id": "group/test"`) {
		t.Fatalf("models.json did not use the configured route: %s", spec.Driver.Files["models.json"])
	}
	threadSpec, err := module.RuntimeSpec(ctx, run, "/fixture/work", "approval-required")
	if err != nil || threadSpec.Model.Route != route || threadSpec.Model.Model != "magpie/"+route {
		t.Fatalf("runtime model selection did not carry the configured route: %+v %v", threadSpec.Model, err)
	}
}

type fakeSandbox struct {
	status sandbox.Status
	probes int
}

func (f *fakeSandbox) Kind() string { return "fixture" }
func (f *fakeSandbox) Probe(context.Context) (sandbox.Status, error) {
	f.probes++
	return f.status, nil
}
func (*fakeSandbox) Create(context.Context, sandbox.Spec) (sandbox.Handle, error) {
	return sandbox.Handle{}, errs.New(errs.Unavailable, "test_only", "test")
}
func (*fakeSandbox) Start(context.Context, sandbox.Handle, []string, map[string]string) (sandbox.ProcRef, error) {
	return sandbox.ProcRef{}, errs.New(errs.Unavailable, "test_only", "test")
}
func (*fakeSandbox) Stop(context.Context, sandbox.Handle, time.Duration) error {
	return errs.New(errs.Unavailable, "test_only", "test")
}
func (*fakeSandbox) Inspect(context.Context, sandbox.Handle) (sandbox.Observed, error) {
	return sandbox.Observed{}, errs.New(errs.Unavailable, "test_only", "test")
}

type fakeEndpoints struct {
	issues int
	issue  func(context.Context, string, string, string) (model.Endpoint, error)
	revoke func(context.Context, string) error
}

func (f *fakeEndpoints) Catalog(context.Context) ([]model.Route, error) { return nil, nil }
func (f *fakeEndpoints) Issue(ctx context.Context, run, route, proto string) (model.Endpoint, error) {
	f.issues++
	return f.issue(ctx, run, route, proto)
}
func (f *fakeEndpoints) Revoke(ctx context.Context, run string) error { return f.revoke(ctx, run) }
func (*fakeEndpoints) Served(context.Context, string, time.Time) ([]model.ServedRecord, error) {
	return nil, errs.New(errs.Unavailable, "test_only", "test")
}

type fakeGrant struct {
	baseURL string
	proto   string
	expires time.Time
}

func composeFixture(t *testing.T, config Config, backend sandbox.Backend, endpoints model.Endpoints) *Module {
	t.Helper()
	module, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	module.backend = backend
	module.endpoints = endpoints
	return module
}

func testComposeRequest() agentenv.ComposeRequest {
	return agentenv.ComposeRequest{
		Run: "thr_01JC8Z4K000000000000000000", Identity: "agt_test_agent", Node: "node_test",
		Driver: "pi", Route: defaultRoute, Workspaces: []string{"ws_project_a"},
	}
}

func TestRecoverLeasesAfterCoreRestartRevokesAndRemovesMetadata(t *testing.T) {
	runRoot := filepath.Join(t.TempDir(), "runs")
	if err := os.MkdirAll(filepath.Join(runRoot, "thr_01JC8Z4K000000000000000000"), 0700); err != nil {
		t.Fatal(err)
	}
	run := "thr_01JC8Z4K000000000000000000"
	record := leaseRecord{Run: run, Identity: "agt_test_agent", ModelActive: true, MCPActive: true}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runRoot, run, "lease.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	modelRevoked, mcpRevoked := 0, 0
	module := &Module{
		config:    Config{RunRoot: runRoot, RevokeMCP: func(context.Context, string) error { mcpRevoked++; return nil }},
		endpoints: &fakeEndpoints{revoke: func(context.Context, string) error { modelRevoked++; return nil }},
	}
	if err := module.recoverLeases(context.Background()); err != nil {
		t.Fatal(err)
	}
	if modelRevoked != 1 || mcpRevoked != 1 {
		t.Fatalf("leases were not revoked exactly once: model=%d mcp=%d", modelRevoked, mcpRevoked)
	}
	if _, err := os.Stat(filepath.Join(runRoot, run)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovered lease directory remains: %v", err)
	}
}

func TestProbePathsReadyForSandbox(t *testing.T) {
	root := t.TempDir()
	spec, cleanup, err := PrepareProbeEnvironment(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range spec.Paths {
		if info, err := os.Stat(path.Path); err != nil || !info.IsDir() {
			t.Fatalf("沙箱预检挂载目录缺失 %q: %v", path.Path, err)
		}
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("预检技能和配置目录未清理", err)
	}
}
