package files

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
)

//go:embed migrations/0001_checkout.sql
var checkoutSchema string

// CheckoutConfig 只由可信装配层提供；SourceRoots 为已登记的本机源码根。
type CheckoutConfig struct {
	Root        string
	SourceRoots []string
	Node        string // 可选；生产装配传入本机节点，测试 fixture 可省略。
	Requester   func(context.Context) (string, error)
	// SourceRevision 由 Core 装配，用于捕获改动前核对当前权威源。
	SourceRevision func(context.Context, string) (string, error)
}

// WorkspaceCheckoutInput 是公开 workspace.checkout 的输入。
// Checkout ID 与目标路径由可信宿主生成，调用者不能注入本机路径。
type WorkspaceCheckoutInput struct {
	Workspace string `json:"workspace" pattern:"^ws_[a-z0-9_]+$"`
	Snapshot  string `json:"snapshot" pattern:"^S-[A-Za-z0-9+_-]+$"`
}

// CheckoutRequest 的 ID 由可信入口生成或由 Agent 预先绑定，不接受调用者目标路径。
type CheckoutRequest struct {
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
	Snapshot  string `json:"snapshot"`
	Requester string `json:"requester"`
}

type CheckoutRecord struct {
	CheckoutRequest
	Method              string  `json:"method"`
	Location            string  `json:"location"`
	Freshness           string  `json:"freshness"`
	Path                string  `json:"-"`
	PathRef             string  `json:"path_ref"`
	BaseResourceVersion *string `json:"base_resource_version,omitempty"`
	BaseSourceRevision  *string `json:"base_source_revision,omitempty"`
	CreatedAt           int64   `json:"created_at"`
	ReleasedAt          *int64  `json:"released_at,omitempty"`
	replicaID           string
}

// CheckoutManager 由可信 app 组合；公开入口只返回受控取件引用，不暴露宿主绝对路径。
type CheckoutManager struct {
	store          host.Store
	snapshots      snapshot.Store
	resources      host.ResourceReader
	root           string
	node           string
	requester      func(context.Context) (string, error)
	sourceRevision func(context.Context, string) (string, error)
	snapshotFetch  transportrole.SnapshotFetcher
}

func NewCheckoutManager(ctx context.Context, store host.Store, snapshots snapshot.Store, resources host.ResourceReader, cfg CheckoutConfig) (*CheckoutManager, error) {
	if store == nil || snapshots == nil || resources == nil || len(cfg.SourceRoots) == 0 || snapshots.Location() == "" {
		return nil, errs.New(errs.InvalidInput, "checkout_dependencies_required", "私有取件需要存储、固定快照位置、资源读取器与本机源码根")
	}
	root, err := checkoutDirectory(cfg.Root)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0077 != 0 {
		return nil, errs.New(errs.Precondition, "checkout_root_not_private", "私有取件根目录不能授予组或其他用户访问权限")
	}
	for _, source := range cfg.SourceRoots {
		path, err := checkoutDirectory(source)
		if err != nil {
			return nil, err
		}
		if checkoutContains(path, root) || checkoutContains(root, path) {
			return nil, errs.New(errs.Precondition, "checkout_source_overlap", "私有取件根目录不能与用户源码目录交叠")
		}
	}
	if err := store.Tx(ctx, func(tx host.Tx) error {
		_, err := tx.ExecContext(ctx, checkoutSchema)
		return err
	}); err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "checkout_schema_unavailable", "无法准备取件登记表")
	}
	if err := ensureCheckoutColumn(ctx, store, "base_resource_version", "INTEGER"); err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "checkout_schema_unavailable", "无法升级取件登记表")
	}
	if err := ensureCheckoutColumn(ctx, store, "base_source_revision", "TEXT"); err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "checkout_schema_unavailable", "无法升级取件登记表")
	}
	if err := ensureCheckoutColumn(ctx, store, "replica_id", "TEXT"); err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "checkout_schema_unavailable", "无法升级取件登记表")
	}
	for _, column := range []struct{ name, typ string }{{"baseline_manifest_ref", "TEXT"}, {"work_ref", "TEXT"}, {"verified_source_revision", "TEXT"}} {
		if err := ensureFilesystemReplicaColumn(ctx, store, column.name, column.typ); err != nil {
			return nil, errs.Wrap(err, errs.Unavailable, "replica_schema_unavailable", "无法升级 Replica 登记表")
		}
	}
	if err := ensureFilesystemReplicaBaselineColumn(ctx, store, "resource_version", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "replica_schema_unavailable", "无法升级 Replica 基线登记表")
	}
	// One Workspace may have several independent child-Agent Replicas. The
	// old compatibility index reserved the whole Workspace for one active
	// Replica and would strand a second child after a failed restore.
	if err := dropSingleReplicaWorkspaceIndex(ctx, store); err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "replica_schema_unavailable", "无法升级 Replica 并行登记表")
	}
	return &CheckoutManager{store: store, snapshots: snapshots, resources: resources, root: root, node: cfg.Node, requester: cfg.Requester, sourceRevision: cfg.SourceRevision}, nil
}

