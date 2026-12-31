package cloud

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

type testHost struct {
	host.Host
	ops map[string]op.Def
}

func (h testHost) RegisterOp(d op.Def) error               { h.ops[d.Name] = d; return nil }
func (testHost) Principal(context.Context) (string, error) { return "owner", nil }

type testInput struct{ ID, Command string }

func (in testInput) BindingID() string { return in.ID }
func (testHost) Call(_ context.Context, req op.Request) op.Result {
	if req.Name == "tools.search" {
		return op.Result{Data: []op.Description{{Name: "env.read"}, {Name: "env.ssh"}, {Name: "sample.echo", Mode: op.ModeSync}}}
	}
	if req.Name == "sample.echo" {
		return op.Result{Data: string(req.Args)}
	}
	panic(req.Name)
}

func fixture() Binding {
	return Binding{ID: "lab", Client: "oauth:gemini", Node: "node_lab", Workspace: "ws_lab"}
}

func TestBindingValidation(t *testing.T) {
	b := fixture()
	if err := (Config{Bindings: []Binding{b, b}}).Validate(); err == nil {
		t.Fatal("duplicate binding")
	}
	for _, change := range []func(*Binding){
		func(b *Binding) { b.PlaywrightNode = "/node"; b.PlaywrightModule = "/browser.mjs" },
		func(b *Binding) { b.Client = "oauth:*" },
		func(b *Binding) { b.Client = "oauth:" },
		func(b *Binding) { b.Client = "cli_broken" },
		func(b *Binding) { b.Node = b.Workspace },
		func(b *Binding) { b.Workspace = b.Node },
		func(b *Binding) { b.SSHUser = "worker"; b.IdentityFile = "relative"; b.HostPublicKeyFile = "/host" },
		func(b *Binding) { b.HostPublicKeyFile = "/host" },
	} {
		invalid := b
		change(&invalid)
		if err := (Config{Bindings: []Binding{invalid}}).Validate(); err == nil {
			t.Fatalf("accepted %+v", invalid)
		}
	}
}

