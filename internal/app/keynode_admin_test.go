package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/plugins/identity-keynode"
)

func TestLocalSecretAdminAuthorizationAndPrivateBackup(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	state, err := store.Open(ctx, filepath.Join(root, "state.db"), "node_secret")
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	authenticator, err := NewLocalAuthenticator(ctx, state, "node_secret")
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "vault")
	recovery, err := keynode.Initialize(directory)
	if err != nil {
		t.Fatal(err)
	}
	vault, err := keynode.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer vault.Close()
	var logs bytes.Buffer
	record := obs.New(state.DB(), slog.New(slog.NewTextHandler(&logs, nil)))
	call := func(action string, input SecretAdminRequest, auth Authenticator) SecretAdminResponse {
		t.Helper()
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/secrets/"+action, bytes.NewReader(body))
		response := httptest.NewRecorder()
		secretAdminHandler(auth, state, record, vault, "node_secret", action).ServeHTTP(response, request)
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("secret response can be cached")
		}
		var result SecretAdminResponse
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	value := []byte("fake-secret-management-value-keep-private")
	ref := "secret://restic/demo"
	if result := call("set", SecretAdminRequest{Ref: ref, Value: value}, authenticator); result.Err != nil {
		t.Fatal(result.Err)
	}
	list := call("list", SecretAdminRequest{}, authenticator)
	if list.Err != nil || len(list.Refs) != 1 || list.Refs[0] != ref {
		t.Fatal("reference listing failed", list.Err)
	}
	backup := call("backup", SecretAdminRequest{}, authenticator)
	if backup.Err != nil {
		t.Fatal(backup.Err)
	}
	restoredDir := filepath.Join(root, "restored")
	if err := keynode.Recover(restoredDir, backup.Backup, recovery); err != nil {
		t.Fatal(err)
	}
	restored, err := keynode.Open(restoredDir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := restored.Get(ctx, ref)
	restored.Close()
	if err != nil || !bytes.Equal(got, value) {
		t.Fatal("private backup did not recover", err)
	}
	owner, err := authenticator.Authenticate(httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"api", "node"} {
		p := owner
		if source == "api" {
			p.TokenHash = "fake-hash"
		} else {
			p.ViaNode = "node_remote"
		}
		a := authenticatorFunc(func(*http.Request) (authz.Principal, error) { return p, nil })
		if result := call("delete", SecretAdminRequest{Ref: ref}, a); result.Err == nil || result.Err.Code != errs.PermissionDenied {
			t.Fatal("non-local management accepted")
		}
	}
	if _, err := state.DB().Exec(`UPDATE authz_client SET run_profile='read_only' WHERE id=?`, owner.Client); err != nil {
		t.Fatal(err)
	}
	if result := call("set", SecretAdminRequest{Ref: ref, Value: []byte("replaced")}, authenticator); result.Err == nil || result.Err.Code != errs.PermissionDenied {
		t.Fatal("updated read-only profile ignored")
	}
	got, err = vault.Get(ctx, ref)
	if err != nil || !bytes.Equal(got, value) {
		t.Fatal("denied write changed value", err)
	}
	var audited int
	if err := state.DB().QueryRow(`SELECT count(*) FROM audit a JOIN op_log o ON o.id=a.op WHERE a.decision='denied' AND o.name LIKE 'secret.%'`).Scan(&audited); err != nil {
		t.Fatal(err)
	}
	if audited != 3 {
		t.Fatalf("denied audits: %d", audited)
	}
	if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, value) || bytes.Contains(data, []byte(base64.StdEncoding.EncodeToString(value))) {
			return fmt.Errorf("secret persisted outside ciphertext: %s", entry.Name())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(logs.Bytes(), value) || bytes.Contains(logs.Bytes(), []byte(recovery)) {
		t.Fatal("secret logged")
	}
}

func TestConfiguredKeynodeInitializationAndRecovery(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	directory := filepath.Join(home, "keys")
	writeConfig := func(dir string) {
		t.Helper()
		body := fmt.Sprintf("[node]\nid=\"node_secret\"\nprofile=\"minimal\"\nlisten=\"unix\"\n[plugins]\nenabled=[\"keynode\"]\n[roles]\n\"secret.backend\"=\"keynode\"\n[plugin.keynode]\ndirectory=%q\n", dir)
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(directory)
	if err := KeynodeInitialize(ctx, home, func(KeynodeInitialization) error { return io.ErrClosedPipe }); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal("delivery failure not propagated", err)
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatal("vault installed despite failed recovery delivery")
	}
	var result KeynodeInitialization
	err := KeynodeInitialize(ctx, home, func(v KeynodeInitialization) error { result = v; return nil })
	if err != nil || result.RecoveryKey == "" || result.Directory != directory {
		t.Fatal("initialize failed", err)
	}
	if err := KeynodeInitialize(ctx, home, func(KeynodeInitialization) error {
		t.Fatal("repeated initialization delivered recovery material")
		return nil
	}); err == nil {
		t.Fatal("repeat initialization exposed unrelated recovery key")
	}
	vault, err := keynode.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.Set(ctx, "secret://test/value", []byte("sample")); err != nil {
		t.Fatal(err)
	}
	backup, err := vault.Backup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	vault.Close()
	destination := filepath.Join(home, "recovered")
	writeConfig(destination)
	if err := KeynodeRecover(ctx, home, backup, result.RecoveryKey); err != nil {
		t.Fatal(err)
	}
	restored, err := keynode.Open(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	value, err := restored.Get(ctx, "secret://test/value")
	if err != nil || string(value) != "sample" {
		t.Fatal("configured recovery failed", err)
	}
}

func TestSecretWriteResponseLossIsUnknown(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "us-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	if err := os.Mkdir(filepath.Join(home, "run"), 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "vault")
	if _, err := keynode.Initialize(dir); err != nil {
		t.Fatal(err)
	}
	vault, err := keynode.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer vault.Close()
	listener, err := net.Listen("unix", SocketPath(home))
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in SecretAdminRequest
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, "invalid fixture input", 400)
			return
		}
		if err := vault.Set(r.Context(), in.Ref, in.Value); err != nil {
			http.Error(w, "fixture store error", 500)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	})}
	go func() { ended <- server.Serve(listener) }()
	defer func() { server.Close(); <-ended }()
	ref := "secret://test/lost-response"
	_, err = ManageSecrets(context.Background(), home, "set", SecretAdminRequest{Ref: ref, Value: []byte("committed")})
	if failure := errs.Normalize(err); failure == nil || failure.Code != errs.UnknownOutcome || failure.SideEffect != errs.SideEffectPossible {
		t.Fatal("lost mutation response not unknown", err)
	}
	value, err := vault.Get(context.Background(), ref)
	if err != nil || string(value) != "committed" {
		t.Fatal("fixture did not commit before dropping response", err)
	}
}
