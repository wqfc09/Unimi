package registry_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/reviewer"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
	"github.com/wqfc09/unimi/core/core/registry"
)

type catalogFixture struct {
	fixture
	caps []host.Capability
}

func (f *catalogFixture) Capabilities() []host.Capability { return f.caps }

func TestPluginCatalogIsDeterministicAndOmitsSecretReferences(t *testing.T) {
	ctx, _, _, r := runtime(t, registry.Options{})
	a := &catalogFixture{
		fixture: *newFixture("zeta"),
		caps:    []host.Capability{{Name: "base", Ready: true, Fix: &op.Suggestion{Op: "plugin.fix", Args: map[string]any{"attempt": 1}}}},
	}
	a.m.Label = "Zeta"
	a.m.Category = manifest.CategoryRuntime
	a.m.Tier = manifest.TierL3
	a.m.Operations = []string{"zeta.run"}
	a.provision = func(h host.Host) error { return h.RegisterOp(def("zeta.run")) }
	b := newFixture("alpha")
	b.m.Category = manifest.CategoryUtility
	b.m.Tier = manifest.TierL3
	if err := r.Load(ctx, a, b); err != nil {
		t.Fatal(err)
	}
	views := r.PluginCatalog()
	if len(views) != 2 || views[0].ID != "alpha" || views[1].ID != "zeta" {
		t.Fatalf("catalog order: %+v", views)
	}
	if views[1].State != "ready" || len(views[1].Capabilities) != 1 || !views[1].Capabilities[0].Ready {
		t.Fatalf("catalog readiness: %+v", views[1])
	}
	wire, err := json.Marshal(views)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "secret_refs") {
		t.Fatalf("catalog exposed secret references: %s", wire)
	}
	views[1].Capabilities[0].Name = "changed"
	views[1].Capabilities[0].Fix.Args["attempt"] = 2
	if r.PluginCatalog()[1].Capabilities[0].Name == "changed" {
		t.Fatal("catalog capability slice aliases registry state")
	}
	if r.PluginCatalog()[1].Capabilities[0].Fix.Args["attempt"] != 1 {
		t.Fatal("catalog capability fix aliases registry state")
	}
}

func TestCompositionGraphProjectsDependenciesAndSharedContributions(t *testing.T) {
	ctx, _, _, r := runtime(t, registry.Options{RoleProviders: map[string]string{reviewer.Role: "provider", secret.Role: "secret-backend"}})
	providerPlugin := provider("provider")
	providerPlugin.m.SecretRefs = []string{"secret://provider/client"}
	providerPlugin.m.Optional = map[string]string{secret.Role: secret.Version}
	providerPlugin.m.External = &manifest.ExternalConfig{Command: []string{"untrusted-helper", "--token"}, Transport: "stdio"}
	providerPlugin.m.Operations = []string{"provider.hook"}
	providerPlugin.m.Contributes = map[string][]string{string(manifest.ContributionFrontend): {"provider.hook"}}
	providerPlugin.provision = func(h host.Host) error {
		if err := h.ProvideRole(reviewer.Role, reviewerFixture{}); err != nil {
			return err
		}
		hook := def("provider.hook")
		hook.Visibility = op.VisInternal
		return h.RegisterOp(hook)
	}
	other := &contributionFixture{m: manifest.Manifest{
		ID: "other", Version: manifest.ContractMajor + ".0.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin,
		Operations:  []string{"other.hook"},
		Contributes: map[string][]string{string(manifest.ContributionFrontend): {"other.hook"}},
	}}
	if err := r.Load(ctx, secretProvider("secret-backend", &secretFixture{}), providerPlugin, other); err != nil {
		t.Fatal(err)
	}
	graph := r.CompositionGraph()
	if graph.GraphVersion == "" || len(graph.Nodes) != 5 {
		t.Fatalf("unexpected graph nodes/version: %+v", graph)
	}
	if graph.Nodes[0].ID != "other" && graph.Nodes[0].ID != "plugin:other" {
		t.Fatalf("nodes are not deterministic: %+v", graph.Nodes)
	}
	var foundRole bool
	for _, node := range graph.Nodes {
		if node.ID == "role:"+reviewer.Role+"@1" {
			foundRole = true
			if node.Provider != "provider" {
				t.Fatalf("role provider not projected: %+v", node)
			}
		}
	}
	if !foundRole {
		t.Fatalf("role node missing: %+v", graph.Nodes)
	}
	if len(graph.Contributions[string(manifest.ContributionFrontend)]) != 2 {
		t.Fatalf("shared frontend contributions missing: %+v", graph.Contributions)
	}
	if graph.Contributions[string(manifest.ContributionFrontend)][0].PluginID != "other" {
		t.Fatalf("contribution order is not deterministic: %+v", graph.Contributions)
	}
	first := graph.GraphVersion
	if second := r.CompositionGraph().GraphVersion; first != second {
		t.Fatalf("graph version is not stable: %q != %q", first, second)
	}
	wire, err := json.Marshal(graph)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "secret://") || strings.Contains(string(wire), "secret_refs") || strings.Contains(string(wire), "untrusted-helper") || strings.Contains(string(wire), "command") {
		t.Fatalf("composition graph leaked private manifest fields: %s", wire)
	}
	ctx2, _, _, r2 := runtime(t, registry.Options{RoleProviders: map[string]string{reviewer.Role: "provider", secret.Role: "secret-backend"}})
	if err := r2.Load(ctx2, secretProvider("secret-backend", &secretFixture{}), providerPlugin, other); err != nil {
		t.Fatal(err)
	}
	if second := r2.CompositionGraph().GraphVersion; first != second {
		t.Fatalf("same fixture produced different graph versions: %q != %q", first, second)
	}
}

func TestCompositionGraphProjectsUIContributionsWithoutSecrets(t *testing.T) {
	ctx, _, _, r := runtime(t, registry.Options{})
	ui := newFixture("dashboard")
	ui.m.UI = &manifest.UIManifest{Contributions: []manifest.UIContribution{{
		ID: "dashboard.page", Extension: "ui.page", Owner: "dashboard", Provider: "dashboard",
		Entry: "ui/dashboard.js", Requires: []string{"capability:files"}, Conflicts: []string{"legacy.page"},
		Metadata: map[string]string{"label": "Files"},
	}}}
	if err := r.Load(ctx, ui); err != nil {
		t.Fatal(err)
	}
	graph := r.CompositionGraph()
	if len(graph.UI) != 1 || graph.UI[0].ID != "dashboard.page" || graph.UI[0].Entry != "ui/dashboard.js" {
		t.Fatalf("UI contribution missing: %+v", graph.UI)
	}
	if len(graph.Nodes) != 2 || graph.Nodes[0].Kind != "plugin" || graph.Nodes[1].Kind != "ui" {
		t.Fatalf("UI graph node missing: %+v", graph.Nodes)
	}
	wire, err := json.Marshal(graph)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "secret://") || strings.Contains(string(wire), "command") {
		t.Fatalf("UI graph leaked private fields: %s", wire)
	}
	graph.UI[0].Metadata["label"] = "changed"
	if r.CompositionGraph().UI[0].Metadata["label"] != "Files" {
		t.Fatal("UI metadata aliases registry state")
	}
}
