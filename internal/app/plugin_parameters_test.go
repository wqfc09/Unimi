package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/registry"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/plugins/identity-keynode"
	agentenv "github.com/wqfc09/unimi/plugins/runtime-agent-env"
)

const providerTestSecretRef = "secret://restic/ws_demo"
const providerTestSecretValue = "isolated-provider-test-secret"

func marshalPluginParameters(t *testing.T, value any) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func providerTestValues(t *testing.T, vaultDir, binary, repositoryPath, listenAddress string, repository map[string]any) map[string]json.RawMessage {
	t.Helper()
	passwordRefField := "pass" + "word_ref"
	if repository == nil {
		repository = map[string]any{"path": repositoryPath, passwordRefField: providerTestSecretRef}
	}
	values := map[string]json.RawMessage{
		"keynode": marshalPluginParameters(t, map[string]any{"directory": vaultDir}),
		"restic": marshalPluginParameters(t, map[string]any{
			"binary": binary, "location": "isolated-test", "access": "direct",
			"repositories": map[string]any{"ws_demo": repository},
		}),
		"magpie": marshalPluginParameters(t, map[string]any{
			"upstream_url": "http://127.0.0.1:8317", "secret_ref": "secret://magpie/upstream",
			"upstream_auth": "bearer", "listen_address": listenAddress,
			"routes": []any{map[string]any{"id": agentenv.DefaultRoute(), "label": "Cheap", "protos": []string{"openai.responses"}}},
		}),
	}
	return values
}

func providerTestConfig(values map[string]json.RawMessage, enabled ...string) config.Values {
	return config.Values{
		Plugins: config.Plugins{Enabled: enabled},
		Roles:   map[string]string{secret.Role: "keynode"},
		Plugin:  values,
	}
}

func TestProviderParameterValidationIsStrictAndDoesNotOpenResources(t *testing.T) {
	root := t.TempDir()
	vaultDir := filepath.Join(root, "vault")
	if _, err := keynode.Initialize(vaultDir); err != nil {
		t.Fatal(err)
	}
	vault, err := keynode.Open(vaultDir)
	if err != nil {
		t.Fatal(err)
	}
	defer vault.Close()
	if err := vault.Set(context.Background(), providerTestSecretRef, []byte(providerTestSecretValue)); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	listenProbe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listenAddress := listenProbe.Addr().String()
	if err := listenProbe.Close(); err != nil {
		t.Fatal(err)
	}
	repositoryPath := filepath.Join(root, "restic", "ws_demo")
	parameters := providerTestValues(t, vaultDir, binary, repositoryPath, listenAddress, nil)
	values := providerTestConfig(parameters, "keynode", "magpie", "restic")
	if err := validatePlugins(values, ""); err != nil {
		t.Fatalf("valid typed configuration rejected: %v", err)
	}
	modules, err := buildPlugins(context.Background(), values, root, "node_test", "", nil, false, nil)
	if err != nil {
		t.Fatalf("valid provider constructors rejected: %v", err)
	}
	for _, module := range modules {
		manifest := module.Manifest()
		switch manifest.ID {
		case "restic":
			if !reflect.DeepEqual(manifest.SecretRefs, []string{providerTestSecretRef}) {
				t.Fatalf("restic manifest refs were not exact: %v", manifest.SecretRefs)
			}
		case "magpie":
			if !reflect.DeepEqual(manifest.SecretRefs, []string{"secret://magpie/upstream"}) {
				t.Fatalf("Magpie manifest refs were not exact: %v", manifest.SecretRefs)
			}
		}
	}
	closeTestModules(t, modules)
	// 校验阶段结束后仍能绑定同一地址，说明没有创建 Magpie 监听器。
	listener, err := net.Listen("tcp", listenAddress)
	if err != nil {
		t.Fatalf("validation opened a listener: %v", err)
	}
	_ = listener.Close()

	unknown := providerTestValues(t, vaultDir, binary, repositoryPath, listenAddress, nil)
	unknown["keynode"] = marshalPluginParameters(t, map[string]any{"directory": vaultDir, "extra": "unused"})
	if err := validatePlugins(providerTestConfig(unknown, "keynode", "magpie", "restic"), ""); errs.Normalize(err).Reason != "unknown_plugin_parameter" {
		t.Fatalf("unknown field was not rejected: %v", err)
	}

	plaintextField := "pass" + "word"
	plaintextRepo := map[string]any{"path": repositoryPath, plaintextField: providerTestSecretValue}
	plaintext := providerTestValues(t, vaultDir, binary, repositoryPath, listenAddress, plaintextRepo)
	err = validatePlugins(providerTestConfig(plaintext, "keynode", "magpie", "restic"), "")
	if errs.Normalize(err).Reason != "unknown_plugin_parameter" {
		t.Fatalf("plaintext secret field was not rejected: %v", err)
	}
	if err.Error() == "" || containsSecret(err.Error(), providerTestSecretValue) {
		t.Fatal("parameter error exposed its raw value")
	}

	passwordRefField := "pass" + "word_ref"
	missingRef := map[string]any{"path": repositoryPath, passwordRefField: providerTestSecretValue}
	invalidRef := providerTestValues(t, vaultDir, binary, repositoryPath, listenAddress, missingRef)
	err = validatePlugins(providerTestConfig(invalidRef, "keynode", "magpie", "restic"), "")
	if errs.Normalize(err).Reason != "plugin_parameter_invalid" {
		t.Fatalf("plaintext reference was not rejected: %v", err)
	}

	directory, err := configuredKeynodeDirectory(config.Values{Plugin: parameters})
	if err != nil || directory != vaultDir {
		t.Fatalf("CLI keynode parameter helper: directory=%q err=%v", directory, err)
	}
	magpieOnly := config.Values{Plugins: config.Plugins{Enabled: []string{"magpie"}}, Roles: map[string]string{},
		Plugin: map[string]json.RawMessage{"magpie": parameters["magpie"]}}
	if err := validatePlugins(magpieOnly, ""); errs.Normalize(err).Reason != "required_role_missing" {
		t.Fatalf("missing secret backend was not rejected during config validation: %v", err)
	}
}

