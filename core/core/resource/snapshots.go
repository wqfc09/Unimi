package resource

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
)

// Snapshots 管理登记与结果聚合；存放位置只通过公共角色接口访问。
type Snapshots struct {
	resources *Manager
	stores    map[string]snapshot.Store
}

// NewSnapshots 固定本次装配的提供者身份；配置更换后应重建并先对账旧 Work。
func NewSnapshots(resources *Manager, refs []host.RoleRef) (*Snapshots, error) {
	if resources == nil {
		return nil, errs.New(errs.InvalidInput, "resources_required", "快照管理需要资源登记管理器")
	}
	s := &Snapshots{resources: resources, stores: map[string]snapshot.Store{}}
	locations := map[string]bool{}
	for _, ref := range refs {
		store, ok := ref.Impl.(snapshot.Store)
		if !ok || ref.Provider == "" || store.Location() == "" || (store.Access() != "direct" && store.Access() != "restore") {
			return nil, errs.New(errs.InvalidInput, "invalid_snapshot_store", "快照提供者必须提供完整身份、位置和角色接口")
		}
		if s.stores[ref.Provider] != nil || locations[store.Location()] {
			return nil, errs.New(errs.Conflict, "duplicate_snapshot_store", "快照提供者或位置名称重复")
		}
		s.stores[ref.Provider] = store
		locations[store.Location()] = true
	}
	return s, nil
}

type snapshotPlacement struct {
	Location string `json:"location"`
	Provider string `json:"provider"`
	Access   string `json:"access"`
	Priority int    `json:"priority"`
}

