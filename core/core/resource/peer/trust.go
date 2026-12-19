// Package peer 实现节点握手与临时邀请码；网络入口和用户委托由调用方负责。
package peer

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/store"
)

// Card 仅含节点公开身份；不携带 can_act_for 或本机用户权限。
type Card struct {
	Node      string `json:"node"`
	PublicKey string `json:"pubkey"`
	Label     string `json:"label"`
	PathName  string `json:"path_name"`
	Profile   string `json:"profile"`
	Platform  string `json:"platform"`
}

var pathName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]*$`)

func publicBytes(public string) ([]byte, error) {
	encoded, ok := strings.CutPrefix(public, "ed25519:")
	decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if !ok || err != nil || len(decoded) != ed25519.PublicKeySize || base64.StdEncoding.EncodeToString(decoded) != encoded {
		return nil, errs.New(errs.InvalidInput, "node_public_key_invalid", "节点公钥格式无效")
	}
	return decoded, nil
}

// Fingerprint 返回邀请码与 TLS 钉扎使用的 SHA-256 公钥指纹。
func Fingerprint(public string) (string, error) {
	data, err := publicBytes(public)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

func (c Card) validate() error {
	kind, _, err := ids.Parse(c.Node)
	if err != nil || kind != ids.KindNode || c.Label == "" || !pathName.MatchString(c.PathName) {
		return errs.New(errs.InvalidInput, "pairing_identity_invalid", "配对需要有效节点身份与路径名")
	}
	if _, err := publicBytes(c.PublicKey); err != nil {
		return err
	}
	switch c.Profile {
	case "agent", "storage", "relay", "minimal":
	default:
		return errs.New(errs.InvalidInput, "invalid_node_profile", "节点配置档无效")
	}
	switch c.Platform {
	case "macos", "linux", "wsl", "windows":
	default:
		return errs.New(errs.InvalidInput, "platform_unsupported", "节点平台无效")
	}
	return nil
}

// Trust 查找固定的节点公钥，撤销记录不会被握手自动恢复。
type Trust struct{ state *store.Store }

func NewTrust(state *store.Store) *Trust { return &Trust{state: state} }

func (t *Trust) PublicKey(ctx context.Context, node string) (string, error) {
	var public, state string
	err := t.state.DB().QueryRowContext(ctx, `SELECT pubkey,state FROM res_node WHERE id=?`, node).Scan(&public, &state)
	if errors.Is(err, sql.ErrNoRows) || err == nil && state != "trusted" {
		return "", errs.New(errs.PermissionDenied, "node_untrusted", "节点未知或已撤销")
	}
	return public, err
}

// Principal 只为实时可信且公钥匹配的节点建立已登记、可代表的用户身份。
func (t *Trust) Principal(ctx context.Context, node, pinnedPublic, principal string) (authz.Principal, error) {
	var public, state, raw string
	var owner sql.NullBool
	err := t.state.DB().QueryRowContext(ctx, `SELECT n.pubkey,n.state,n.can_act_for,p.is_owner FROM res_node n LEFT JOIN authz_principal p ON p.id=? WHERE n.id=?`, principal, node).Scan(&public, &state, &raw, &owner)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (state != "trusted" || public != pinnedPublic) {
		return authz.Principal{}, errs.New(errs.PermissionDenied, "node_untrusted", "来源节点未知、已撤销或公钥不匹配")
	}
	if err != nil {
		return authz.Principal{}, errs.Wrap(err, errs.Unavailable, "node_identity_unavailable", "无法读取来源节点身份")
	}
	var represented []string
	if err := json.Unmarshal([]byte(raw), &represented); err != nil {
		return authz.Principal{}, errs.New(errs.Unavailable, "invalid_representatives", "节点代表关系无法解码")
	}
	if !owner.Valid {
		return authz.Principal{}, errs.New(errs.PermissionDenied, "principal_unknown", "目标节点尚未登记该用户")
	}
	if !slices.Contains(represented, principal) {
		return authz.Principal{}, errs.New(errs.PermissionDenied, "principal_not_represented", "来源节点不能代表该用户")
	}
	return authz.Principal{ID: principal, ViaNode: node, Access: authz.Access{Owner: owner.Bool}}, nil
}

// SyncPrincipal authenticates the node and the locally known principal but
// deliberately does not consult can_act_for. sync.* authorization is checked
// separately against the expiring, resource-scoped sync delegation table.
func (t *Trust) SyncPrincipal(ctx context.Context, node, pinnedPublic, principal string) (authz.Principal, error) {
	var public, state string
	err := t.state.DB().QueryRowContext(ctx, `SELECT pubkey,state FROM res_node WHERE id=?`, node).Scan(&public, &state)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (state != "trusted" || public != pinnedPublic) {
		return authz.Principal{}, errs.New(errs.PermissionDenied, "node_untrusted", "来源节点未知、已撤销或公钥不匹配")
	}
	if err != nil {
		return authz.Principal{}, errs.Wrap(err, errs.Unavailable, "node_identity_unavailable", "无法读取来源节点身份")
	}
	if kind, _, err := ids.Parse(principal); err != nil || kind != ids.KindPrincipal {
		return authz.Principal{}, errs.New(errs.PermissionDenied, "principal_unknown", "同步请求主体标识无效")
	}
	return authz.Principal{ID: principal, ViaNode: node}, nil
}

func saveTrust(ctx context.Context, tx *sql.Tx, card Card) error {
	var public, state, name string
	var self bool
	err := tx.QueryRowContext(ctx, `SELECT pubkey,state,path_name,is_self FROM res_node WHERE id=?`, card.Node).Scan(&public, &state, &name, &self)
	if err == nil {
		if self || public != card.PublicKey || state != "trusted" || name != card.PathName {
			return errs.New(errs.Conflict, "pairing_identity_conflict", "已有节点身份、公钥或撤销状态冲突，需要人工处理")
		}
		// Pairing is the explicit enrollment boundary. Ordinary event traffic
		// never creates scheduler rows.
		_, err = tx.ExecContext(ctx, `INSERT INTO sync_peer(peer,mode,stale) VALUES(?,'idle',0) ON CONFLICT(peer) DO NOTHING`, card.Node)
		return err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var occupied int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM res_node WHERE path_name=?`, card.PathName).Scan(&occupied); err != nil {
		return err
	}
	if occupied != 0 {
		return errs.New(errs.Conflict, "node_path_name_exists", "节点路径名已被占用")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES(?,?,?,?,?,?,0,'trusted',?)`, card.Node, card.Label, card.PathName, card.PublicKey, card.Profile, card.Platform, time.Now().UTC().UnixMilli())
	if err != nil {
		return err
	}
	// A successful explicit pairing starts in idle mode. Events received later
	// may only update an already configured row.
	_, err = tx.ExecContext(ctx, `INSERT INTO sync_peer(peer,mode,stale) VALUES(?,'idle',0) ON CONFLICT(peer) DO NOTHING`, card.Node)
	return err
}

func principalExists(ctx context.Context, tx *sql.Tx, principal string) error {
	var present int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM authz_principal WHERE id=?`, principal).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return errs.New(errs.Conflict, "pairing_principal_conflict", "本机没有指定共享身份，禁止自动合并或创建用户")
	}
	return err
}