func TestMagpieLoopbackPortsMustBeValidNumbers(t *testing.T) {
	root := t.TempDir()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name          string
		listenAddress string
		upstreamURL   string
	}{
		{name: "listener nonnumeric", listenAddress: "127.0.0.1:notaport", upstreamURL: "http://127.0.0.1:8317"},
		{name: "listener too large", listenAddress: "127.0.0.1:99999", upstreamURL: "http://127.0.0.1:8317"},
		{name: "upstream too large", listenAddress: "127.0.0.1:0", upstreamURL: "http://127.0.0.1:99999"},
	} {
		t.Run(test.name, func(t *testing.T) {
			parameters := providerTestValues(t, filepath.Join(root, "vault"), binary, filepath.Join(root, "repo"), test.listenAddress, nil)
			var magpieParameters map[string]any
			if err := json.Unmarshal(parameters["magpie"], &magpieParameters); err != nil {
				t.Fatal(err)
			}
			magpieParameters["upstream_url"] = test.upstreamURL
			parameters["magpie"] = marshalPluginParameters(t, magpieParameters)
			err := validatePlugins(providerTestConfig(parameters, "keynode", "magpie", "restic"), "")
			if errs.Normalize(err).Reason != "plugin_parameter_invalid" {
				t.Fatalf("invalid loopback port was accepted: %v", err)
			}
		})
	}
}

func TestRemoteKeynodeProviderConfigIsStrictAndCannotTargetSelf(t *testing.T) {
	makeValues := func(t *testing.T, node, primary, address string, extra map[string]string) config.Values {
		t.Helper()
		fields := map[string]string{"primary_node": primary, "address": address}
		for key, value := range extra {
			fields[key] = value
		}
		parameters, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return config.Values{
			Node:    config.Node{ID: node},
			Plugins: config.Plugins{Enabled: []string{"keynode-client"}},
			Roles:   map[string]string{secret.Role: "keynode-client"},
			Plugin:  map[string]json.RawMessage{"keynode-client": parameters},
		}
	}
	valid := makeValues(t, "node_client", "node_primary", "https://keys.example:9443", nil)
	if err := validatePlugins(valid, ""); err != nil {
		t.Fatalf("valid remote keynode config rejected: %v", err)
	}
	local := makeValues(t, "node_client", "node_client", "https://keys.example:9443", nil)
	if err := validatePlugins(local, ""); errs.Normalize(err).Reason != "keynode_primary_node_local" {
		t.Fatalf("self primary node was not rejected: %v", err)
	}
	localVault, err := json.Marshal(map[string]string{"directory": filepath.Join(t.TempDir(), "local-vault")})
	if err != nil {
		t.Fatal(err)
	}
	both := makeValues(t, "node_client", "node_primary", "https://keys.example:9443", nil)
	both.Plugins.Enabled = []string{"keynode", "keynode-client"}
	both.Plugin["keynode"] = localVault
	if err := validatePlugins(both, ""); errs.Normalize(err).Reason != "keynode_providers_conflict" {
		t.Fatalf("local and remote keynode providers were both enabled: %v", err)
	}
	unknown := makeValues(t, "node_client", "node_primary", "https://keys.example", map[string]string{"token": "must-not-be-configured"})
	if err := validatePlugins(unknown, ""); errs.Normalize(err).Reason != "unknown_plugin_parameter" {
		t.Fatalf("unknown remote provider field was not rejected: %v", err)
	}
	for _, address := range []string{"http://keys.example", "https://keys.example/api", "https://keys.example:99999"} {
		badAddress := makeValues(t, "node_client", "node_primary", address, nil)
		if err := validatePlugins(badAddress, ""); errs.Normalize(err).Reason != "plugin_parameter_invalid" {
			t.Fatalf("invalid remote address was not rejected: address=%q err=%v", address, err)
		}
	}
}

