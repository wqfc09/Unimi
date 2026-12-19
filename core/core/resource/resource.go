// Package resource 管理本机节点身份、已登记工作区与本机逻辑地址。
package resource

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/replica"
	"github.com/wqfc09/unimi/core/contract/roles/source"
	"github.com/wqfc09/unimi/core/core/authz/nodekey"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/store"
)

var pathName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]*$`)

// Manager 只处理当前节点与显式文件根内的登记；不负责节点通道或快照实现。
type Manager struct {
	state              *store.Store
	node               string
	home               string
	checkoutRoot       string
	candidateRoot      string
	root               string
	realRoot           string
	source             source.Source
	replica            replica.Materializer
	replicaCleaner     replica.Cleaner
	replicaSubmitLocks sync.Map // map[replica_id]*sync.Mutex，进程内串行同一 Replica 提交
	closeNode          func(string)
}

// BindReplicaMaterializer attaches the trusted provider used by candidate
// submission. Core keeps ownership, version and candidate facts authoritative;
// the provider only supplies a ChangeSet and manages its private lease.
func (m *Manager) BindReplicaMaterializer(provider replica.Materializer) {
	m.replica = provider
	if cleaner, ok := provider.(replica.Cleaner); ok {
		m.replicaCleaner = cleaner
	} else {
		m.replicaCleaner = nil
	}
}

// Node 是真实的本机身份；端点与健康探测尚未接入。
type Node struct {
	ID        string   `json:"id"`
	Label     string   `json:"label"`
	PathName  string   `json:"path_name"`
	PublicKey string   `json:"pubkey"`
	Profile   string   `json:"profile"`
	Lifecycle string   `json:"lifecycle"`
	Trust     string   `json:"trust"`
	Platform  string   `json:"platform"`
	CanActFor []string `json:"can_act_for"`
	IsSelf    bool     `json:"is_self"`
	State     string   `json:"state"`
}

// Workspace 是登记信息；本机源路径仅供进程内文件路由使用。
type Workspace struct {
	ID             string  `json:"id"`
	Label          string  `json:"label"`
	PathName       string  `json:"path_name"`
	Kind           string  `json:"kind"`
	AuthorityNode  string  `json:"authority_node"`
	NodePathName   string  `json:"node_path_name"`
	SourceKind     string  `json:"source_kind"`
	SourcePath     string  `json:"-"`
	State          string  `json:"state"`
	AuthorityState string  `json:"authority_state"`
	LatestSnapshot *string `json:"latest_snapshot"`
	LiveRevision   *string `json:"live_revision"`
	Version        int64   `json:"version"`
	CreatedAt      int64   `json:"created_at"`
}

// New 绑定已加载的本机 source；空根与空 source 允许仅初始化节点身份。
func New(ctx context.Context, state *store.Store, home, node, profile, workspaceRoot string, src source.Source) (*Manager, error) {
	kind, _, err := ids.Parse(node)
	if err != nil || kind != ids.KindNode || state == nil || home == "" {
		return nil, errs.New(errs.InvalidInput, "invalid_resource_identity", "资源管理器需要数据库、Home 与有效节点 ID")
	}
	switch profile {
	case "agent", "storage", "relay", "minimal":
	default:
		return nil, errs.New(errs.InvalidInput, "invalid_node_profile", "节点配置档无效")
	}
	home, err = filepath.Abs(home)
	if err != nil {
		return nil, errs.Wrap(err, errs.InvalidInput, "invalid_resource_home", "资源 Home 路径无效")
	}
	if canonicalHome, canonicalErr := filepath.EvalSymlinks(home); canonicalErr == nil {
		home = canonicalHome
	} else if !errors.Is(canonicalErr, os.ErrNotExist) {
		return nil, errs.Wrap(canonicalErr, errs.Precondition, "resource_home_unavailable", "资源 Home 路径不可解析")
	}
	m := &Manager{state: state, node: node, home: home, checkoutRoot: filepath.Join(home, "checkouts"), candidateRoot: filepath.Join(home, "candidates"), source: src}
	if workspaceRoot != "" || src != nil {
		if workspaceRoot == "" || src == nil || src.Kind() != "local" {
			return nil, errs.New(errs.Precondition, "local_source_required", "本机文件根需要已加载的 local source.access")
		}
		m.root, err = filepath.Abs(workspaceRoot)
		if err != nil {
			return nil, err
		}
		m.realRoot, err = filepath.EvalSymlinks(m.root)
		if err != nil {
			return nil, errs.Wrap(err, errs.Precondition, "workspace_root_unavailable", "显式工作根不可用")
		}
		info, err := src.Stat(ctx, m.root)
		if err != nil {
			return nil, err
		}
		if !info.IsDir {
			return nil, errs.New(errs.InvalidInput, "not_directory", "显式工作根必须为目录")
		}
	}
	if err := m.initializeNode(ctx, filepath.Join(home, "state", "node-key.pem"), profile); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Manager) initializeNode(ctx context.Context, keyPath, profile string) error {
	return m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var ownID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM res_node WHERE is_self=1 LIMIT 1`).Scan(&ownID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if ownID != "" && ownID != m.node {
			return errs.New(errs.Precondition, "node_identity_changed", "本 Home 已绑定其他节点身份")
		}
		var n Node
		err = tx.QueryRowContext(ctx, `SELECT id,pubkey,path_name,is_self,state,profile FROM res_node WHERE id=?`, m.node).Scan(&n.ID, &n.PublicKey, &n.PathName, &n.IsSelf, &n.State, &n.Profile)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if exists && (!n.IsSelf || n.State != "trusted") {
			return errs.New(errs.Precondition, "node_identity_conflict", "已有节点记录无法作为本机身份使用")
		}
		key, err := nodekey.LoadOrCreate(keyPath, !exists)
		if err != nil {
			return err
		}
		if exists {
			if key.Public() != n.PublicKey {
				return errs.New(errs.Precondition, "node_key_mismatch", "节点公钥与本机密钥不匹配，需要恢复原身份")
			}
			if !pathName.MatchString(n.PathName) {
				return errs.New(errs.Precondition, "invalid_node_path_name", "已有节点路径名无效，需要人工处理")
			}
			if n.Profile == profile {
				return nil
			}
			if _, err := tx.ExecContext(ctx, `UPDATE res_node SET profile=? WHERE id=?`, profile, m.node); err != nil {
				return err
			}
			return m.emit(ctx, event.NodeStateChanged, m.node, map[string]any{"state": "trusted", "profile": profile})
		}
		name := strings.ReplaceAll(strings.TrimPrefix(m.node, "node_"), "_", "-")
		if name[0] < 'a' || name[0] > 'z' {
			name = "node-" + name
		}
		var collision int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM res_node WHERE path_name=?`, name).Scan(&collision); err != nil {
			return err
		}
		if collision != 0 {
			return errs.New(errs.Conflict, "node_path_name_exists", "节点路径名已被占用")
		}
		platform := runtime.GOOS
		if platform == "darwin" {
			platform = "macos"
		}
		if platform != "macos" && platform != "linux" && platform != "windows" {
			return errs.New(errs.Precondition, "platform_unsupported", "当前平台尚未支持节点登记")
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,can_act_for,platform,is_self,state,trusted_at) VALUES (?,?,?,?,?,'[]',?,1,'trusted',?)`, m.node, m.node, name, key.Public(), profile, platform, time.Now().UTC().UnixMilli())
		if err != nil {
			return err
		}
		return m.emit(ctx, event.NodeStateChanged, m.node, map[string]any{"state": "trusted", "path_name": name, "profile": profile})
	})
}

