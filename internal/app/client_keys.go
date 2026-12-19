package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/store"
)

// ClientKeyResponse仅由专用秘密响应入口交付，不能传给普通操作幂等缓存。
type ClientKeyResponse struct {
	Op     ids.OpID          `json:"op"`
	Key    string            `json:"key"`
	Client authz.TokenClient `json:"client"`
}
type clientRevokeInput struct {
	Client string `json:"client"`
}

func clientKeysHandler(authenticator Authenticator, state *store.Store, record *obs.Recorder, tokens *authz.Tokens, node, action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		principal, err := authenticator.Authenticate(r)
		if err != nil {
			writeResult(w, op.Result{Err: errs.Normalize(err)})
			return
		}
		ctx := authz.WithPrincipal(r.Context(), principal)
		id := ids.NewOp()
		name := "authz.client." + action
		ctx, err = record.Begin(ctx, obs.Meta{Op: id, Node: node, Module: "core", Name: name, Entry: "cli", Principal: principal.ID, Client: principal.Client})
		if err != nil {
			writeResult(w, op.Result{Op: id, Err: errs.Normalize(err)})
			return
		}
		var issued authz.IssuedToken
		var data any
		err = func() error {
			if principal.ViaNode != "" || principal.TokenHash != "" || !principal.Access.Owner || principal.Access.ReadOnly {
				failure := errs.New(errs.PermissionDenied, "local_owner_required", "API key管理需要本机已认证主人")
				if err := authz.Audit(ctx, state.DB(), id, name, op.RiskAdmin, "denied", failure.Code); err != nil {
					return err
				}
				return failure
			}
			if err := authz.Audit(ctx, state.DB(), id, name, op.RiskAdmin, "allowed", ""); err != nil {
				return err
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
			decoder.DisallowUnknownFields()
			switch action {
			case "issue":
				var input authz.TokenIssueOptions
				if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
					return errs.New(errs.InvalidInput, "client_request_invalid", "客户端签发参数无效")
				}
				var err error
				issued, err = tokens.Issue(ctx, input)
				return err
			case "list":
				var input struct{}
				if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
					return errs.New(errs.InvalidInput, "client_request_invalid", "客户端列表参数无效")
				}
				var err error
				data, err = tokens.List(ctx)
				return err
			case "revoke":
				var input clientRevokeInput
				if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
					return errs.New(errs.InvalidInput, "client_request_invalid", "客户端撤销参数无效")
				}
				if err := tokens.Revoke(ctx, input.Client); err != nil {
					return err
				}
				data = map[string]any{"client": input.Client, "revoked": true}
				return nil
			}
			return errs.New(errs.InvalidInput, "client_action_invalid", "客户端管理动作无效")
		}()
		failure := errs.Normalize(err)
		if endErr := record.End(ctx, failure); endErr != nil {
			failure = errs.New(errs.UnknownOutcome, "client_result_not_recorded", "客户端管理操作已结束但索引记录失败，请检查客户端列表")
			failure.SideEffect = errs.SideEffectPossible
		}
		if failure != nil {
			failure.Op = id
			writeResult(w, op.Result{Op: id, Err: failure})
			return
		}
		if action == "issue" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ClientKeyResponse{Op: id, Key: issued.Key, Client: issued.Client})
			return
		}
		writeResult(w, op.Result{Op: id, Data: data})
	}
}

// IssueClientKey只读取专用秘密响应；调用方必须直接交付Key，不能记录整个返回值。
func IssueClientKey(ctx context.Context, home string, input authz.TokenIssueOptions) (ClientKeyResponse, error) {
	data, err := json.Marshal(input)
	if err != nil {
		return ClientKeyResponse{}, err
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", SocketPath(home))
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unimi/client/issue", bytes.NewReader(data))
	if err != nil {
		return ClientKeyResponse{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Transport: transport, Timeout: 20 * time.Second}).Do(request)
	if err != nil {
		return ClientKeyResponse{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		var result op.Result
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
			return ClientKeyResponse{}, err
		}
		if result.Err == nil {
			return ClientKeyResponse{}, errs.New(errs.Unavailable, "client_response_invalid", "签发入口未返回有效结果")
		}
		return ClientKeyResponse{}, result.Err
	}
	var issued ClientKeyResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, 32<<10)).Decode(&issued); err != nil {
		return ClientKeyResponse{}, err
	}
	if issued.Key == "" || issued.Client.ID == "" {
		return ClientKeyResponse{}, errs.New(errs.Unavailable, "client_response_invalid", "签发入口未返回完整客户端与key")
	}
	return issued, nil
}
func ListClientKeys(ctx context.Context, home string) (op.Result, error) {
	return callPrivate(ctx, home, "/client/list", struct{}{})
}
func RevokeClientKey(ctx context.Context, home, client string) (op.Result, error) {
	return callPrivate(ctx, home, "/client/revoke", clientRevokeInput{Client: client})
}