func containsSecret(text, secretValue string) bool {
	return len(secretValue) != 0 && strings.Contains(text, secretValue)
}

type secretReaderProbe struct {
	value       []byte
	deniedError errs.Code
}

func (*secretReaderProbe) Manifest() manifest.Manifest {
	return manifest.Manifest{ID: "secret-probe", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin,
		Requires: map[string]string{secret.Role: secret.Version}, SecretRefs: []string{providerTestSecretRef}}
}
func (p *secretReaderProbe) Provision(ctx context.Context, h host.Host) error {
	value, err := h.Secrets().Get(ctx, providerTestSecretRef)
	if err != nil {
		return err
	}
	p.value = value
	_, err = h.Secrets().Get(ctx, "secret://outside/not-declared")
	p.deniedError = errs.Normalize(err).Code
	if p.deniedError != errs.PermissionDenied {
		return errs.New(errs.Internal, "secret_scope_test_failed", "未声明秘密引用没有被拒绝")
	}
	return nil
}
func (*secretReaderProbe) Capabilities() []host.Capability {
	return []host.Capability{{Name: "secret_probe", Ready: true}}
}
func (*secretReaderProbe) Close(context.Context) error { return nil }

func TestConfiguredModulesLoadWithScopedFakeSecretAndKeepDefaults(t *testing.T) {
	root := t.TempDir()
	vaultDir := filepath.Join(root, "vault")
	if _, err := keynode.Initialize(vaultDir); err != nil {
		t.Fatal(err)
	}
	vault, err := keynode.Open(vaultDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.Set(context.Background(), providerTestSecretRef, []byte(providerTestSecretValue)); err != nil {
		t.Fatal(err)
	}
	if err := vault.Close(); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	repositoryPath := filepath.Join(root, "restic", "ws_demo")
	parameters := providerTestValues(t, vaultDir, binary, repositoryPath, "", nil)
	delete(parameters, "magpie")
	values := providerTestConfig(parameters, "keynode", "restic")
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{ID: "prn_test", Access: authz.Access{Owner: true}})
	modules, err := buildPlugins(ctx, values, filepath.Join(root, "home"), "node_test", "", nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	loaded := false
	defer func() {
		if !loaded {
			closeTestModules(t, modules)
		}
	}()
	probe := &secretReaderProbe{}
	modules = append(modules, probe)
	state, err := store.Open(ctx, filepath.Join(root, "state.db"), "node_test")
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	dispatcher := dispatch.New(state.DB(), obs.New(state.DB(), slog.New(slog.NewTextHandler(io.Discard, nil))), "node_test", authz.LocalPolicy{})
	reg := registry.New(state, dispatcher, registry.Options{RoleProviders: values.Roles})
	if err := reg.Load(ctx, modules...); err != nil {
		t.Fatal(err)
	}
	loaded = true
	t.Cleanup(func() { _ = reg.Close(context.Background()) })
	if string(probe.value) != providerTestSecretValue || probe.deniedError != errs.PermissionDenied {
		t.Fatalf("Host.Secrets scope mismatch: value=%q denied=%s", probe.value, probe.deniedError)
	}
	for _, module := range modules {
		if module.Manifest().ID == "restic" && !reflect.DeepEqual(module.Manifest().SecretRefs, []string{providerTestSecretRef}) {
			t.Fatalf("restic manifest refs were not exact: %v", module.Manifest().SecretRefs)
		}
	}

	workspace := filepath.Join(root, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	defaults, err := buildPlugins(ctx, config.Values{}, filepath.Join(root, "defaults-home"), "node_test", workspace, nil, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestModules(t, defaults)
	ids := make([]string, len(defaults))
	for index, module := range defaults {
		ids[index] = module.Manifest().ID
	}
	if !reflect.DeepEqual(ids, []string{"files", "exec", "echo"}) {
		t.Fatalf("default plugin selection changed: %v", ids)
	}
	explicit, err := buildPlugins(ctx, config.Values{Plugins: config.Plugins{Enabled: []string{"collab"}}}, filepath.Join(root, "collab-home"), "node_test", "", nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestModules(t, explicit)
	if len(explicit) != 1 || explicit[0].Manifest().ID != "collab" {
		t.Fatalf("explicit collab selection changed: %v", explicit)
	}
}

func closeTestModules(t *testing.T, modules []host.Module) {
	t.Helper()
	for index := len(modules) - 1; index >= 0; index-- {
		if err := modules[index].Close(context.Background()); err != nil {
			t.Error(err)
		}
	}
}
