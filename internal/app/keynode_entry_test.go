package app

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/wqfc09/unimi/core/contract/errs"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/roles/secret"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/authz/nodekey"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/registry"
	"github.com/wqfc09/unimi/core/core/resource/peer"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/plugins/identity-keynode"
)

func TestKeynodeAppLocalManagementAndPairedRead(t *testing.T) {
	ctx := context.Background()
	address := pairingAddress(t)
	f := setupNodeEntry(t, "wss://"+address+"/node", address)
	f.stopB()
	dir := filepath.Join(filepath.Dir(f.b), "private-key-vault")
	ref := "secret://test/shared"
	configuration := fmt.Sprintf("[node]\nid=\"node_entry_b\"\nprofile=\"minimal\"\nlisten=\"unix\"\n[plugins]\nenabled=[\"keynode\",\"files\",\"exec\"]\n[roles]\n\"secret.backend\"=\"keynode\"\n[plugin.keynode]\ndirectory=%q\n[[plugin.keynode.grants]]\nnode=\"node_entry_a\"\nprincipal=%q\nrefs=[%q]\n", dir, f.principal, ref)
	if err := os.WriteFile(filepath.Join(f.b, "config.toml"), []byte(configuration), 0600); err != nil {
		t.Fatal(err)
	}
	var recovery string
	if err := KeynodeInitialize(ctx, f.b, func(v KeynodeInitialization) error { recovery = v.RecoveryKey; return nil }); err != nil {
		t.Fatal(err)
	}
	f.stopB = nodeEntryService(t, f.b, "node_entry_b", f.workspace, ServeOptions{PeerListen: address})
	value := []byte("isolated-live-entry-secret")
	if _, err := ManageSecrets(ctx, f.b, "set", SecretAdminRequest{Ref: ref, Value: value}); err != nil {
		t.Fatal(err)
	}
	if err := KeynodeInitialize(ctx, f.b, func(KeynodeInitialization) error {
		t.Fatal("running Home delivered initialization material")
		return nil
	}); err == nil {
		t.Fatal("running Home allowed initialization")
	}
	state, err := store.Open(ctx, filepath.Join(f.a, "state", "unimi.db"), "node_entry_a")
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	key, err := nodekey.LoadOrCreate(filepath.Join(f.a, "state", "node-key.pem"), false)
	if err != nil {
		t.Fatal(err)
	}
	client, err := peer.NewSecretClient("node_entry_a", key, peer.NewTrust(state))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Get(ctx, "node_entry_b", "https://"+address, f.principal, ref); err == nil {
		t.Fatal("pairing alone allowed secret access")
	}
	f.allow(t, "read")
	got, err := client.Get(ctx, "node_entry_b", "https://"+address, f.principal, ref)
	if err != nil || string(got) != string(value) {
		t.Fatal("authorized TLS entry failed", err)
	}
	if _, err := client.Get(ctx, "node_entry_b", "https://"+address, f.principal, "secret://test/other"); err == nil {
		t.Fatal("undeclared secret allowed")
	}
	f.stopB()
	f.stopB = nodeEntryService(t, f.b, "node_entry_b", f.workspace, ServeOptions{PeerListen: address})
	got, err = client.Get(ctx, "node_entry_b", "https://"+address, f.principal, ref)
	if err != nil || string(got) != string(value) {
		t.Fatal("automatic keynode restart failed", err)
	}
	backup, err := ManageSecrets(ctx, f.b, "backup", SecretAdminRequest{})
	if err != nil {
		t.Fatal(err)
	}
	restoredDir := filepath.Join(t.TempDir(), "restored")
	if err := keynode.Recover(restoredDir, backup.Backup, recovery); err != nil {
		t.Fatal(err)
	}
	restored, err := keynode.Open(restoredDir)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	got, err = restored.Get(ctx, ref)
	if err != nil || string(got) != string(value) {
		t.Fatal("live backup restore failed", err)
	}
	f.stopA()
	raw, _ := json.Marshal(map[string]string{"primary_node": "node_entry_b", "address": "https://" + address})
	settings := config.Values{Node: config.Node{ID: "node_entry_a"}, Plugins: config.Plugins{Enabled: []string{"keynode-client"}}, Roles: map[string]string{secret.Role: "keynode-client"}, Plugin: map[string]json.RawMessage{"keynode-client": raw}}
	if err := validatePlugins(settings, ""); err != nil {
		t.Fatal(err)
	}
	modules, err := buildPlugins(ctx, settings, f.a, "node_entry_a", "", state, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	probe := &keynodeReadProbe{ref: ref}
	modules = append(modules, probe)
	recorder := obs.New(state.DB(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	dispatcher := dispatch.New(state.DB(), recorder, "node_entry_a", authz.LocalPolicy{})
	reg := registry.New(state, dispatcher, registry.Options{RoleProviders: settings.Roles})
	if err := reg.Load(ctx, modules...); err != nil {
		t.Fatal(err)
	}
	defer reg.Close(ctx)
	if _, err := probe.h.Secrets().Get(ctx, ref); err == nil {
		t.Fatal("remote provider borrowed a default user")
	}
	user := authz.WithPrincipal(ctx, authz.Principal{ID: f.principal, Access: authz.Access{Owner: true}})
	got, err = probe.h.Secrets().Get(user, ref)
	if err != nil || string(got) != string(value) {
		t.Fatal("configured remote provider did not read authorized secret", err)
	}
	if _, err := probe.h.Secrets().Get(user, "secret://test/other"); err == nil {
		t.Fatal("consumer exceeded its manifest refs")
	}
	nodeEntryLocal(t, f.b, nodeEntryRequest("node.revoke", map[string]any{"node": "node_entry_a"}))
	if _, err := client.Get(ctx, "node_entry_b", "https://"+address, f.principal, ref); err == nil {
		t.Fatal("revoked node read a secret")
	}
}

type keynodeReadProbe struct {
	ref string
	h   host.Host
}

func (p *keynodeReadProbe) Manifest() manifest.Manifest {
	return manifest.Manifest{ID: "keynode-consumer", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Requires: map[string]string{secret.Role: secret.Version}, SecretRefs: []string{p.ref}}
}
func (p *keynodeReadProbe) Provision(_ context.Context, h host.Host) error { p.h = h; return nil }
func (*keynodeReadProbe) Capabilities() []host.Capability                  { return nil }
func (*keynodeReadProbe) Close(context.Context) error                      { return nil }

func TestHomeCannotExposeNodeCredentialsThroughProjectView(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "private-home")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := Serve(ctx, home, "node_private", root, false)
	if err == nil || errs.Normalize(err).Reason != "home_in_project_view" {
		t.Fatal("Home inside project view was not rejected", err)
	}
	if _, err := os.Stat(filepath.Join(home, "state", "node-key.pem")); !os.IsNotExist(err) {
		t.Fatal("identity was created inside exposed project")
	}
}
