package app

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/resource/peer"
	"github.com/wqfc09/unimi/plugins/storage-restic"
)

// 仅在受信宿主内构造。调用方提供已核验的上下文，不能自行指定远端目录或秘密引用。
type drivePermit struct {
	grants                                                    peer.SecretGrant
	thread, workspace, folder, client, desktopRef, refreshRef string
	until                                                     time.Time
}

type driveHost struct {
	node    string
	secrets host.SecretReader
	policy  authz.Authorizer
	record  *obs.Recorder
	db      *sql.DB
}

type driveAudit struct {
	host   *driveHost
	permit drivePermit
}

func (a driveAudit) RecordSecretAccess(ctx context.Context, event restic.SecretAccessEvent) error {
	h := a.host
	p := authz.Identity(ctx)
	action := "secret.drive.refresh"
	if event.Ref == a.permit.desktopRef {
		action = "secret.drive.desktop"
	}
	id := ids.NewOp()
	ctx, err := h.record.Begin(ctx, obs.Meta{Op: id, Node: h.node, Name: action, Module: "core", Entry: "internal", Principal: p.ID, Client: p.Client, Agent: p.AgentThread, Target: a.permit.workspace})
	if err != nil {
		return err
	}
	if event.Node != h.node || event.Principal != p.ID || !a.permit.grants.Allows(h.node, p.ID, event.Ref) || !time.Now().Before(a.permit.until) {
		err = errs.New(errs.PermissionDenied, "drive_grant_denied", "当前主体没有此目录的有效授权")
	}
	decision, code := "allowed", errs.Code("")
	if err != nil {
		decision, code = "denied", errs.Normalize(err).Code
	}
	if auditErr := authz.Audit(ctx, h.db, id, action, op.RiskAdmin, decision, code); auditErr != nil {
		err = auditErr
	}
	if endErr := h.record.End(ctx, errs.Normalize(err)); endErr != nil {
		return endErr
	}
	return err
}

// 每个存储任务启动前自动刷新一次。仅发布回环上的追加仓库，任务结束或授权到期即清理。
func (h *driveHost) withRepository(ctx context.Context, permit drivePermit, workspace, binary, listen, tempDir string, use func(context.Context, string) error) (result error) {
	addr, err := netip.ParseAddrPort(listen)
	if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 || h == nil || h.secrets == nil || permit.workspace == "" || workspace != permit.workspace || !permit.until.After(time.Now()) {
		return errs.New(errs.PermissionDenied, "drive_scope_denied", "需要匹配工作区、有效期限和本机监听")
	}
	p := authz.Identity(ctx)
	if p.ViaNode != "" || p.AgentThread != permit.thread || !permit.grants.Allows(h.node, p.ID, permit.desktopRef) || !permit.grants.Allows(h.node, p.ID, permit.refreshRef) {
		return errs.New(errs.PermissionDenied, "drive_grant_denied", "当前主体没有此目录的有效授权")
	}
	if err := h.policy.Check(ctx, authz.Request{Node: h.node, Operation: "snapshot.copy", Risk: op.RiskWrite, Resources: []string{workspace}}); err != nil {
		return err
	}
	ctx, cancel := context.WithDeadline(ctx, permit.until)
	defer cancel()
	g := DriveGrant{Secrets: h.secrets, Audit: driveAudit{h, permit}, ClientSecretRef: permit.desktopRef, Config: restic.OAuthProviderConfig{Node: h.node, Principal: authz.Identity(ctx).ID, ClientID: permit.client, RefreshRef: permit.refreshRef, Issuer: "https://accounts.google.com", Audience: "https://www.googleapis.com/drive/v3", Scopes: []string{"https://www.googleapis.com/auth/drive.file"}}}
	location := restic.GDriveConfig{Remote: "unimi", Root: "repository", Access: "append-only"}
	conf, err := g.RcloneConfig(ctx, location, permit.folder)
	if err != nil {
		return err
	}
	defer clear(conf)
	if !g.access.Fresh(permit.until, 30*time.Second) {
		return errs.New(errs.Precondition, "drive_grant_too_long", "单次任务超过本次短期凭据有效期")
	}
	server, err := restic.StartRcloneResticServe(ctx, binary, location, listen, tempDir, conf)
	if err != nil {
		return err
	}
	defer func() {
		stop, release := context.WithTimeout(context.Background(), 10*time.Second)
		defer release()
		result = errors.Join(result, server.Close(stop))
	}()
	ready, stop := context.WithTimeout(ctx, 12*time.Second)
	defer stop()
	if err := server.WaitUntilHealthy(ready, 50*time.Millisecond); err != nil {
		return err
	}
	return use(ctx, "rest:http://"+listen+"/")
}
