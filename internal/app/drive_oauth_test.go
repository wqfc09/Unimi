//go:build darwin || linux

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/plugins/storage-restic"
)

type driveAccessLog []restic.SecretAccessEvent

func (a *driveAccessLog) RecordSecretAccess(_ context.Context, e restic.SecretAccessEvent) error {
	*a = append(*a, e)
	return nil
}

// 真实验收必须显式指定独立目录。即使配置不完整，也绝不退回本地别名。
func readDriveLogin(t *testing.T, dir string) (string, []byte, []byte) {
	t.Helper()
	read := func(name string) []byte {
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			t.Fatal("需要私有的 Unimi 授权文件")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal("无法读取 Unimi 授权文件")
		}
		t.Cleanup(func() { clear(data) })
		return data
	}
	var desktop struct {
		Installed struct {
			ID     string `json:"client_id"`
			Secret string `json:"client_secret"`
		} `json:"installed"`
	}
	if json.Unmarshal(read("desktop.json"), &desktop) != nil || desktop.Installed.Secret == "" {
		t.Fatal("缺少桌面应用配置")
	}
	return desktop.Installed.ID, []byte(desktop.Installed.Secret), read("refresh")
}

func driveAcceptanceConfig(t *testing.T, dir, folder string) []byte {
	id, key, token := readDriveLogin(t, dir)
	const secret = "secret://acceptance/desktop"
	const refresh = "secret://acceptance/refresh"
	secrets := historicalReplicaSecrets{secret: key, refresh: token}
	defer clear(secrets[secret])
	var audit driveAccessLog
	grant := DriveGrant{Secrets: secrets, Audit: &audit, ClientSecretRef: secret, Config: restic.OAuthProviderConfig{
		Issuer: "https://accounts.google.com", Audience: "https://www.googleapis.com/drive/v3", ClientID: id, RefreshRef: refresh, Node: "node_acceptance", Principal: "pr_acceptance", Scopes: []string{"https://www.googleapis.com/auth/drive.readonly", "https://www.googleapis.com/auth/drive.file"},
	}}
	conf, err := grant.RcloneConfig(t.Context(), restic.GDriveConfig{Remote: remoteCheckoutRemote, Root: remoteCheckoutRoot, Access: "append-only"}, folder)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clear(conf) })
	if !hasSandboxedDriveRemote(conf) || bytes.Contains(conf, secrets[secret]) || bytes.Contains(conf, secrets[refresh]) || len(audit) != 2 || audit[0].Ref != refresh || audit[1].Ref != secret {
		t.Fatal("临时凭据或审计异常")
	}
	t.Log("Unimi 已刷新短期授权，存储进程只接收访问令牌")
	return conf
}
