package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/authz/nodekey"
	"github.com/wqfc09/unimi/core/core/face"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/resource/peer"
	"github.com/wqfc09/unimi/core/core/store"
)

// ServeOptions 的节点监听与显式路由仅在当前进程生效，不写入配置。
type ServeOptions struct {
	SSHFrom, SSHTo []string
	RestoreConfig  string
	TerminalConfig string
	PeerListen     string
	PeerRoutes     map[string]string
	// PeerRouteCandidates keeps the legacy PeerRoutes single-address form
	// compatible while allowing ordered fallback endpoints per node.
	PeerRouteCandidates map[string][]string
	// MCPListen 是 ClientListen 的旧名（原单独的 MCP 端口已并入客户端面）。
	MCPListen string
	// ClientListen 临时覆盖 [listen].client；PeerListen 临时覆盖 [listen].peer（0097）。
	ClientListen string
	// SnapshotFetcher 是可信宿主注入的 Node-to-Node Storage 实现。
	// 缺省为 nil；跨节点 Agent 准备必须明确返回 unavailable，不能伪造
	// SSH、VPS 或 provider 原生传输。
	SnapshotFetcher transportrole.SnapshotFetcher
	// SnapshotFetchProducer 是来源节点显式注入的 provider 传输协调器。
	// 缺省时 snapshot.fetch 明确返回 unavailable，不伪造传输成功。
	SnapshotFetchProducer transportrole.SnapshotFetchProducer
	// OAuthHandler is an explicit provider-neutral OAuth discovery/token
	// handler. It is nil by default so Serve never enables an in-memory
	// authorization server or claims that browser login is available.
	OAuthHandler http.Handler
}

type inviteRequest struct {
	Key        string `json:"key"`
	Advertise  string `json:"advertise"`
	TTLSeconds int64  `json:"ttl_seconds"`
}

func selfPairing(ctx context.Context, state *store.Store, home string) (peer.Card, *nodekey.Key, error) {
	var card peer.Card
	err := state.DB().QueryRowContext(ctx, `SELECT id,pubkey,label,path_name,profile,platform FROM res_node WHERE is_self=1`).Scan(&card.Node, &card.PublicKey, &card.Label, &card.PathName, &card.Profile, &card.Platform)
	if err != nil {
		return card, nil, err
	}
	key, err := nodekey.LoadOrCreate(filepath.Join(home, "state", "node-key.pem"), false)
	return card, key, err
}

// startPairing 打开节点面：TLS 1.3 + 配对与节点通道。监听经 face 注册表登记。
func startPairing(ctx context.Context, state *store.Store, home, address string, faces *face.Registry) (*http.Server, net.Listener, *peer.Invitations, error) {
	card, key, err := selfPairing(ctx, state, home)
	if err != nil {
		return nil, nil, nil, err
	}
	manager, err := peer.NewInvitations(ctx, state, card, key)
	if err != nil {
		return nil, nil, nil, err
	}
	server, err := peer.BootstrapServer(address, manager)
	if err != nil {
		return nil, nil, nil, err
	}
	listener, err := faces.ListenTCP(ctx, face.Peer, address, "core")
	if err != nil {
		return nil, nil, nil, err
	}
	return server, tls.NewListener(listener, server.TLSConfig), manager, nil
}