// Nodes 返回本 Home 的真实本机记录；不推测远端信任或端点状态。
func (m *Manager) Nodes(ctx context.Context) ([]Node, error) {
	var n Node
	var principals string
	err := m.state.DB().QueryRowContext(ctx, `SELECT id,label,path_name,pubkey,profile,lifecycle,trust,platform,can_act_for,is_self,state FROM res_node WHERE id=? AND is_self=1`, m.node).Scan(&n.ID, &n.Label, &n.PathName, &n.PublicKey, &n.Profile, &n.Lifecycle, &n.Trust, &n.Platform, &principals, &n.IsSelf, &n.State)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(principals), &n.CanActFor); err != nil {
		return nil, err
	}
	return []Node{n}, nil
}

const workspaceSelect = `SELECT w.id,w.label,w.path_name,w.kind,w.authority_node,n.path_name,w.source_kind,w.source_path,w.state,w.authority_state,w.latest_snapshot,w.live_revision,w.version,w.created_at FROM res_workspace w JOIN res_node n ON n.id=w.authority_node`

type scanner interface{ Scan(...any) error }

func scanWorkspace(row scanner) (Workspace, error) {
	var w Workspace
	err := row.Scan(&w.ID, &w.Label, &w.PathName, &w.Kind, &w.AuthorityNode, &w.NodePathName, &w.SourceKind, &w.SourcePath, &w.State, &w.AuthorityState, &w.LatestSnapshot, &w.LiveRevision, &w.Version, &w.CreatedAt)
	return w, err
}

// Workspace 查询登记，不赋予远端访问或文件操作权限。
func (m *Manager) Workspace(ctx context.Context, id string) (Workspace, error) {
	w, err := scanWorkspace(m.state.DB().QueryRowContext(ctx, workspaceSelect+` WHERE w.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Workspace{}, errs.New(errs.NotFound, "workspace_not_found", "工作区尚未登记")
	}
	return w, err
}

func (m *Manager) emit(ctx context.Context, kind, resource string, data any) error {
	return m.emitVersion(ctx, kind, resource, "", data)
}

func (m *Manager) emitVersion(ctx context.Context, kind, resource, version string, data any) error {
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return m.state.Emit(ctx, event.Event{Type: kind, Resource: resource, ResourceVersion: version, Op: obs.Context(ctx).Op, Data: encoded})
}

func inside(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// canonicalPath 跟随现有路径的符号链接；未创建的叶路径仍按现有父目录验证边界。
func canonicalPath(path string) (string, error) {
	current := path
	var missing []string
	for {
		canonical, err := filepath.EvalSymlinks(current)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				canonical = filepath.Join(canonical, missing[i])
			}
			return canonical, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", errs.Wrap(err, errs.Precondition, "path_unavailable", "无法解析本机路径")
		}
		// 悬空链接不能作为可创建路径，避免把链接目标误作普通叶路径。
		if info, lstatErr := os.Lstat(current); lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", errs.New(errs.PermissionDenied, "symlink_unavailable", "无法确认符号链接目标的工作区边界")
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", errs.Wrap(err, errs.Precondition, "path_unavailable", "无法解析本机路径")
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}
