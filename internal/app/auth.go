package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/store"
)

// Authenticator 从入口凭据建立身份；请求 JSON 不参与身份与权限授予。
type Authenticator interface {
	Authenticate(*http.Request) (authz.Principal, error)
}

// LocalAuthenticator 仅供私有 Unix socket 使用，所有请求绑定同一个本机客户端。
type LocalAuthenticator struct {
	db     *sql.DB
	client string
}

// NewLocalAuthenticator 在一个事务中建立或复用本节点的本机客户端绑定。
func NewLocalAuthenticator(ctx context.Context, state *store.Store, node string) (*LocalAuthenticator, error) {
	var client, bound string
	err := state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id,principal,revoked_at FROM authz_client WHERE auth_kind='local' AND label=?`, "unimi-cli@"+node)
		if err != nil {
			return err
		}
		var revoked sql.NullInt64
		var count int
		for rows.Next() {
			if err := rows.Scan(&client, &bound, &revoked); err != nil {
				rows.Close()
				return err
			}
			count++
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if count > 1 {
			return errs.New(errs.Precondition, "local_client_ambiguous", "本节点存在多个本机客户端绑定")
		}
		var total, owners int
		if err := tx.QueryRowContext(ctx, `SELECT count(*),count(CASE WHEN is_owner=1 THEN 1 END) FROM authz_principal`).Scan(&total, &owners); err != nil {
			return err
		}
		var principal string
		switch {
		case total == 0:
			principal = string(ids.NewPrincipal())
			if _, err := tx.ExecContext(ctx, `INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,?,1,?)`, principal, "本机主人", time.Now().UnixMilli()); err != nil {
				return err
			}
		case owners == 1:
			if err := tx.QueryRowContext(ctx, `SELECT id FROM authz_principal WHERE is_owner=1`).Scan(&principal); err != nil {
				return err
			}
		default:
			return errs.New(errs.Precondition, "local_principal_ambiguous", "需要为本机客户端明确绑定用户；当前没有唯一主人")
		}
		if count == 1 {
			if revoked.Valid {
				return errs.New(errs.PermissionDenied, "local_client_revoked", "本机客户端已撤销")
			}
			if bound != principal {
				return errs.New(errs.PermissionDenied, "local_owner_required", "本机客户端未绑定当前主机所有者")
			}
			return nil
		}
		client = string(ids.NewClient())
		_, err = tx.ExecContext(ctx, `INSERT INTO authz_client(id,principal,label,auth_kind,run_profile,created_at) VALUES(?,?,?,'local','default',?)`, client, principal, "unimi-cli@"+node, time.Now().UnixMilli())
		return err
	})
	if err != nil {
		return nil, err
	}
	return &LocalAuthenticator{db: state.DB(), client: client}, nil
}

// Authenticate 每次从本节点读取当前绑定、撤销状态与权限，不缓存主人权限。
func (a *LocalAuthenticator) Authenticate(r *http.Request) (authz.Principal, error) {
	return a.authenticate(r.Context())
}

func (a *LocalAuthenticator) authenticate(ctx context.Context) (authz.Principal, error) {
	var principal authz.Principal
	var profile string
	var revoked sql.NullInt64
	err := a.db.QueryRowContext(ctx, `SELECT p.id,p.is_owner,c.run_profile,c.revoked_at FROM authz_client c JOIN authz_principal p ON p.id=c.principal WHERE c.id=? AND c.auth_kind='local'`, a.client).Scan(&principal.ID, &principal.Access.Owner, &profile, &revoked)
	if errors.Is(err, sql.ErrNoRows) || revoked.Valid {
		return authz.Principal{}, errs.New(errs.PermissionDenied, "local_client_unavailable", "本机客户端不存在或已撤销")
	}
	if err != nil {
		return authz.Principal{}, errs.Wrap(err, errs.Unavailable, "authentication_unavailable", "无法读取本机客户端身份")
	}
	if !principal.Access.Owner {
		return authz.Principal{}, errs.New(errs.PermissionDenied, "local_owner_required", "本机客户端需要主机所有者身份")
	}
	switch profile {
	case "default":
	case "read_only":
		principal.Access.ReadOnly = true
	default:
		return authz.Principal{}, errs.New(errs.PermissionDenied, "unsupported_run_profile", "本机客户端运行权限配置不受支持")
	}
	principal.Client = a.client
	return principal, nil
}

func invokeHandler(authenticator Authenticator, call func(context.Context, op.Request) op.Result) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, err := authenticator.Authenticate(r)
		if err != nil {
			writeResult(w, op.Result{Err: errs.Normalize(err)})
			return
		}
		if kind, _, err := ids.Parse(principal.ID); err != nil || kind != ids.KindPrincipal {
			writeResult(w, op.Result{Err: errs.New(errs.PermissionDenied, "invalid_principal", "认证入口未提供合法用户身份")})
			return
		}
		var request op.Request
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		if err := decoder.Decode(&request); err != nil {
			writeResult(w, op.Result{Err: errs.New(errs.InvalidInput, "invalid_request", "请求不是有效的操作 JSON")})
			return
		}
		writeResult(w, call(authz.WithPrincipal(r.Context(), principal), request))
	}
}
