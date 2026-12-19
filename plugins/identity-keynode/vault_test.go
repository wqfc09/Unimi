package keynode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVaultAutomaticReopenAndRecovery(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "vault")
	recovery, err := Initialize(dir)
	if err != nil {
		t.Fatal(err)
	}
	v, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("two writers opened same vault")
	}
	value := []byte("isolated-test-secret-do-not-export")
	if err := v.Set(ctx, "secret://restic/ws_demo", value); err != nil {
		t.Fatal(err)
	}
	copyValue, err := v.Get(ctx, "secret://restic/ws_demo")
	if err != nil {
		t.Fatal(err)
	}
	copyValue[0] = 'x'
	got, _ := v.Get(ctx, "secret://restic/ws_demo")
	if !bytes.Equal(got, value) {
		t.Fatal("caller changed vault memory")
	}
	backup, err := v.Backup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runtimeKey, err := os.ReadFile(filepath.Join(dir, "runtime.key"))
	if err != nil {
		t.Fatal(err)
	}
	rawRecovery, err := base64.RawURLEncoding.DecodeString(strings.Split(recovery, ":")[3])
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range [][]byte{value, runtimeKey, rawRecovery, []byte(recovery)} {
		if bytes.Contains(backup, secret) {
			t.Fatal("backup contains secret or key material")
		}
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err = reopened.Get(ctx, "secret://restic/ws_demo")
	if err != nil || !bytes.Equal(got, value) {
		t.Fatal("automatic reopen failed", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	recoveredDir := filepath.Join(t.TempDir(), "recovered")
	if err := Recover(recoveredDir, backup, recovery); err != nil {
		t.Fatal(err)
	}
	restored, err := Open(recoveredDir)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	got, err = restored.Get(ctx, "secret://restic/ws_demo")
	if err != nil || !bytes.Equal(got, value) {
		t.Fatal("independent recovery failed", err)
	}
	if err := restored.Delete(ctx, "secret://restic/ws_demo"); err != nil {
		t.Fatal(err)
	}
	refs, err := restored.List(ctx, "")
	if err != nil || len(refs) != 0 {
		t.Fatal("delete/list failed", err)
	}
}

func TestVaultRejectsTamperingWrongRecoveryAndOverwrite(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "vault")
	r, err := Initialize(dir)
	if err != nil {
		t.Fatal(err)
	}
	v, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Set(context.Background(), "secret://model/key", []byte("fake-value")); err != nil {
		t.Fatal(err)
	}
	backup, err := v.Backup(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	otherRecovery, err := Initialize(filepath.Join(root, "other"))
	if err != nil {
		t.Fatal(err)
	}
	if err := Recover(filepath.Join(root, "bad-key"), backup, otherRecovery); err == nil {
		t.Fatal("wrong recovery accepted")
	}
	if err := Recover(dir, backup, r); err == nil {
		t.Fatal("existing directory overwritten")
	}
	if another, err := Initialize(dir); err == nil || another != "" {
		t.Fatal("existing vault reinitialized or received unrelated recovery material")
	}
	for _, part := range []string{"payload", "recovery", "revision"} {
		t.Run(part, func(t *testing.T) {
			var e envelope
			if err := json.Unmarshal(backup, &e); err != nil {
				t.Fatal(err)
			}
			switch part {
			case "payload":
				e.Payload.Data[0] ^= 1
			case "recovery":
				e.Recovery.Data[0] ^= 1
			case "revision":
				e.Revision++
			}
			corrupted, _ := json.Marshal(e)
			if err := os.WriteFile(filepath.Join(dir, "vault.enc"), corrupted, 0600); err != nil {
				t.Fatal(err)
			}
			if opened, err := Open(dir); err == nil {
				opened.Close()
				t.Fatal("tampered envelope opened")
			}
			if err := Recover(filepath.Join(root, "tampered-"+part), corrupted, r); err == nil {
				t.Fatal("tampered backup restored")
			}
		})
	}
	if err := os.WriteFile(filepath.Join(dir, "vault.enc"), backup, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestVaultPermissionsAndFailedUpdateKeepPreviousValue(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "vault")
	if _, err := Initialize(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "runtime.key"), 0644); err != nil {
		t.Fatal(err)
	}
	if v, err := Open(dir); err == nil {
		v.Close()
		t.Fatal("public runtime key accepted")
	}
	if err := os.Chmod(filepath.Join(dir, "runtime.key"), 0600); err != nil {
		t.Fatal(err)
	}
	v, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	ref := "secret://test/key"
	if err := v.Set(ctx, ref, []byte("old")); err != nil {
		t.Fatal(err)
	}
	if err := v.Set(ctx, "plain-key", []byte("bad")); err == nil {
		t.Fatal("invalid secret reference accepted")
	}
	// 使最终替换失败：不删除已保存密文，失败不得把内存值改成新值。
	if err := os.Rename(filepath.Join(dir, "vault.enc"), filepath.Join(dir, "saved.enc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "vault.enc"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := v.Set(ctx, ref, []byte("new")); err == nil {
		t.Fatal("failed rename reported success")
	}
	got, err := v.Get(ctx, ref)
	if err != nil || string(got) != "old" {
		t.Fatal("failed update changed live value")
	}
	if err := os.Remove(filepath.Join(dir, "vault.enc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "saved.enc"), filepath.Join(dir, "vault.enc")); err != nil {
		t.Fatal(err)
	}
}