// BindSourceRevision attaches the Core authoritative source reader after
// plugin provisioning has completed. It is only called by the trusted app
// assembly before the public dispatcher starts serving requests.
func (m *CheckoutManager) BindSourceRevision(fn func(context.Context, string) (string, error)) {
	m.sourceRevision = fn
}

// BindSnapshotFetcher attaches the trusted Node-to-Node Storage seam. The
// fetcher does not receive leases, secrets, or host paths; Core/provider code
// keeps those boundaries local to the target Node.
func (m *CheckoutManager) BindSnapshotFetcher(fetcher transportrole.SnapshotFetcher) error {
	if fetcher == nil {
		return errs.New(errs.InvalidInput, "snapshot_fetcher_required", "跨节点快照获取需要可信传输实现")
	}
	if m.snapshotFetch != nil {
		return errs.New(errs.Conflict, "snapshot_fetcher_exists", "跨节点快照获取器已经绑定")
	}
	m.snapshotFetch = fetcher
	return nil
}

// Definitions 暴露可信装配提供的 workspace.checkout；提交候选仍由 Core
// 的 workspace.submit 负责，避免把私有载荷路径暴露给调用者。
func (m *CheckoutManager) Definitions() []op.Def {
	return []op.Def{{Name: "workspace.checkout", Summary: "按显式快照建立私有取件副本", Risk: op.RiskRead, Mode: op.ModeWork, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Input: WorkspaceCheckoutInput{}, Output: CheckoutRecord{}, Resource: func(args any) []string {
		return []string{args.(WorkspaceCheckoutInput).Workspace}
	}, Handler: func(ctx context.Context, args any, w host.WorkHandle) (any, error) {
		in := args.(WorkspaceCheckoutInput)
		if m.requester == nil {
			return nil, errs.New(errs.Precondition, "checkout_requester_unavailable", "公开取件尚未绑定认证请求者")
		}
		requester, err := m.requester(ctx)
		if err != nil {
			return nil, err
		}
		if err := m.publicWorkspace(ctx, in.Workspace); err != nil {
			return nil, err
		}
		if existing, found, err := m.activeCheckout(ctx, in.Workspace, in.Snapshot, requester); err != nil {
			return nil, err
		} else if found {
			existing.Path = ""
			return existing, nil
		}
		request := CheckoutRequest{ID: "co_" + ulid.Make().String(), Workspace: in.Workspace, Snapshot: in.Snapshot, Requester: requester}
		record, err := m.Checkout(ctx, request, w)
		if err != nil {
			return nil, err
		}
		record.Path = ""
		return record, nil
	}}}
}

