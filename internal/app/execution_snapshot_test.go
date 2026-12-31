//go:build darwin || linux

package app

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 仅使用独立本地仓库。快照生成后实时文件被替换，选路不得建议直接执行。
func TestExecutionTargetRealSnapshot(t *testing.T) {
	binary := os.Getenv("UNIMI_RESTIC_BINARY")
	if binary == "" {
		t.Skip("设置 UNIMI_RESTIC_BINARY 后验证真实仓库")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("需要 restic 绝对路径")
	}
	f, _, _, _ := startCloudFixture(t, "")
	f.stopB()
	base := filepath.Dir(f.b)
	config := fmt.Sprintf(`[node]
id="node_entry_b"
profile="minimal"
listen="unix"
[plugins]
enabled=["files","keynode","restic"]
[roles]
"secret.backend"="keynode"
"snapshot.store"="restic"
[plugin.keynode]
directory=%q
[plugin.restic]
binary=%q
location="local"
access="direct"
[plugin.restic.repositories.ws_remote]
path=%q
password_ref=%q
`, filepath.Join(base, "vault"), binary, filepath.Join(base, "repository"), remoteCheckoutSecretRef)
	if err := os.WriteFile(filepath.Join(f.b, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := KeynodeInitialize(t.Context(), f.b, func(KeynodeInitialization) error { return nil }); err != nil {
		t.Fatal(err)
	}
	f.stopB = nodeEntryService(t, f.b, "node_entry_b", f.workspace, ServeOptions{PeerListen: f.peerAddress})
	if _, err := ManageSecrets(t.Context(), f.b, "set", SecretAdminRequest{Ref: remoteCheckoutSecretRef, Value: []byte(rand.Text())}); err != nil {
		t.Fatal(err)
	}
	create := nodeEntryRequest("snapshot.create", map[string]any{"workspace": "ws_remote"})
	create.IdempotencyKey = "snapshot-before-edit"
	task := nodeEntryLocal(t, f.b, create)
	waitEntryWork(t, t.Context(), f.b, task.Data.(map[string]any)["work"].(string))
	if err := os.WriteFile(filepath.Join(f.workspace, "data.txt"), []byte("live after snapshot"), 0600); err != nil {
		t.Fatal(err)
	}
	f.allow(t, "read")
	env := nodeEntryLocal(t, f.a, nodeEntryRequest("env.status", struct{}{})).Data.(map[string]any)
	in := ExecutionTargetInput{Client: env["bindings"].([]any)[0].(map[string]any)["client"].(string), Bindings: []string{"sample"}, Operation: "files_read", Path: "data.txt", Workspace: "ws_remote", Snapshot: "S-0001"}
	for deadline := time.Now().Add(5 * time.Second); ; {
		result := nodeEntryLocal(t, f.a, nodeEntryRequest("local.execution_target", in))
		var p executionPlan
		if !decodeWorkspaceData(result.Data, &p) {
			t.Fatal("无效执行建议")
		}
		if p.Action == "restore_required" && p.Tool == "" && p.Binding == "sample" {
			break
		}
		if len(p.Candidates) != 1 || p.Candidates[0].Reason != "probe_unavailable" || time.Now().After(deadline) {
			t.Fatal(p)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
