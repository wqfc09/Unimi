//go:build darwin || linux

package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/plugins/storage-restic"
)

// N5 只接受受信 Mac 上的本机登录，不能指定已有目录或外部凭据文件。
func pairDriveDirectory(t *testing.T) string {
	dir := os.Getenv("UNIMI_ACCEPTANCE_DRIVE_DIR")
	if os.Getenv("UNIMI_N5_DRIVE") == "" {
		return dir
	}
	if runtime.GOOS != "darwin" || os.Getenv("UNIMI_N5_DRIVE") != "1" || dir != "" || os.Getenv("UNIMI_ACCEPTANCE_DRIVE_FOLDER") != "" {
		t.Fatal("N5 仅允许 Mac 自动创建独立目录")
	}
	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(base, "Unimi", "GoogleDrive")
}

// 只保存本轮新建目录的 ID，不枚举或修改其他文件。令牌从不传给配对端。
func newN5Folder(t *testing.T, ctx context.Context, h *driveHost, p drivePermit) (string, func()) {
	t.Helper()
	caller := authz.Identity(ctx)
	if caller.AgentThread == "" || caller.AgentThread != p.thread || caller.ViaNode != "" || p.workspace != "ws_remote" || p.folder != "" || time.Until(p.until) > 8*time.Minute || !time.Now().Before(p.until) {
		t.Fatal("N5 授权范围无效")
	}
	if err := h.policy.Check(ctx, authz.Request{Node: h.node, Operation: "snapshot.copy", Risk: op.RiskWrite, Resources: []string{p.workspace}}); err != nil {
		t.Fatal(err)
	}
	g := DriveGrant{Secrets: h.secrets, Audit: driveAudit{h, p}, ClientSecretRef: p.desktopRef, Config: restic.OAuthProviderConfig{Node: h.node, Principal: caller.ID, ClientID: p.client, RefreshRef: p.refreshRef, Issuer: "https://accounts.google.com", Audience: "https://www.googleapis.com/drive/v3", Scopes: []string{"https://www.googleapis.com/auth/drive.file"}}}
	exchange := &driveExchange{grant: g}
	adapter := restic.TrustedNodeOAuthAdapter{Secrets: g.Secrets, Audit: g.Audit, Config: g.Config, ExchangeProvider: exchange}
	access, err := adapter.Exchange(ctx, p.refreshRef)
	if err != nil || !access.Fresh(p.until, 30*time.Second) {
		t.Fatal("N5 未取得有效的目录管理凭据")
	}
	client := http.Client{Timeout: 25 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	type folder struct {
		ID      string `json:"id"`
		Trashed bool   `json:"trashed"`
	}
	request := func(method, path string, body []byte) (folder, error) {
		var f folder
		req, err := http.NewRequestWithContext(context.WithoutCancel(ctx), method, "https://www.googleapis.com/drive/v3/files"+path+"?fields=id,trashed", bytes.NewReader(body))
		if err != nil {
			return f, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+exchange.access)
		res, err := client.Do(req)
		if err != nil {
			return f, errors.New("无法连接云端目录服务")
		}
		defer res.Body.Close()
		if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&f) != nil {
			return f, errors.New("无法确认云端目录状态")
		}
		return f, nil
	}
	body, _ := json.Marshal(map[string]string{"name": "Unimi-N5-" + rand.Text(), "mimeType": "application/vnd.google-apps.folder"})
	created, err := request(http.MethodPost, "", body)
	if err != nil || created.Trashed || !driveFolderID.MatchString(created.ID) || created.ID == "root" {
		t.Fatal("N5 创建隔离目录失败", err)
	}
	t.Log("N5 临时目录已创建，限本轮 ws_remote / S-0001 / payload.txt")
	return created.ID, func() {
		defer func() { exchange.access = "" }()
		result, err := request(http.MethodPatch, "/"+created.ID, []byte(`{"trashed":true}`))
		if err != nil || result.ID != created.ID || !result.Trashed {
			t.Error("N5 目录移入回收站未确认", err)
			return
		}
		t.Log("N5 临时目录已移入回收站")
	}
}