func (m *CheckoutManager) publicWorkspace(ctx context.Context, id string) error {
	workspace, err := m.resources.Get(ctx, host.ResourceRef{Kind: string(ids.KindWorkspace), ID: id})
	if err != nil {
		return err
	}
	var data host.WorkspaceData
	if err := json.Unmarshal(workspace.Data, &data); err != nil {
		return errs.Wrap(err, errs.Unavailable, "workspace_data_invalid", "工作区登记不可解析")
	}
	if data.State != "active" || (data.Kind != "" && data.Kind != "plain") || (data.SourceKind != "" && data.SourceKind != "local") || len(data.LocalDirs) != 0 {
		return errs.New(errs.Precondition, "checkout_workspace_unsupported", "当前取件只支持本机在线 plain 工作区")
	}
	if m.node != "" && workspace.Node != m.node {
		return errs.New(errs.Precondition, "not_authority", "只有本机在线权威节点能执行取件")
	}
	if data.AuthorityState != "" && data.AuthorityState != "online" {
		return errs.New(errs.Precondition, "not_authority", "只有在线权威节点能执行取件")
	}
	return nil
}

// Checkout 只执行首次已占位的恢复；blocked 重入必须交给原 Work 对账。
func (m *CheckoutManager) Checkout(ctx context.Context, in CheckoutRequest, w host.WorkHandle) (CheckoutRecord, error) {
	return m.checkout(ctx, in, w, false)
}