func TestCloudAuthorization(t *testing.T) {
	ctx := context.Background()
	a, b := fixture(), fixture()
	b.ID, b.Client, b.SSHUser, b.IdentityFile, b.HostPublicKeyFile = "other", string(ids.NewClient()), "worker", "/private", "/host"
	h := testHost{ops: map[string]op.Def{}}
	client := a.Client
	calls := 0
	var hooks []string
	m := Module{Config: Config{Bindings: []Binding{a, b}}, Caller: func(context.Context) string { return client },
		Review: func(_ context.Context, _ Binding, _ string, _ any) error { hooks = append(hooks, "review"); return nil },
		Sandbox: func(next Executor) Executor {
			return func(ctx context.Context, b Binding, name string, args any) (any, error) {
				hooks = append(hooks, "sandbox")
				return next(ctx, b, name, args)
			}
		},
		Execute: func(_ context.Context, binding Binding, name string, args any) (any, error) {
			calls++
			if binding != b || name != "env.ssh" || args.(testInput).Command != "pwd" {
				t.Fatalf("unexpected %v %s %v", binding, name, args)
			}
			return "ok", nil
		}}
	if err := m.Provision(ctx, h); err != nil {
		t.Fatal(err)
	}
	if err := m.Compose(map[string]manifest.AgentManifest{ID: *m.Manifest().Agent, "sample": {Tools: []manifest.AgentTool{
		{Operation: "env.read", Category: "files", Batch: true}, {Operation: "env.write", Category: "files"}, {Operation: "env.ssh", Category: "ssh", Requires: "ssh"}, {Operation: "env.sftp", Category: "ssh", Requires: "ssh"}, {Operation: "env.playwright", Category: "browser", Requires: "playwright"}, {Operation: "sample.echo", Category: "sample", Exposure: "search"},
	}}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.BatchTool(ctx, "lab", "env_read"); ok || m.ExternalName("env_read") != "files_read" {
		t.Fatal("legacy alias escaped into new batch inputs")
	}
	if !m.HasClient(client) || !m.Allows(client, "env.write") || m.Allows(client, "env.sftp") || m.Allows(client, "env.set") || !m.Allows(b.Client, "env.ssh") || m.Allows(b.Client, "env.playwright") {
		t.Fatal("unexpected discovery")
	}
	call := func(name string, args any, allowed bool) any {
		t.Helper()
		var result any
		var err error
		if def, ok := h.ops[name]; ok {
			result, err = def.Handler(ctx, args, nil)
		} else {
			result, err = m.Dispatch(ctx, name, args.(host.BoundInput))
		}
		if (err == nil) != allowed {
			t.Fatalf("%s %s: result %v error %v", client, name, result, err)
		}
		return result
	}
	call("env.status", StatusInput{}, false)
	call("env.set", SetInput{ID: a.ID, Enabled: true}, false)
	call("env.read", testInput{ID: a.ID}, false)
	view := call("env.context", ContextInput{}, true)
	raw, err := json.Marshal(view)
	if err != nil || strings.Contains(string(raw), b.ID) || strings.Contains(string(raw), "ssh_exec") || !strings.Contains(string(raw), "files_read") || !strings.Contains(string(raw), a.Client) {
		t.Fatalf("context %s: %v", raw, err)
	}
	client = ""
	call("env.set", SetInput{ID: a.ID, Enabled: true}, true)
	status := call("env.set", SetInput{ID: b.ID, Enabled: true}, true)
	raw, err = json.Marshal(status)
	if err != nil || !strings.Contains(string(raw), "ssh_exec") || strings.Contains(string(raw), b.IdentityFile) || strings.Contains(string(raw), b.SSHUser) {
		t.Fatalf("status %s: %v", raw, err)
	}
	client = a.Client
	if out := call("env.invoke", InvokeInput{ID: a.ID, Tool: "sample_echo"}, true); out != `{"id":"lab"}` {
		t.Fatal(out)
	}
	call("env.invoke", InvokeInput{ID: a.ID, Tool: "sample_echo", Args: map[string]any{"ID": b.ID}}, false)
	call("env.invoke", InvokeInput{ID: a.ID, Tool: "files_read"}, false)
	call("env.ssh", testInput{ID: a.ID}, false)
	ssh := testInput{ID: b.ID, Command: "pwd"}
	call("env.ssh", ssh, false)
	client = b.Client
	call("env.ssh", ssh, true)
	old, _, err := m.Resolve(ctx, b.ID, "env.ssh")
	if err != nil {
		t.Fatal(err)
	}
	client = ""
	call("env.set", SetInput{ID: b.ID}, true)
	client = b.Client
	call("env.ssh", ssh, false)
	client = ""
	call("env.set", SetInput{ID: b.ID, Enabled: true}, true)
	client = b.Client
	if _, err := m.Dispatch(old, "env.ssh", ssh); err == nil {
		t.Fatal("重新授权后旧任务恢复了执行权限")
	}
	if err := m.Provision(ctx, h); err != nil {
		t.Fatal(err)
	}
	client = a.Client
	call("env.read", testInput{ID: a.ID}, false)
	if calls != 1 || strings.Join(hooks, ",") != "review,sandbox" {
		t.Fatalf("executed %d, hooks %v", calls, hooks)
	}
}

func TestAdapterSelection(t *testing.T) {
	b := fixture()
	for _, change := range []func(*Binding){
		func(b *Binding) { b.Adapter = "bogus" },
		func(b *Binding) { b.AllowLinks = true },
		func(b *Binding) { b.AllowLinks = true; b.Adapter = GeminiApp },
	} {
		bad := b
		change(&bad)
		if (Config{Bindings: []Binding{bad}}).Validate() == nil {
			t.Fatal("accepted invalid adapter configuration")
		}
	}
	if mode, err := b.ImageMode(""); mode != "original" || err != nil {
		t.Fatal(mode, err)
	}
	if _, err := b.ImageMode("link"); err == nil {
		t.Fatal("unapproved link")
	}
	b.Adapter = GeminiApp
	b.AllowLinks = true
	b.CUA = true
	b.SSHUser, b.IdentityFile, b.HostPublicKeyFile = "worker", "/private", "/host"
	m := Module{Config: Config{Bindings: []Binding{b}}}
	if m.Config.Validate() != nil || m.Instructions(b.Client) == "" || m.Instructions("another") != "" {
		t.Fatal("incorrect client policy")
	}
	if mode, err := b.ImageMode("auto"); mode != "link" || err != nil {
		t.Fatal(mode, err)
	}
}

func TestComposedNameCollision(t *testing.T) {
	var m Module
	providers := map[string]manifest.AgentManifest{
		"a": {Tools: []manifest.AgentTool{{Operation: "a.read", Category: "files"}}},
		"b": {Tools: []manifest.AgentTool{{Operation: "b.read", Category: "files"}}},
	}
	if m.Compose(providers) == nil || len(m.tools) != 0 {
		t.Fatal("published duplicate files_read")
	}
}

func TestOpenAISharedPlugin(t *testing.T) {
	b := fixture()
	b.Adapter, b.Client = OpenAI, "oauth:chatgpt"
	b.CUA, b.SSHUser, b.IdentityFile, b.HostPublicKeyFile = true, "worker", "/private", "/host"
	m := Module{Config: Config{Bindings: []Binding{b}}}
	if err := m.Config.Validate(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.Instructions(b.Client), "work_status") || m.Instructions("oauth:other") != "" {
		t.Fatal("unexpected shared plugin instructions")
	}
	for request, want := range map[string]string{"": "jpeg", "auto": "jpeg", "original": "original", "base64": "base64"} {
		if mode, err := b.ImageMode(request); err != nil || mode != want {
			t.Fatalf("%q: %q, %v", request, mode, err)
		}
	}
	if _, err := b.ImageMode("link"); err == nil {
		t.Fatal("unexpected public link")
	}
	b.AllowLinks = true
	if (Config{Bindings: []Binding{b}}).Validate() == nil {
		t.Fatal("accepted public links")
	}
	b.Adapter, b.ID = GeminiApp, "second"
	m.Config.Bindings = append(m.Config.Bindings, b)
	if m.Instructions(b.Client) != instructions {
		t.Fatal("mixed profiles must only share common instructions")
	}
}
