package app

import (
	"context"
	"net/http"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/store"
)

// LoginLink 是一次性浏览器登录链接；只交给本机主人。
type LoginLink struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// loginLinkHandler 只挂在管理面：本机主人经 Unix socket 申请链接，浏览器在客户端面兑换。
// base 返回客户端面的对外地址；客户端面未开启时为空。
func loginLinkHandler(authenticator Authenticator, state *store.Store, record *obs.Recorder, node string, links *setupLinks, base func() string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		principal, err := authenticator.Authenticate(r)
		if err != nil {
			writeResult(w, op.Result{Err: errs.Normalize(err)})
			return
		}
		id := ids.NewOp()
		const name = "authz.client.login_link"
		ctx := authz.WithPrincipal(r.Context(), principal)
		ctx, err = record.Begin(ctx, obs.Meta{Op: id, Node: node, Module: "core", Name: name, Entry: "cli", Principal: principal.ID, Client: principal.Client})
		if err != nil {
			writeResult(w, op.Result{Op: id, Err: errs.Normalize(err)})
			return
		}
		var link LoginLink
		err = func() error {
			if principal.ViaNode != "" || principal.TokenHash != "" || !principal.Access.Owner || principal.Access.ReadOnly {
				failure := errs.New(errs.PermissionDenied, "local_owner_required", "浏览器登录链接需要本机主人")
				if err := authz.Audit(ctx, state.DB(), id, name, op.RiskAdmin, "denied", failure.Code); err != nil {
					return err
				}
				return failure
			}
			if err := authz.Audit(ctx, state.DB(), id, name, op.RiskAdmin, "allowed", ""); err != nil {
				return err
			}
			root := base()
			if root == "" {
				return errs.New(errs.Precondition, "client_face_disabled", "客户端面未开启，请在 config.toml 的 [listen] 中设置 client")
			}
			ticket, expires, err := links.issue(principal, time.Now())
			if err != nil {
				return err
			}
			link = LoginLink{URL: root + "/setup?t=" + ticket, ExpiresAt: expires.UTC()}
			return nil
		}()
		failure := errs.Normalize(err)
		if endErr := record.End(ctx, failure); endErr != nil && failure == nil {
			failure = errs.Normalize(endErr)
		}
		if failure != nil {
			failure.Op = id
			writeResult(w, op.Result{Op: id, Err: failure})
			return
		}
		writeResult(w, op.Result{Op: id, Data: link})
	}
}

// RequestLoginLink 经管理面申请一次性浏览器登录链接。
func RequestLoginLink(ctx context.Context, home string) (op.Result, error) {
	return callPrivate(ctx, home, "/client/login-link", struct{}{})
}