// checkout 在本地取件与显式跨节点准备之间共享固定快照核验和恢复。
func (m *CheckoutManager) checkout(ctx context.Context, in CheckoutRequest, w host.WorkHandle, allowRemote bool) (CheckoutRecord, error) {
	if err := validateCheckoutRequest(in); err != nil {
		return CheckoutRecord{}, err
	}
	if w == nil {
		return CheckoutRecord{}, errs.New(errs.Precondition, "work_required", "取件恢复必须绑定原始 Work")
	}
	if record, err := m.record(ctx, in.ID); err == nil {
		return m.reuse(in, record)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return CheckoutRecord{}, err
	}
	workspace, err := m.resources.Get(ctx, host.ResourceRef{Kind: string(ids.KindWorkspace), ID: in.Workspace})
	if err != nil {
		return CheckoutRecord{}, err
	}
	var workspaceData host.WorkspaceData
	if err := json.Unmarshal(workspace.Data, &workspaceData); err != nil {
		return CheckoutRecord{}, errs.Wrap(err, errs.Unavailable, "workspace_data_invalid", "工作区登记不可解析")
	}
	if workspaceData.State != "active" {
		return CheckoutRecord{}, errs.New(errs.Precondition, "workspace_inactive", "只能为活动工作区创建取件副本")
	}
	remoteSource := allowRemote && m.node != "" && workspace.Node != "" && workspace.Node != m.node && workspaceData.SourceKind == "remote"
	if (workspaceData.Kind != "" && workspaceData.Kind != "plain") || (workspaceData.SourceKind != "" && workspaceData.SourceKind != "local" && !remoteSource) {
		return CheckoutRecord{}, errs.New(errs.Precondition, "checkout_workspace_kind_unsupported", "当前取件只支持本机 plain 工作区")
	}
	if len(workspaceData.LocalDirs) != 0 {
		return CheckoutRecord{}, errs.New(errs.Precondition, "checkout_local_dirs_unsupported", "当前取件只支持 local_dirs 为空的工作区")
	}
	if !allowRemote && m.node != "" && workspace.Node != m.node {
		return CheckoutRecord{}, errs.New(errs.Precondition, "not_authority", "只有本机在线权威节点能执行取件")
	}
	if workspaceData.AuthorityState != "" && workspaceData.AuthorityState != "online" {
		return CheckoutRecord{}, errs.New(errs.Precondition, "not_authority", "只有在线权威节点能执行取件")
	}
	snapshotData, err := m.registeredSnapshot(ctx, in.Workspace, in.Snapshot)
	if err != nil {
		return CheckoutRecord{}, err
	}
	available, err := m.snapshots.List(ctx, in.Workspace)
	if err != nil {
		return CheckoutRecord{}, err
	}
	found := false
	for _, item := range available {
		if item.Snapshot == in.Snapshot {
			found = true
			break
		}
	}
	if !found {
		return CheckoutRecord{}, errs.New(errs.NotFound, "checkout_snapshot_not_found", "指定快照在固定存放位置不可见")
	}
	baseResourceVersion := strconv.FormatInt(workspace.Version, 10)
	record := CheckoutRecord{CheckoutRequest: in, Method: "blocked", Location: m.snapshots.Location(), Freshness: "available", Path: filepath.Join(m.root, in.ID), PathRef: in.ID, BaseResourceVersion: &baseResourceVersion, BaseSourceRevision: snapshotData.SourceRevision, CreatedAt: time.Now().UTC().UnixMilli()}
	var inserted bool
	if err := m.store.Tx(ctx, func(tx host.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO p_filesystem_checkout(id,workspace,snapshot,requester,method,location,freshness,path,base_resource_version,base_source_revision,created_at) VALUES(?,?,?,?,'blocked',?,'available',?,?,?,?) ON CONFLICT(id) DO NOTHING`, in.ID, in.Workspace, in.Snapshot, in.Requester, record.Location, record.Path, workspace.Version, record.BaseSourceRevision, record.CreatedAt)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		inserted = n == 1
		return err
	}); err != nil {
		if existing, found, lookupErr := m.activeCheckout(ctx, in.Workspace, in.Snapshot, in.Requester); lookupErr == nil && found {
			return existing, nil
		}
		return CheckoutRecord{}, errs.Wrap(err, errs.Unavailable, "checkout_claim_failed", "无法持久化取件准备记录")
	}
	if !inserted {
		existing, err := m.record(ctx, in.ID)
		if err != nil {
			return CheckoutRecord{}, err
		}
		return m.reuse(in, existing)
	}
	if _, err := os.Lstat(record.Path); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return CheckoutRecord{}, errs.Wrap(err, errs.Unavailable, "checkout_path_unavailable", "无法检查私有取件路径")
		}
		return CheckoutRecord{}, errs.New(errs.Conflict, "checkout_path_exists", "取件路径已有数据且没有成功登记，禁止覆盖")
	}
	intent := record
	intent.Path = ""
	attempt, err := w.Intent("filesystem.checkout.restore", intent)
	if err != nil {
		return CheckoutRecord{}, err
	}
	err = os.Mkdir(record.Path, 0700)
	if err == nil {
		err = m.snapshots.Restore(ctx, in.Workspace, in.Snapshot, record.Path, w)
	}
	if err == nil && !checkoutPathSecure(record.Path, m.root, in.ID) {
		err = errs.New(errs.UnknownOutcome, "checkout_path_changed", "恢复后取件路径边界无法确认，保留副本待对账")
	}
	if err == nil && record.BaseSourceRevision != nil {
		err = verifyRestoredRevision(ctx, record.Path, *record.BaseSourceRevision)
	}
	if err != nil {
		err = checkoutUnknown(err)
	}
	var outcome any
	if err == nil {
		record.Method = "restic_restore"
		outcome = record
	}
	if outcomeErr := w.Outcome(attempt, outcome, err); outcomeErr != nil {
		return CheckoutRecord{}, checkoutUnknown(outcomeErr)
	}
	if err != nil {
		return CheckoutRecord{}, err
	}
	if err := m.store.Tx(ctx, func(tx host.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE p_filesystem_checkout SET method='restic_restore' WHERE id=? AND method='blocked' AND released_at IS NULL`, in.ID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n != 1 {
			return errs.New(errs.Conflict, "checkout_state_changed", "取件记录在恢复期间已改变")
		}
		return err
	}); err != nil {
		return CheckoutRecord{}, checkoutUnknown(err)
	}
	return record, nil
}