func inviteHandler(authenticator Authenticator, state *store.Store, record *obs.Recorder, node string, manager *peer.Invitations) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		principal, err := authenticator.Authenticate(r)
		if err != nil {
			writeResult(w, op.Result{Err: errs.Normalize(err)})
			return
		}
		id := ids.NewOp()
		w.Header().Set("X-Unimi-Op", string(id))
		ctx := authz.WithPrincipal(r.Context(), principal)
		ctx, err = record.Begin(ctx, obs.Meta{Op: id, Node: node, Module: "core", Name: "node.invite", Entry: "cli", Principal: principal.ID, Client: principal.Client})
		if err != nil {
			writeResult(w, op.Result{Op: id, Err: errs.Normalize(err)})
			return
		}
		var code string
		err = func() error {
			kind, _, parseErr := ids.Parse(principal.ID)
			if parseErr != nil || kind != ids.KindPrincipal || !principal.Access.Owner || principal.Access.ReadOnly || principal.ViaNode != "" {
				failure := errs.New(errs.PermissionDenied, "local_owner_required", "生成邀请码需要本机主人权限")
				if auditErr := authz.Audit(ctx, state.DB(), id, "node.invite", op.RiskAdmin, "denied", failure.Code); auditErr != nil {
					return auditErr
				}
				return failure
			}
			if err := authz.Audit(ctx, state.DB(), id, "node.invite", op.RiskAdmin, "allowed", ""); err != nil {
				return err
			}
			if manager == nil {
				return errs.New(errs.Precondition, "pairing_listener_disabled", "请使用--peer-listen显式启动配对监听")
			}
			var request inviteRequest
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF {
				return errs.New(errs.InvalidInput, "invalid_request", "邀约请求格式无效")
			}
			if request.TTLSeconds == 0 {
				request.TTLSeconds = 600
			}
			if request.TTLSeconds < 1 || request.TTLSeconds > 600 {
				return errs.New(errs.InvalidInput, "invitation_ttl_invalid", "邀请码期限必须为1至600秒")
			}
			invitation, err := manager.Issue(ctx, principal.ID, request.Key, request.Advertise, time.Duration(request.TTLSeconds)*time.Second)
			if err != nil {
				return err
			}
			code = invitation.Encode()
			return nil
		}()
		var failure *errs.Error
		if err != nil {
			failure = errs.Normalize(err)
		}
		if endErr := record.End(ctx, failure); endErr != nil {
			err = errors.Join(err, endErr)
		}
		if err != nil {
			writeResult(w, op.Result{Op: id, Err: errs.Normalize(err)})
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, code+"\n")
	}
}

// Invite 只调用私有秘密响应入口；返回值只能直接交给操作者。
func Invite(ctx context.Context, home, key, advertise string, ttl time.Duration) (string, error) {
	if ttl < time.Second || ttl > peer.MaxInvitationTTL || ttl%time.Second != 0 {
		return "", errs.New(errs.InvalidInput, "invitation_ttl_invalid", "邀请码期限必须为1至600整秒")
	}
	data, _ := json.Marshal(inviteRequest{key, advertise, int64(ttl / time.Second)})
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", SocketPath(home))
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unimi/pairing/invite", bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	response, err := (&http.Client{Transport: transport, Timeout: 20 * time.Second}).Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		var result op.Result
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
			return "", err
		}
		if result.Err == nil {
			return "", errs.New(errs.Unavailable, "invitation_response_invalid", "本机邀约入口未返回有效结果")
		}
		return "", result.Err
	}
	data, err = io.ReadAll(io.LimitReader(response.Body, 8193))
	if err != nil {
		return "", err
	}
	code := string(bytes.TrimSpace(data))
	if _, err := peer.ParseInvitation(code); err != nil {
		return "", err
	}
	return code, nil
}

func pendingJoin(ctx context.Context, state *store.Store, home string) error {
	entries, err := os.ReadDir(filepath.Join(home, "state", "pairing-claims"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	var count int
	if err := state.DB().QueryRowContext(ctx, `SELECT count(*) FROM authz_principal`).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return errs.New(errs.Precondition, "pairing_join_pending", "该Home有未确认配对，请重新通过stdin输入原邀请码完成node join")
	}
	return nil
}

func checkJoinPrincipal(ctx context.Context, tx *sql.Tx, principal string) error {
	var total, same int
	if err := tx.QueryRowContext(ctx, `SELECT count(*),count(CASE WHEN id=? THEN 1 END) FROM authz_principal`, principal).Scan(&total, &same); err != nil {
		return err
	}
	if total > 0 && same == 0 {
		return errs.New(errs.Conflict, "pairing_principal_conflict", "该Home已有不同用户身份，禁止自动合并")
	}
	return nil
}
