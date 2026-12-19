package restic

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
)

const lazyTestPasswordRef = "secret://restic/lazy-test"

func lazyTestStore(t *testing.T, binary, repoPath, password string) *Store {
	t.Helper()
	store, err := New(Config{Binary: binary, Location: "lazy-test", Access: "direct", Repositories: map[string]Repository{
		"ws_test": {Path: repoPath, PasswordRef: lazyTestPasswordRef},
	}}, testSecrets{lazyTestPasswordRef: []byte(password)})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func lazyTestSource(t *testing.T) string {
	t.Helper()
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "payload.txt"), []byte("temporary restic test data\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return source
}

func TestPushLazilyInitializesEmptyRepositoryInSameWork(t *testing.T) {
	binary := realBinary(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	key := make([]byte, 24)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	for i := range key {
		key[i] = 'a' + key[i]%26
	}
	store := lazyTestStore(t, binary, filepath.Join(t.TempDir(), "repository"), string(key))
	source := lazyTestSource(t)
	meta := snapshot.SnapMeta{Workspace: "ws_test", Snapshot: "S-LAZY-0001", Kind: "plain"}
	work := &testWork{}
	if _, err := store.Push(ctx, "ws_test", source, meta, work); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(work.intents, []string{"restic.init", "restic.backup"}) || len(work.outcomes) != 2 || work.outcomes[0] != nil || work.outcomes[1] != nil {
		t.Fatalf("初始化和备份没有记录在同一 Work：intents=%v outcomes=%v", work.intents, work.outcomes)
	}

	duplicate := &testWork{}
	if _, err := store.Push(ctx, "ws_test", source, meta, duplicate); errs.Normalize(err).Reason != "snapshot_exists" {
		t.Fatalf("重复快照没有被拒绝：%v", err)
	}
	if len(duplicate.intents) != 0 {
		t.Fatalf("重复创建再次初始化或写入：%v", duplicate.intents)
	}

	meta.Snapshot = "S-LAZY-0002"
	next := &testWork{}
	if _, err := store.Push(ctx, "ws_test", source, meta, next); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(next.intents, []string{"restic.backup"}) {
		t.Fatalf("已初始化仓库重复写入时意图错误：%v", next.intents)
	}
}

func TestPushPreservesNonRepositoryData(t *testing.T) {
	binary := realBinary(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	repoPath := filepath.Join(t.TempDir(), "repository")
	if err := os.Mkdir(repoPath, 0700); err != nil {
		t.Fatal(err)
	}
	keepPath := filepath.Join(repoPath, "keep.txt")
	if err := os.WriteFile(keepPath, []byte("user data\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store := lazyTestStore(t, binary, repoPath, "temporary-fake-secret")
	work := &testWork{}
	_, err := store.Push(ctx, "ws_test", lazyTestSource(t), snapshot.SnapMeta{Workspace: "ws_test", Snapshot: "S-LAZY-0001", Kind: "plain"}, work)
	if errs.Normalize(err).Reason != "repository_incomplete" {
		t.Fatalf("非空用户目录未被拒绝：%v", err)
	}
	got, readErr := os.ReadFile(keepPath)
	if readErr != nil || !bytes.Equal(got, []byte("user data\n")) {
		t.Fatalf("用户目录内容变化：%q %v", got, readErr)
	}
	if len(work.intents) != 0 {
		t.Fatalf("拒绝覆盖前记录了副作用意图：%v", work.intents)
	}
}

func TestPushNeverReinitializesInvalidRepository(t *testing.T) {
	binary := realBinary(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	root := t.TempDir()
	source := lazyTestSource(t)

	goodPath := filepath.Join(root, "wrong-password")
	good := lazyTestStore(t, binary, goodPath, "temporary-correct-secret")
	if err := good.Init(ctx, "ws_test", nil, &testWork{}); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(goodPath, "config")
	configBefore, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	wrong := lazyTestStore(t, binary, goodPath, "temporary-wrong-secret")
	wrongWork := &testWork{}
	_, err = wrong.Push(ctx, "ws_test", source, snapshot.SnapMeta{Workspace: "ws_test", Snapshot: "S-LAZY-0001", Kind: "plain"}, wrongWork)
	if errs.Normalize(err).Reason != "repository_password_rejected" {
		t.Fatalf("错误密码未按现有仓库错误处理：%v", err)
	}
	configAfter, readErr := os.ReadFile(configPath)
	if readErr != nil || !bytes.Equal(configBefore, configAfter) || containsIntent(wrongWork, "restic.init") {
		t.Fatalf("错误密码触发了重置：read=%v init=%v", readErr, containsIntent(wrongWork, "restic.init"))
	}

	corruptPath := filepath.Join(root, "corrupt-config")
	corrupt := lazyTestStore(t, binary, corruptPath, "temporary-corrupt-test-secret")
	if err := corrupt.Init(ctx, "ws_test", nil, &testWork{}); err != nil {
		t.Fatal(err)
	}
	corruptConfig := filepath.Join(corruptPath, "config")
	broken := []byte("not a restic config\n")
	if err := os.Chmod(corruptConfig, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptConfig, broken, 0600); err != nil {
		t.Fatal(err)
	}
	corruptWork := &testWork{}
	_, err = corrupt.Push(ctx, "ws_test", source, snapshot.SnapMeta{Workspace: "ws_test", Snapshot: "S-LAZY-0001", Kind: "plain"}, corruptWork)
	if err == nil {
		t.Fatal("损坏仓库 config 被接受")
	}
	configAfter, readErr = os.ReadFile(corruptConfig)
	if readErr != nil || !bytes.Equal(configAfter, broken) || containsIntent(corruptWork, "restic.init") {
		t.Fatalf("损坏仓库被重置：read=%v init=%v", readErr, containsIntent(corruptWork, "restic.init"))
	}
}

func containsIntent(work *testWork, kind string) bool {
	for _, intent := range work.intents {
		if intent == kind {
			return true
		}
	}
	return false
}