func (m *CheckoutManager) registeredSnapshot(ctx context.Context, workspace, id string) (host.SnapshotData, error) {
	registered, err := m.resources.Get(ctx, host.ResourceRef{Kind: string(ids.KindSnapshot), Workspace: workspace, ID: id})
	if err != nil {
		return host.SnapshotData{}, err
	}
	var data host.SnapshotData
	if err := json.Unmarshal(registered.Data, &data); err != nil {
		return host.SnapshotData{}, errs.Wrap(err, errs.Unavailable, "snapshot_data_invalid", "快照登记不可解析")
	}
	if data.Workspace != workspace || data.Abandoned {
		return host.SnapshotData{}, errs.New(errs.Precondition, "checkout_snapshot_unavailable", "快照归属不一致或已放弃")
	}
	return data, nil
}

func verifyRestoredRevision(ctx context.Context, path, expected string) error {
	actual, err := snapshot.ContentRevision(ctx, path)
	if err != nil {
		return errs.Wrap(err, errs.UnknownOutcome, "snapshot_restore_revision_unavailable", "无法核验恢复内容的固定版本")
	}
	if actual != expected {
		return errs.New(errs.UnknownOutcome, "snapshot_restore_revision_mismatch", "恢复内容与快照的固定版本不一致")
	}
	return nil
}