// ConfigurePlacement 是显式本机装配辅助；已有位置的身份不允许静默替换。
func (s *Snapshots) ConfigurePlacement(ctx context.Context, ws, provider string, priority int) error {
	store := s.stores[provider]
	if store == nil {
		return errs.New(errs.Precondition, "store_unavailable", "指定快照提供者尚未装配")
	}
	if _, err := s.localWorkspace(ctx, ws); err != nil {
		return err
	}
	return s.resources.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var existingProvider, access string
		var node sql.NullString
		var existingPriority int
		err := tx.QueryRowContext(ctx, `SELECT plugin,access,node,priority FROM res_placement WHERE workspace=? AND location=?`, ws, store.Location()).Scan(&existingProvider, &access, &node, &existingPriority)
		if err == nil {
			if existingProvider == provider && access == store.Access() && node.Valid && node.String == s.resources.node && existingPriority == priority {
				return nil
			}
			return errs.New(errs.Conflict, "placement_already_configured", "已有位置身份或策略不同，需要明确迁移后再配置")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO res_placement(workspace,location,plugin,node,access,priority) VALUES(?,?,?,?,?,?)`, ws, store.Location(), provider, s.resources.node, store.Access(), priority)
		return err
	})
}

func (s *Snapshots) placements(ctx context.Context, ws string) ([]snapshotPlacement, error) {
	rows, err := s.resources.state.DB().QueryContext(ctx, `SELECT location,plugin,access,priority,node FROM res_placement WHERE workspace=? ORDER BY priority,location`, ws)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []snapshotPlacement{}
	for rows.Next() {
		var p snapshotPlacement
		var node sql.NullString
		if err := rows.Scan(&p.Location, &p.Provider, &p.Access, &p.Priority, &node); err != nil {
			return nil, err
		}
		store := s.stores[p.Provider]
		if !node.Valid || node.String != s.resources.node || store == nil || store.Location() != p.Location || store.Access() != p.Access {
			return nil, errs.New(errs.Unavailable, "store_unavailable", "登记的位置与本次装配的本机提供者不一致")
		}
		result = append(result, p)
	}
	return result, rows.Err()
}

func (s *Snapshots) localWorkspace(ctx context.Context, ws string) (Workspace, error) {
	w, err := s.resources.Workspace(ctx, ws)
	if err != nil {
		return Workspace{}, err
	}
	if w.AuthorityNode != s.resources.node || w.AuthorityState != "online" {
		return Workspace{}, errs.New(errs.Precondition, "not_authority", "只有在线的正式权威节点能执行本机快照操作")
	}
	if w.Kind != "plain" || w.SourceKind != "local" {
		return Workspace{}, errs.New(errs.Precondition, "snapshot_workspace_kind_unsupported", "当前快照只支持本机 plain 工作区")
	}
	if w.State != "active" {
		return Workspace{}, errs.New(errs.Precondition, "workspace_inactive", "工作区未处于活动状态")
	}
	return w, nil
}

// SnapshotLocationRecord 表示真实登记的位置状态；未知字节量保持 null。
type SnapshotLocationRecord struct {
	Location   string  `json:"location"`
	State      string  `json:"state"`
	NativeID   *string `json:"native_id"`
	BytesDone  *int64  `json:"bytes_done"`
	BytesTotal *int64  `json:"bytes_total"`
	Work       *string `json:"work"`
	Reason     *string `json:"reason"`
	VerifiedAt *int64  `json:"verified_at"`
}

// SnapshotRecord 使用工作区与编号组成完整归属。
type SnapshotRecord struct {
	Workspace string                   `json:"workspace"`
	Snapshot  string                   `json:"snapshot"`
	Base      *string                  `json:"base"`
	Size      *int64                   `json:"size"`
	CreatedAt int64                    `json:"created_at"`
	Locations []SnapshotLocationRecord `json:"locations"`
}

// List 返回登记及位置状态，不把数据库索引冒充外部仓库可达性。
func (s *Snapshots) List(ctx context.Context, ws string) ([]SnapshotRecord, error) {
	if _, err := s.resources.Workspace(ctx, ws); err != nil {
		return nil, err
	}
	rows, err := s.resources.state.DB().QueryContext(ctx, `SELECT id,base,size,created_at FROM res_snapshot WHERE workspace=? ORDER BY created_at,id`, ws)
	if err != nil {
		return nil, err
	}
	result := []SnapshotRecord{}
	for rows.Next() {
		r := SnapshotRecord{Workspace: ws, Locations: []SnapshotLocationRecord{}}
		if err := rows.Scan(&r.Snapshot, &r.Base, &r.Size, &r.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		result = append(result, r)
	}
	readErr := rows.Err()
	rows.Close()
	if readErr != nil {
		return nil, readErr
	}
	for i := range result {
		locations, err := s.resources.state.DB().QueryContext(ctx, `SELECT location,state,native_id,bytes_done,bytes_total,work,reason,verified_at FROM res_snapshot_location WHERE workspace=? AND snapshot=? ORDER BY location`, ws, result[i].Snapshot)
		if err != nil {
			return nil, err
		}
		for locations.Next() {
			var l SnapshotLocationRecord
			if err := locations.Scan(&l.Location, &l.State, &l.NativeID, &l.BytesDone, &l.BytesTotal, &l.Work, &l.Reason, &l.VerifiedAt); err != nil {
				locations.Close()
				return nil, err
			}
			result[i].Locations = append(result[i].Locations, l)
		}
		err = locations.Err()
		locations.Close()
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (s *Snapshots) record(ctx context.Context, ws, id string) (SnapshotRecord, error) {
	kind, _, err := ids.Parse(id)
	if err != nil || kind != ids.KindSnapshot {
		return SnapshotRecord{}, errs.New(errs.InvalidInput, "invalid_snapshot_id", "必须提供完整快照编号")
	}
	if strings.Contains(id, "+T") {
		return SnapshotRecord{}, errs.New(errs.Precondition, "temporary_snapshot_unsupported", "当前本机快照切片尚未支持临时权威版本")
	}
	list, err := s.List(ctx, ws)
	if err != nil {
		return SnapshotRecord{}, err
	}
	for _, r := range list {
		if r.Snapshot == id {
			return r, nil
		}
	}
	return SnapshotRecord{}, errs.New(errs.NotFound, "snapshot_not_found", "该工作区未登记此快照")
}

func (s *Snapshots) allocate(ctx context.Context, ws string, w host.WorkHandle, placements []snapshotPlacement) (string, error) {
	var id string
	err := s.resources.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var authority, authorityState, kind, sourceKind, state, localDirs, operation string
		var seq int64
		var base sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT authority_node,authority_state,kind,source_kind,state,local_dirs,next_snapshot_seq,latest_snapshot FROM res_workspace WHERE id=?`, ws).Scan(&authority, &authorityState, &kind, &sourceKind, &state, &localDirs, &seq, &base); err != nil {
			return err
		}
		if authority != s.resources.node || authorityState != "online" {
			return errs.New(errs.Precondition, "not_authority", "权威状态已改变，不能分配正式版本")
		}
		if kind != "plain" || sourceKind != "local" || state != "active" {
			return errs.New(errs.Precondition, "snapshot_workspace_kind_unsupported", "当前只支持活动的本机 plain 工作区")
		}
		var excluded []string
		if json.Unmarshal([]byte(localDirs), &excluded) != nil || len(excluded) > 0 {
			return errs.New(errs.Precondition, "snapshot_local_dirs_unsupported", "当前角色未提供派生目录排除参数，不能打包带 local_dirs 的工作区")
		}
		var workWorkspace sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT op,workspace FROM work WHERE id=?`, w.ID()).Scan(&operation, &workWorkspace); err != nil {
			return err
		}
		if !workWorkspace.Valid || workWorkspace.String != ws {
			return errs.New(errs.InvalidInput, "work_workspace_mismatch", "快照 Work 必须绑定同一工作区")
		}
		if seq < 1 {
			return errs.New(errs.Precondition, "invalid_snapshot_sequence", "权威快照序号无效")
		}
		id = fmt.Sprintf("S-%04d", seq)
		if _, err := tx.ExecContext(ctx, `UPDATE res_workspace SET next_snapshot_seq=next_snapshot_seq+1,version=version+1 WHERE id=?`, ws); err != nil {
			return err
		}
		now := time.Now().UTC().UnixMilli()
		if _, err := tx.ExecContext(ctx, `INSERT INTO res_snapshot(id,workspace,base,reason,created_op,created_at) VALUES(?,?,?,'manual',?,?)`, id, ws, base, operation, now); err != nil {
			return err
		}
		for _, p := range placements {
			if _, err := tx.ExecContext(ctx, `INSERT INTO res_snapshot_location(workspace,snapshot,location,state,work,updated_at) VALUES(?,?,?,'queued',?,?)`, ws, id, p.Location, w.ID(), now); err != nil {
				return err
			}
			if err := s.snapshotEvent(ctx, event.SnapshotLocationChanged, ws, w.ID(), map[string]any{"snapshot": id, "location": p.Location, "state": "queued"}); err != nil {
				return err
			}
		}
		return s.snapshotEvent(ctx, event.SnapshotCreated, ws, w.ID(), map[string]any{"snapshot": id, "consistency": "live_tree"})
	})
	return id, err
}

func (s *Snapshots) locationState(ctx context.Context, ws, id, location, state string, w ids.WorkID, info *snapshot.SnapInfo, reason string) error {
	return s.resources.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		now := time.Now().UTC().UnixMilli()
		var native, done, total, verified, work any
		work = w
		if info != nil {
			native = info.NativeID
			done = info.Size
			total = info.Size
		}
		if state == "verified" {
			verified = now
			work = nil
		}
		if state == "failed" || state == "unreachable" {
			work = nil
		}
		result, err := tx.ExecContext(ctx, `UPDATE res_snapshot_location SET state=?,native_id=coalesce(?,native_id),bytes_done=coalesce(?,bytes_done),bytes_total=coalesce(?,bytes_total),work=?,reason=nullif(?,''),verified_at=coalesce(?,verified_at),updated_at=?,version=version+1 WHERE workspace=? AND snapshot=? AND location=? AND (work IS NULL OR work=?)`, state, native, done, total, work, reason, verified, now, ws, id, location, w)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errs.New(errs.Conflict, "snapshot_location_busy", "位置当前由其他任务占用或未登记")
		}
		if info != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE res_snapshot SET size=coalesce(size,?) WHERE workspace=? AND id=?`, info.Size, ws, id); err != nil {
				return err
			}
		}
		if info != nil && (state == "present" || state == "verified") {
			if _, err := tx.ExecContext(ctx, `UPDATE res_workspace SET latest_snapshot=?,version=version+1 WHERE id=? AND (latest_snapshot IS NULL OR CAST(substr(latest_snapshot,3) AS INTEGER)<?)`, id, ws, formalSequence(id)); err != nil {
				return err
			}
		}
		return s.snapshotEvent(ctx, event.SnapshotLocationChanged, ws, w, map[string]any{"snapshot": id, "location": location, "state": state, "reason": reason})
	})
}

