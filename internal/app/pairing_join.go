package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/resource"
	"github.com/wqfc09/unimi/core/core/resource/peer"
	"github.com/wqfc09/unimi/core/core/store"
)

// Join 在独占Home期间验证对端回执，再原子登记共享身份与节点信任。
// 邀请码只留在调用内存，恢复材料只有公开签名Claim。
func Join(ctx context.Context, home, node, code string) (_ peer.Receipt, retErr error) {
	invitation, err := peer.ParseInvitation(code)
	if err != nil {
		return peer.Receipt{}, err
	}
	if home == "" {
		return peer.Receipt{}, errs.New(errs.InvalidInput, "home_required", "配对必须显式指定Home")
	}
	if err := os.MkdirAll(filepath.Join(home, "run"), 0700); err != nil {
		return peer.Receipt{}, err
	}
	lock, err := os.OpenFile(filepath.Join(home, "run", "daemon.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return peer.Receipt{}, err
	}
	defer func() {
		if err := lock.Close(); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return peer.Receipt{}, fmt.Errorf("another process owns this Home: %w", err)
	}
	values := config.Bootstrap{Node: config.Node{ID: node, Profile: "minimal", Listen: "unix"}, Retention: config.DefaultRetention()}
	candidate, err := config.Load(filepath.Join(home, "config.toml"))
	hasConfig := err == nil
	if hasConfig {
		values = candidate.Values()
		if node != "" && node != values.Node.ID {
			return peer.Receipt{}, errs.New(errs.Conflict, "node_identity_conflict", "该Home已有不同节点身份")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return peer.Receipt{}, err
	}
	if hasConfig {
		if err := checkPairingRoute(invitation, values.Peers); err != nil {
			return peer.Receipt{}, err
		}
	}
	stored, found, err := config.StoredIdentity(ctx, filepath.Join(home, "state", "unimi.db"))
	if err != nil {
		return peer.Receipt{}, err
	}
	if found {
		if values.Node.ID != "" && values.Node.ID != stored {
			return peer.Receipt{}, errs.New(errs.Conflict, "node_identity_conflict", "该Home已有不同节点身份")
		}
		values.Node.ID = stored
	}
	if values.Node.ID == "" {
		values.Node.ID = "node_local"
	}
	node = values.Node.ID
	if kind, _, err := ids.Parse(node); err != nil || kind != ids.KindNode {
		return peer.Receipt{}, errs.New(errs.InvalidInput, "invalid_node", "节点必须使用合法node_标识")
	}
	state, err := store.Open(ctx, filepath.Join(home, "state", "unimi.db"), node)
	if err != nil {
		return peer.Receipt{}, err
	}
	defer func() {
		if err := state.Close(); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()
	if err := state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return checkJoinPrincipal(ctx, tx, invitation.Principal())
	}); err != nil {
		return peer.Receipt{}, err
	}
	configuration, err := config.New(ctx, state, values, nil, nil)
	if err != nil {
		return peer.Receipt{}, err
	}
	if configuration.Snapshot().Node.ID != node {
		return peer.Receipt{}, errs.New(errs.Conflict, "node_identity_conflict", "该Home已有不同节点身份")
	}
	if !hasConfig {
		if err := checkPairingRoute(invitation, configuration.Snapshot().Peers); err != nil {
			return peer.Receipt{}, err
		}
	}
	if _, err := resource.New(ctx, state, home, node, configuration.Snapshot().Node.Profile, "", nil); err != nil {
		return peer.Receipt{}, err
	}
	card, key, err := selfPairing(ctx, state, home)
	if err != nil {
		return peer.Receipt{}, err
	}
	claim, err := peer.MakeClaim(invitation, invitation.Principal(), card, key)
	if err != nil {
		return peer.Receipt{}, err
	}
	claims := filepath.Join(home, "state", "pairing-claims")
	if err := os.MkdirAll(claims, 0700); err != nil {
		return peer.Receipt{}, err
	}
	claimPath := filepath.Join(claims, claim.InvitationID+".json")
	data, err := os.ReadFile(claimPath)
	if err == nil {
		if json.Unmarshal(data, &claim) != nil {
			return peer.Receipt{}, errs.New(errs.Precondition, "pairing_claim_invalid", "原配对声明损坏，须保留该文件并人工处理")
		}
		if claim.Node != card {
			return peer.Receipt{}, errs.New(errs.Conflict, "pairing_identity_conflict", "原配对声明属于不同本机身份")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		data, _ := json.Marshal(claim)
		file, err := os.OpenFile(claimPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return peer.Receipt{}, err
		}
		_, writeErr := file.Write(data)
		syncErr := file.Sync()
		closeErr := file.Close()
		if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
			return peer.Receipt{}, err
		}
		dir, err := os.Open(claims)
		if err != nil {
			return peer.Receipt{}, err
		}
		if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
			return peer.Receipt{}, err
		}
	} else {
		return peer.Receipt{}, err
	}
	receipt, err := peer.Pair(ctx, invitation, claim)
	if err != nil {
		return peer.Receipt{}, err
	}
	manager, err := peer.NewInvitations(ctx, state, card, key)
	if err != nil {
		return peer.Receipt{}, err
	}
	err = state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := checkJoinPrincipal(ctx, tx, invitation.Principal()); err != nil {
			return err
		}
		var total int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM authz_principal`).Scan(&total); err != nil {
			return err
		}
		if total == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,?,1,?)`, invitation.Principal(), "本机主人", time.Now().UnixMilli()); err != nil {
				return err
			}
		}
		return manager.Confirm(ctx, invitation, claim, receipt)
	})
	return receipt, err
}

// 邀请中只有主机和公钥指纹，尚无可信节点编号。按显式配置的主机核对。
func checkPairingRoute(invitation peer.Invitation, routes []config.PeerRoute) error {
	endpoint, _ := url.Parse(invitation.Address())
	for _, route := range routes {
		if !route.ProxyOnly {
			continue
		}
		target, _ := url.Parse(route.URL)
		if strings.EqualFold(strings.TrimSuffix(endpoint.Hostname(), "."), strings.TrimSuffix(target.Hostname(), ".")) {
			return errs.New(errs.Unavailable, "pairing_direct_forbidden", "该主机仅允许代理，配对需要获准的独立入口")
		}
	}

	return nil
}