// Release 只标记释放时间；保留副本供已有保留策略处理。
func (m *CheckoutManager) Release(ctx context.Context, in CheckoutRequest) error {
	if err := validateCheckoutRequest(in); err != nil {
		return err
	}
	record, err := m.record(ctx, in.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return errs.New(errs.NotFound, "checkout_not_found", "取件记录不存在")
	}
	if err != nil {
		return err
	}
	if record.CheckoutRequest != in {
		return errs.New(errs.Conflict, "checkout_owner_mismatch", "取件 ID 已绑定不同归属")
	}
	return m.store.Tx(ctx, func(tx host.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE p_filesystem_checkout SET released_at=coalesce(released_at,?) WHERE id=?`, time.Now().UTC().UnixMilli(), in.ID)
		return err
	})
}

// ReleaseBoundCheckout resolves the persisted snapshot for a trusted thread
// binding before releasing it. Recovery uses this when the original start Work
// no longer has an in-process handle.
func (m *CheckoutManager) ReleaseBoundCheckout(ctx context.Context, checkoutID, workspace, requester string) error {
	var snapshot string
	if err := m.store.DB().QueryRowContext(ctx, `SELECT snapshot FROM p_filesystem_checkout WHERE id=? AND workspace=? AND requester=?`, checkoutID, workspace, requester).Scan(&snapshot); errors.Is(err, sql.ErrNoRows) {
		return errs.New(errs.NotFound, "checkout_not_found", "取件记录不存在")
	} else if err != nil {
		return errs.Wrap(err, errs.Unavailable, "checkout_record_unavailable", "无法读取取件记录")
	}
	return m.Release(ctx, CheckoutRequest{ID: checkoutID, Workspace: workspace, Snapshot: snapshot, Requester: requester})
}

func (m *CheckoutManager) record(ctx context.Context, id string) (CheckoutRecord, error) {
	var r CheckoutRecord
	var baseVersion sql.NullInt64
	var baseRevision sql.NullString
	var released sql.NullInt64
	err := m.store.DB().QueryRowContext(ctx, `SELECT id,workspace,snapshot,requester,method,coalesce(location,''),freshness,coalesce(path,''),base_resource_version,base_source_revision,created_at,released_at,coalesce(replica_id,'') FROM p_filesystem_checkout WHERE id=?`, id).Scan(&r.ID, &r.Workspace, &r.Snapshot, &r.Requester, &r.Method, &r.Location, &r.Freshness, &r.Path, &baseVersion, &baseRevision, &r.CreatedAt, &released, &r.replicaID)
	r.PathRef = r.ID
	if baseVersion.Valid {
		value := strconv.FormatInt(baseVersion.Int64, 10)
		r.BaseResourceVersion = &value
	}
	if baseRevision.Valid && baseRevision.String != "" {
		value := baseRevision.String
		r.BaseSourceRevision = &value
	}
	if released.Valid {
		r.ReleasedAt = &released.Int64
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		err = errs.Wrap(err, errs.Unavailable, "checkout_record_unavailable", "无法读取持久取件记录")
	}
	return r, err
}

func (m *CheckoutManager) activeCheckout(ctx context.Context, workspace, snapshot, requester string) (CheckoutRecord, bool, error) {
	var id string
	err := m.store.DB().QueryRowContext(ctx, `SELECT id FROM p_filesystem_checkout WHERE workspace=? AND snapshot=? AND requester=? AND released_at IS NULL ORDER BY created_at,id LIMIT 1`, workspace, snapshot, requester).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return CheckoutRecord{}, false, nil
	}
	if err != nil {
		return CheckoutRecord{}, false, errs.Wrap(err, errs.Unavailable, "checkout_record_unavailable", "无法读取活动取件记录")
	}
	record, err := m.record(ctx, id)
	if err != nil {
		return CheckoutRecord{}, false, err
	}
	validated, validateErr := m.reuse(record.CheckoutRequest, record)
	if validateErr != nil {
		return CheckoutRecord{}, false, validateErr
	}
	return validated, true, nil
}

func (m *CheckoutManager) reuse(in CheckoutRequest, r CheckoutRecord) (CheckoutRecord, error) {
	if r.CheckoutRequest != in || r.Location != m.snapshots.Location() {
		return CheckoutRecord{}, errs.New(errs.Conflict, "checkout_owner_mismatch", "取件 ID 已绑定不同归属、路径或位置")
	}
	if r.Freshness != "available" {
		return CheckoutRecord{}, errs.New(errs.Conflict, "checkout_freshness_mismatch", "显式快照取件不能复用非固定快照记录")
	}
	if r.ReleasedAt != nil {
		return CheckoutRecord{}, errs.New(errs.Precondition, "checkout_released", "取件副本已释放，不能重新占用相同 ID")
	}
	if r.Method != "restic_restore" {
		return CheckoutRecord{}, checkoutUnknown(nil)
	}
	if !checkoutPathSecure(r.Path, m.root, in.ID) {
		return CheckoutRecord{}, errs.New(errs.Unavailable, "checkout_copy_unavailable", "持久成功记录的私有副本已不可访问或路径改变，禁止自动重做")
	}
	return r, nil
}

func validateCheckoutRequest(in CheckoutRequest) error {
	if !strings.HasPrefix(in.ID, "co_") {
		return errs.New(errs.InvalidInput, "checkout_id_invalid", "取件 ID 必须为 co_ 加 ULID")
	}
	if _, err := ulid.ParseStrict(strings.TrimPrefix(in.ID, "co_")); err != nil {
		return errs.Wrap(err, errs.InvalidInput, "checkout_id_invalid", "取件 ID 必须为 co_ 加 ULID")
	}
	ws, _, wsErr := ids.Parse(in.Workspace)
	snap, _, snapErr := ids.Parse(in.Snapshot)
	requester, _, requesterErr := ids.Parse(in.Requester)
	if wsErr != nil || ws != ids.KindWorkspace || snapErr != nil || snap != ids.KindSnapshot || requesterErr != nil || (requester != ids.KindThread && requester != ids.KindSession && requester != ids.KindPrincipal && requester != ids.KindClient) {
		return errs.New(errs.InvalidInput, "checkout_request_invalid", "取件需要完整工作区、固定快照与线程或会话标识")
	}
	return nil
}

func ensureCheckoutColumn(ctx context.Context, store host.Store, column, typ string) error {
	return store.Tx(ctx, func(tx host.Tx) error {
		rows, err := tx.QueryContext(ctx, `PRAGMA table_info(p_filesystem_checkout)`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var cid int
			var name, declared string
			var notNull, pk int
			var defaultValue any
			if err := rows.Scan(&cid, &name, &declared, &notNull, &defaultValue, &pk); err != nil {
				_ = rows.Close()
				return err
			}
			if name == column {
				return rows.Close()
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `ALTER TABLE p_filesystem_checkout ADD COLUMN `+column+` `+typ)
		return err
	})
}

func ensureFilesystemReplicaColumn(ctx context.Context, store host.Store, column, typ string) error {
	return store.Tx(ctx, func(tx host.Tx) error {
		rows, err := tx.QueryContext(ctx, `PRAGMA table_info(p_filesystem_replica)`)
		if err != nil {
			return err
		}
		found := false
		for rows.Next() {
			var cid, notNull, pk int
			var name, declared string
			var defaultValue any
			if err := rows.Scan(&cid, &name, &declared, &notNull, &defaultValue, &pk); err != nil {
				_ = rows.Close()
				return err
			}
			if name == column {
				found = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if found {
			return nil
		}
		_, err = tx.ExecContext(ctx, `ALTER TABLE p_filesystem_replica ADD COLUMN `+column+` `+typ)
		return err
	})
}

func ensureFilesystemReplicaBaselineColumn(ctx context.Context, store host.Store, column, typ string) error {
	return store.Tx(ctx, func(tx host.Tx) error {
		rows, err := tx.QueryContext(ctx, `PRAGMA table_info(p_filesystem_replica_baseline)`)
		if err != nil {
			return err
		}
		found := false
		for rows.Next() {
			var cid, notNull, pk int
			var name, declared string
			var defaultValue any
			if err := rows.Scan(&cid, &name, &declared, &notNull, &defaultValue, &pk); err != nil {
				_ = rows.Close()
				return err
			}
			if name == column {
				found = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if found {
			return nil
		}
		_, err = tx.ExecContext(ctx, `ALTER TABLE p_filesystem_replica_baseline ADD COLUMN `+column+` `+typ)
		return err
	})
}

func dropSingleReplicaWorkspaceIndex(ctx context.Context, store host.Store) error {
	return store.Tx(ctx, func(tx host.Tx) error {
		_, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS p_filesystem_replica_active_workspace`)
		return err
	})
}

