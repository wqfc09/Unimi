package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/plugins/storage-restic"
)

// DriveGrant 只持有宿主提供的秘密引用，刷新令牌与客户端密钥不交给 rclone。
type DriveGrant struct {
	Secrets         host.SecretReader
	Audit           restic.SecretAccessAuditor
	Config          restic.OAuthProviderConfig
	ClientSecretRef string
	access          restic.OAuthAccess
}

type driveExchange struct {
	grant  DriveGrant
	access string
}

func (e *driveExchange) Exchange(ctx context.Context, c restic.OAuthProviderConfig, refresh []byte) (time.Time, error) {
	defer clear(refresh)
	if err := e.grant.Audit.RecordSecretAccess(ctx, restic.SecretAccessEvent{Node: c.Node, Principal: c.Principal, Ref: e.grant.ClientSecretRef, Decision: "requested"}); err != nil {
		return time.Time{}, err
	}
	secret, err := e.grant.Secrets.Get(ctx, e.grant.ClientSecretRef)
	if err != nil {
		return time.Time{}, err
	}
	defer clear(secret)
	if len(secret) == 0 {
		return time.Time{}, errors.New("缺少 Unimi 桌面客户端密钥")
	}
	form := url.Values{"client_id": {c.ClientID}, "client_secret": {string(secret)}, "refresh_token": {string(refresh)}, "grant_type": {"refresh_token"}}
	req, err := http.NewRequestWithContext(ctx, "POST", "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	if err != nil {
		return time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := http.Client{Timeout: 25 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return time.Time{}, errors.New("无法连接 Google 令牌服务")
	}
	defer resp.Body.Close()
	var data struct {
		Access  string `json:"access_token"`
		Type    string `json:"token_type"`
		Seconds int    `json:"expires_in"`
		Scope   string `json:"scope"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&data) != nil || data.Access == "" || !strings.EqualFold(data.Type, "Bearer") || data.Seconds <= 0 {
		return time.Time{}, errors.New("未取得 Google 为 Unimi 签发的有效访问令牌")
	}
	for _, scope := range c.Scopes {
		if !strings.Contains(" "+data.Scope+" ", " "+scope+" ") {
			return time.Time{}, errors.New("本次 Google 授权缺少所需的 Drive 范围")
		}
	}
	e.access = data.Access
	return time.Now().Add(time.Duration(data.Seconds) * time.Second), nil
}

var driveFolderID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// RcloneConfig 为指定目录生成一次性访问配置，调用方交由 storage-restic 管理文件生命周期。
func (g *DriveGrant) RcloneConfig(ctx context.Context, location restic.GDriveConfig, folder string) ([]byte, error) {
	if err := location.Validate(); err != nil {
		return nil, err
	}
	if !driveFolderID.MatchString(folder) || folder == "root" || !strings.HasPrefix(g.ClientSecretRef, "secret://") || g.ClientSecretRef == g.Config.RefreshRef || g.Config.Issuer != "https://accounts.google.com" || g.Config.Audience != "https://www.googleapis.com/drive/v3" {
		return nil, errors.New("指定的 Drive 授权来源、目录或秘密引用无效")
	}
	exchange := &driveExchange{grant: *g}
	adapter := restic.TrustedNodeOAuthAdapter{Secrets: g.Secrets, Audit: g.Audit, Config: g.Config, ExchangeProvider: exchange}
	access, err := adapter.Exchange(ctx, g.Config.RefreshRef)
	if err != nil {
		return nil, err
	}
	if !access.Fresh(time.Now(), time.Minute) {
		return nil, errors.New("本次 Drive 短期凭据即将过期")
	}
	g.access = access
	token, err := json.Marshal(map[string]string{"access_token": exchange.access, "token_type": "Bearer", "expiry": time.Unix(access.ExpiresAt, 0).UTC().Format(time.RFC3339)})
	if err != nil {
		return nil, err
	}
	return []byte("[" + location.Remote + "]\ntype = drive\nroot_folder_id = " + folder + "\ntoken = " + string(token) + "\n"), nil
}
