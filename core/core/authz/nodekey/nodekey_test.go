package nodekey_test

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/core/authz/nodekey"
)

func TestCreateReloadAndSign(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "node-key.pem")
	key, err := nodekey.LoadOrCreate(path, true)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Stat(path)
	if err != nil || file.Mode().Perm() != 0600 {
		t.Fatalf("key mode: %v, %v", file, err)
	}
	dir, err := os.Stat(filepath.Dir(path))
	if err != nil || dir.Mode().Perm() != 0700 {
		t.Fatalf("directory mode: %v, %v", dir, err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := nodekey.LoadOrCreate(path, false)
	if err != nil || reopened.Public() != key.Public() {
		t.Fatalf("reload identity: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("existing key changed: %v", err)
	}
	message := []byte("local identity")
	signature := key.Sign(message)
	if err := nodekey.Verify(reopened.Public(), message, signature); err != nil {
		t.Fatal(err)
	}
	if err := nodekey.Verify(key.Public(), []byte("changed"), signature); err == nil {
		t.Fatal("modified message accepted")
	}
	if err := nodekey.Verify("ed25519:invalid", message, signature); err == nil {
		t.Fatal("invalid public key accepted")
	}
	if _, err := json.Marshal(key); err == nil {
		t.Fatal("key object serialized")
	}
	if fmt.Sprintf("%#v", key) != key.Public() || fmt.Sprintf("%#v", *key) != key.Public() {
		t.Fatal("formatted key exposes private fields")
	}
}

func TestMissingExistingIdentityDoesNotCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent-state", "node-key.pem")
	_, err := nodekey.LoadOrCreate(path, false)
	var failure *errs.Error
	if !errors.As(err, &failure) || failure.Code != errs.Precondition || failure.Reason != "node_key_missing" {
		t.Fatalf("missing key error: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created directory for missing identity: %v", err)
	}
}

func TestUnsafeFilesAndConcurrentCreation(t *testing.T) {
	wrong, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(wrong)
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{"invalid", []byte("broken"), 0600},
		{"wide_permissions", []byte("broken"), 0644},
		{"wrong_algorithm", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600},
	} {
		t.Run(input.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "node-key.pem")
			if err := os.WriteFile(path, input.data, input.mode); err != nil {
				t.Fatal(err)
			}
			_, err := nodekey.LoadOrCreate(path, true)
			var failure *errs.Error
			if !errors.As(err, &failure) || failure.Code != errs.Precondition {
				t.Fatalf("unsafe key error: %v", err)
			}
			content, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(content, input.data) {
				t.Fatalf("replaced existing file: %v", err)
			}
		})
	}
	t.Run("nonregular", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		path := filepath.Join(dir, "node-key.pem")
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := nodekey.LoadOrCreate(path, true); err == nil {
			t.Fatal("directory accepted as key")
		}
	})
	t.Run("wide_directory_permissions", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if _, err := nodekey.LoadOrCreate(filepath.Join(dir, "node-key.pem"), true); err == nil {
			t.Fatal("public directory accepted")
		}
	})
	t.Run("concurrent", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state", "node-key.pem")
		const workers = 8
		keys := make([]*nodekey.Key, workers)
		failures := make([]error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Go(func() { keys[i], failures[i] = nodekey.LoadOrCreate(path, true) })
		}
		wg.Wait()
		for i, err := range failures {
			if err != nil {
				t.Fatalf("worker %d: %v", i, err)
			}
			if keys[i].Public() != keys[0].Public() {
				t.Fatal("concurrent callers received different identities")
			}
		}
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil || len(entries) != 1 || entries[0].Name() != "node-key.pem" {
			t.Fatalf("temporary files remain: %v, %v", entries, err)
		}
	})
}

func TestEncryptionKeyCreateReloadAndSeparateIdentity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	identityPath := filepath.Join(dir, "node-key.pem")
	encryptionPath := filepath.Join(dir, "node-encryption-key.pem")
	identity, err := nodekey.LoadOrCreate(identityPath, true)
	if err != nil {
		t.Fatal(err)
	}
	key, err := nodekey.LoadOrCreateEncryption(encryptionPath, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key.Public(), "x25519:") || len(key.PublicBytes()) != 32 {
		t.Fatalf("unexpected encryption public key: %q", key.Public())
	}
	private, err := key.PrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	if got := private.PublicKey().Bytes(); !bytes.Equal(got, key.PublicBytes()) {
		t.Fatal("private/public key mismatch")
	}
	reloaded, err := nodekey.LoadOrCreateEncryption(encryptionPath, false)
	if err != nil || reloaded.Public() != key.Public() {
		t.Fatalf("reload encryption key: %v", err)
	}
	identityAgain, err := nodekey.LoadOrCreate(identityPath, false)
	if err != nil || identityAgain.Public() != identity.Public() {
		t.Fatalf("identity changed: %v", err)
	}
	for path, want := range map[string]os.FileMode{identityPath: 0600, encryptionPath: 0600} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("key mode %s: %v, %v", path, info, err)
		}
	}
}

func TestEncryptionKeyMissingDoesNotCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "node-encryption-key.pem")
	if _, err := nodekey.LoadOrCreateEncryption(path, false); err == nil {
		t.Fatal("missing encryption key unexpectedly created")
	}
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created directory for missing encryption key: %v", err)
	}
}