func checkoutDirectory(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errs.New(errs.InvalidInput, "checkout_absolute_root_required", "取件与源码根必须为显式绝对目录")
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", errs.Wrap(err, errs.Precondition, "checkout_directory_unavailable", "取件与源码根必须已存在")
	}
	info, err := os.Stat(canonical)
	if err != nil || !info.IsDir() {
		return "", errs.New(errs.Precondition, "checkout_directory_required", "取件与源码根必须为现有目录")
	}
	return canonical, nil
}

func checkoutPathSecure(path, root, id string) bool {
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 || rootInfo.Mode().Perm()&0077 != 0 {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil || filepath.Clean(realRoot) != filepath.Clean(root) {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	realPath, err := filepath.EvalSymlinks(path)
	return err == nil && filepath.Clean(realPath) == filepath.Join(filepath.Clean(realRoot), id)
}

func checkoutContains(parent, path string) bool {
	relative, err := filepath.Rel(parent, path)
	return err == nil && (relative == "." || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

func checkoutUnknown(cause error) error {
	err := errs.New(errs.UnknownOutcome, "checkout_restore_unconfirmed", "取件恢复没有持久成功确认，保留副本并由原 Work 对账，禁止自动重做")
	if cause != nil {
		err = errs.Wrap(cause, errs.UnknownOutcome, err.Reason, err.Message)
	}
	err.SideEffect = errs.SideEffectPossible
	return err
}
