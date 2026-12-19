package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/plugins/identity-keynode"
)

// KeynodeInitialization 是一次性恢复材料，只交付初始化命令的调用者。
type KeynodeInitialization struct {
	Directory   string `json:"directory"`
	RecoveryKey string `json:"recovery_key"`
}

func KeynodeInitialize(ctx context.Context, home string, deliver func(KeynodeInitialization) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	candidate, err := config.Load(filepath.Join(home, "config.toml"))
	if err != nil {
		return err
	}
	directory, err := configuredKeynodeDirectory(candidate.Values())
	if err != nil {
		return err
	}
	lock, err := offlineKeynodeHome(home)
	if err != nil {
		return err
	}
	defer lock.Close()
	return keynode.InitializeWithDelivery(directory, func(recovery string) error {
		return deliver(KeynodeInitialization{Directory: directory, RecoveryKey: recovery})
	})
}

// 初始化和恢复要求本Home停止服务，避免在仍暴露旧项目视图时安装运行密钥。
func offlineKeynodeHome(home string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Join(home, "run"), 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(home, "run", "daemon.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, errs.New(errs.Precondition, "keynode_requires_stopped_home", "初始化或恢复前请先停止本Home服务")
	}
	return lock, nil
}

func KeynodeRecover(ctx context.Context, home string, backup []byte, recovery string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	candidate, err := config.Load(filepath.Join(home, "config.toml"))
	if err != nil {
		return err
	}
	directory, err := configuredKeynodeDirectory(candidate.Values())
	if err != nil {
		return err
	}
	lock, err := offlineKeynodeHome(home)
	if err != nil {
		return err
	}
	defer lock.Close()
	return keynode.Recover(directory, backup, recovery)
}

type SecretAdminRequest struct {
	Ref   string `json:"ref,omitempty"`
	Value []byte `json:"value,omitempty"`
}

// SecretAdminResponse不进入普通操作结果缓存；Backup只包含密文和恢复封装。
type SecretAdminResponse struct {
	Op     ids.OpID        `json:"op"`
	Refs   []string        `json:"refs,omitempty"`
	Backup json.RawMessage `json:"backup,omitempty"`
	Err    *errs.Error     `json:"error,omitempty"`
}

func isLocalSecretOwner(principal authz.Principal) bool {
	return principal.ID != "" && principal.Client != "" && principal.ViaNode == "" && principal.TokenHash == "" && principal.Access.Owner && !principal.Access.ReadOnly
}

func secretAdminHandler(authenticator Authenticator, state *store.Store, record *obs.Recorder, vault *keynode.Vault, node, action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		principal, err := authenticator.Authenticate(r)
		if err != nil {
			writeResult(w, op.Result{Err: errs.Normalize(err)})
			return
		}
		ctx := authz.WithPrincipal(r.Context(), principal)
		id := ids.NewOp()
		name := "secret." + action
		ctx, err = record.Begin(ctx, obs.Meta{Op: id, Node: node, Module: "core", Name: name, Entry: "cli", Principal: principal.ID, Client: principal.Client})
		if err != nil {
			writeResult(w, op.Result{Op: id, Err: errs.Normalize(err)})
			return
		}
		response := SecretAdminResponse{Op: id}
		mutated := false
		err = func() error {
			if !isLocalSecretOwner(principal) {
				failure := errs.New(errs.PermissionDenied, "local_owner_required", "秘密管理需要本机已认证主人")
				if err := authz.Audit(ctx, state.DB(), id, name, op.RiskAdmin, "denied", failure.Code); err != nil {
					return err
				}
				return failure
			}
			if err := authz.Audit(ctx, state.DB(), id, name, op.RiskAdmin, "allowed", ""); err != nil {
				return err
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
			decoder.DisallowUnknownFields()
			var input SecretAdminRequest
			if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
				return errs.New(errs.InvalidInput, "secret_request_invalid", "秘密管理参数无效")
			}
			defer clear(input.Value)
			switch action {
			case "set":
				err := vault.Set(ctx, input.Ref, input.Value)
				mutated = err == nil
				return err
			case "delete":
				if input.Value != nil {
					return errs.New(errs.InvalidInput, "secret_request_invalid", "删除操作不能携带值")
				}
				err := vault.Delete(ctx, input.Ref)
				mutated = err == nil
				return err
			case "list", "backup":
				if input.Ref != "" || input.Value != nil {
					return errs.New(errs.InvalidInput, "secret_request_invalid", "读取元数据或备份不能携带引用和值")
				}
				var err error
				if action == "list" {
					response.Refs, err = vault.List(ctx, "")
				} else {
					response.Backup, err = vault.Backup(ctx)
				}
				return err
			default:
				return errs.New(errs.InvalidInput, "secret_action_invalid", "秘密管理动作无效")
			}
		}()
		failure := errs.Normalize(err)
		if endErr := record.End(ctx, failure); endErr != nil {
			if mutated {
				failure = errs.New(errs.UnknownOutcome, "secret_result_not_recorded", "秘密已更新但操作索引未完成，请核对原结果")
				failure.SideEffect = errs.SideEffectPossible
			} else if failure == nil {
				failure = errs.New(errs.Unavailable, "secret_result_not_recorded", "读取完成但操作索引未完成")
			}
		}
		if failure != nil {
			failure.Op = id
			writeResult(w, op.Result{Op: id, Err: failure})
			return
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			obs.Log(ctx).Warn("secret_response_delivery_failed")
		}
	}
}

func ManageSecrets(ctx context.Context, home, action string, input SecretAdminRequest) (SecretAdminResponse, error) {
	switch action {
	case "set", "delete", "list", "backup":
	default:
		return SecretAdminResponse{}, errs.New(errs.InvalidInput, "secret_action_invalid", "秘密管理动作无效")
	}
	unconfirmed := func() error {
		if action == "set" || action == "delete" {
			e := errs.New(errs.UnknownOutcome, "secret_write_outcome_unknown", "秘密更新响应未确认，请核对原结果后再操作")
			e.SideEffect = errs.SideEffectPossible
			return e
		}
		return errs.New(errs.Unavailable, "secret_response_invalid", "秘密管理入口未返回有效结果")
	}
	data, err := json.Marshal(input)
	if err != nil {
		return SecretAdminResponse{}, err
	}
	defer clear(data)
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", SocketPath(home))
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unimi/secrets/"+action, bytes.NewReader(data))
	if err != nil {
		return SecretAdminResponse{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Transport: transport, Timeout: 20 * time.Second}).Do(request)
	if err != nil {
		return SecretAdminResponse{}, unconfirmed()
	}
	defer response.Body.Close()
	var result SecretAdminResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, 20<<20)).Decode(&result); err != nil {
		return SecretAdminResponse{}, unconfirmed()
	}
	if result.Err != nil {
		return SecretAdminResponse{}, result.Err
	}
	if response.StatusCode != http.StatusOK || result.Op == "" {
		return SecretAdminResponse{}, unconfirmed()
	}
	return result, nil
}