func (s *Snapshots) claim(ctx context.Context, ws, id, location string, w ids.WorkID) error {
	return s.resources.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO res_snapshot_location(workspace,snapshot,location,state,work,updated_at) VALUES(?,?,?,'queued',?,?) ON CONFLICT(workspace,snapshot,location) DO UPDATE SET state='queued',work=excluded.work,reason=NULL,updated_at=excluded.updated_at,version=res_snapshot_location.version+1 WHERE res_snapshot_location.work IS NULL OR res_snapshot_location.work=excluded.work`, ws, id, location, w, time.Now().UTC().UnixMilli())
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errs.New(errs.Conflict, "snapshot_location_busy", "位置已有尚未对账的任务")
		}
		return s.snapshotEvent(ctx, event.SnapshotLocationChanged, ws, w, map[string]any{"snapshot": id, "location": location, "state": "queued"})
	})
}

func orderedSeed(placements []snapshotPlacement) []snapshotPlacement {
	result := append([]snapshotPlacement(nil), placements...)
	sort.SliceStable(result, func(i, j int) bool { return result[i].Access == "direct" && result[j].Access != "direct" })
	return result
}

func formalSequence(id string) int64 {
	seq, _ := strconv.ParseInt(strings.TrimPrefix(id, "S-"), 10, 64)
	return seq
}

func (s *Snapshots) snapshotEvent(ctx context.Context, kind, ws string, w ids.WorkID, data any) error {
	return s.resources.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var operation ids.OpID
		if err := tx.QueryRowContext(ctx, `SELECT op FROM work WHERE id=?`, w).Scan(&operation); err != nil {
			return err
		}
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		return s.resources.state.Emit(ctx, event.Event{Type: kind, Resource: ws, Op: operation, Data: raw})
	})
}
