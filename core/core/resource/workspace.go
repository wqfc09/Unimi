package resource

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/ids"
)

// RegisterInput 在管理员批准的本机根内登记工作区。
type RegisterInput struct {
	Workspace string `json:"workspace" pattern:"^ws_[a-z0-9_]+$"`
	Label     string `json:"label"`
	Kind      string `json:"kind" enum:"git,plain,hybrid"`
	Node      string `json:"node"`
	Path      string `json:"path"`
	PathName  string `json:"path_name,omitempty" pattern:"^[A-Za-z][A-Za-z0-9-]*$"`
}

// Register 的事务串行检查所有现有目录，避免并发登记父子目录。
func (m *Manager) Register(ctx context.Context, input RegisterInput) (Workspace, error) {
	kind, _, idErr := ids.Parse(input.Workspace)
	if idErr != nil || kind != ids.KindWorkspace {
		return Workspace{}, errs.New(errs.InvalidInput, "invalid_workspace_id", "工作区需要完整的用户命名 ID（ws_…）")
	}
	if input.Node != m.node {
		return Workspace{}, errs.New(errs.Unavailable, "remote_node_unsupported", "当前只支持本机工作区登记")
	}
	switch input.Kind {
	case "plain", "git", "hybrid":
	default:
		return Workspace{}, errs.New(errs.InvalidInput, "invalid_workspace_kind", "工作区种类无效")
	}
	if strings.TrimSpace(input.Label) == "" {
		return Workspace{}, errs.New(errs.InvalidInput, "label_required", "工作区需要名称")
	}
	if input.PathName != "" && !pathName.MatchString(input.PathName) {
		return Workspace{}, errs.New(errs.InvalidInput, "invalid_path_name", "工作区路径名须以字母开头，只包含字母、数字与横线")
	}
	native, err := m.rootPath(input.Path)
	if err != nil {
		return Workspace{}, err
	}
	info, err := m.source.Stat(ctx, native)
	if err != nil {
		return Workspace{}, err
	}
	if !info.IsDir {
		return Workspace{}, errs.New(errs.InvalidInput, "not_directory", "登记路径必须是已存在的普通目录")
	}
	real, err := canonicalPath(native)
	if err != nil {
		return Workspace{}, err
	}
	if !inside(m.realRoot, real) {
		return Workspace{}, errs.New(errs.PermissionDenied, "outside_root", "登记路径超出显式工作根")
	}
	relative, err := filepath.Rel(m.realRoot, real)
	if err != nil {
		return Workspace{}, err
	}
	native = filepath.Join(m.root, relative)
	// 路径采用统一的真实目录相对位置，符号链接别名不会形成第二份登记。
	info, err = m.source.Stat(ctx, native)
	if err != nil {
		return Workspace{}, err
	}
	if !info.IsDir {
		return Workspace{}, errs.New(errs.InvalidInput, "not_directory", "登记路径必须是已存在的普通目录")
	}
	w := Workspace{ID: input.Workspace, Label: input.Label, PathName: input.PathName, Kind: input.Kind, AuthorityNode: m.node, SourceKind: m.source.Kind(), SourcePath: native, State: "active", AuthorityState: "online", Version: 1, CreatedAt: time.Now().UTC().UnixMilli()}
	var git *GitObservation
	if input.Kind != "plain" {
		observed, err := observeWorkspaceGit(ctx, native)
		if err != nil {
			return Workspace{}, err
		}
		git = &observed
		w.LiveRevision = &observed.Head
	}
	if w.PathName == "" {
		w.PathName = strings.ReplaceAll(strings.TrimPrefix(w.ID, "ws_"), "_", "-")
		if w.PathName[0] < 'a' || w.PathName[0] > 'z' {
			w.PathName = "ws-" + w.PathName
		}
	}
	err = m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var identifiers int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM res_workspace WHERE id=?`, w.ID).Scan(&identifiers); err != nil {
			return err
		}
		if identifiers != 0 {
			return errs.New(errs.Conflict, "workspace_exists", "工作区 ID 已登记")
		}
		rows, err := tx.QueryContext(ctx, `SELECT source_path FROM res_workspace WHERE authority_node=? AND state='active'`, m.node)
		if err != nil {
			return err
		}
		for rows.Next() {
			var existing string
			if err := rows.Scan(&existing); err != nil {
				rows.Close()
				return err
			}
			overlaps, err := directoriesOverlap(existing, native)
			if err != nil {
				rows.Close()
				return errs.Wrap(err, errs.Precondition, "workspace_overlap_unavailable", "无法确认已有工作区的目录边界")
			}
			if overlaps {
				rows.Close()
				return errs.New(errs.Conflict, "path_inside_other_workspace", "目录与已登记工作区重叠")
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		var names int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM res_workspace WHERE authority_node=? AND path_name=?`, m.node, w.PathName).Scan(&names); err != nil {
			return err
		}
		if names != 0 {
			return errs.New(errs.Conflict, "workspace_path_name_exists", "工作区路径名已被占用")
		}
		if err := tx.QueryRowContext(ctx, `SELECT path_name FROM res_node WHERE id=? AND is_self=1 AND state='trusted'`, m.node).Scan(&w.NodePathName); err != nil {
			return err
		}
		external := false
		if git != nil {
			external = git.Dirty
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO res_workspace(id,label,path_name,kind,authority_node,source_kind,source_path,state,created_at,live_revision,external_changes) VALUES (?,?,?,?,?,?,?,'active',?,?,?)`, w.ID, w.Label, w.PathName, w.Kind, w.AuthorityNode, w.SourceKind, w.SourcePath, w.CreatedAt, w.LiveRevision, external)
		if err != nil {
			return err
		}
		return m.emit(ctx, event.WorkspaceUpdated, w.ID, map[string]any{"state": w.State, "kind": w.Kind, "label": w.Label, "path_name": w.PathName, "authority_node": w.AuthorityNode, "logical_path": logicalPath(w, ""), "live_revision": w.LiveRevision, "external_changes": external})
	})
	if err != nil {
		return Workspace{}, err
	}
	return w, nil
}

// directoriesOverlap 保留已登记的路径边界，并通过目录身份识别大小写等文件系统别名。
func directoriesOverlap(a, b string) (bool, error) {
	if inside(a, b) || inside(b, a) {
		return true, nil
	}
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		root, err := os.Stat(pair[0])
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		for current := pair[1]; ; current = filepath.Dir(current) {
			info, err := os.Stat(current)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return false, err
			}
			if err == nil && os.SameFile(root, info) {
				return true, nil
			}
			if filepath.Dir(current) == current {
				break
			}
		}
	}
	return false, nil
}

func (m *Manager) rootPath(input string) (string, error) {
	if m.source == nil || m.root == "" {
		return "", errs.New(errs.Precondition, "workspace_root_required", "需要显式配置本机工作根")
	}
	if input == "" || strings.ContainsRune(input, 0) {
		return "", errs.New(errs.InvalidInput, "invalid_path", "需要有效本机路径")
	}
	native := input
	if !filepath.IsAbs(native) {
		native = filepath.Join(m.root, native)
	}
	native = filepath.Clean(native)
	if !inside(m.root, native) {
		return "", errs.New(errs.PermissionDenied, "outside_root", "路径超出显式工作根")
	}
	return native, nil
}

// Status 返回实际登记和可用性；外部变动监测未接入时保持未知。
type Status struct {
	Workspace       Workspace       `json:"workspace"`
	SourceAvailable bool            `json:"source_available"`
	SourceReason    string          `json:"source_reason,omitempty"`
	ExternalChanges *bool           `json:"external_changes"`
	Observation     string          `json:"observation"`
	Git             *GitObservation `json:"git,omitempty"`
	Snapshots       []Snapshot      `json:"snapshots"`
	OpenCandidates  []Candidate     `json:"open_candidates"`
}

// Snapshot 仅投影数据库中真实存在的快照及位置。
type Snapshot struct {
	ID        string     `json:"id"`
	CreatedAt int64      `json:"created_at"`
	Locations []Location `json:"locations"`
}

// Location 使用完整的工作区与快照键查询。
type Location struct {
	Name  string `json:"location"`
	State string `json:"state"`
}

// Candidate 仅投影仍开放的候选，用于 workspace.status。
type Candidate struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

// CandidateSummary is a safe candidate summary. It omits payload paths,
// patch contents, conflict details and free-text summaries.
type CandidateSummary struct {
	ID             string  `json:"id"`
	BaseSnapshot   string  `json:"base_snapshot"`
	OriginKind     string  `json:"origin_kind"`
	PayloadKind    string  `json:"payload_kind"`
	State          string  `json:"state"`
	ResultSnapshot *string `json:"result_snapshot"`
	CreatedAt      int64   `json:"created_at"`
}

// Candidates returns the locally known candidate summaries for a workspace.
// Payload references and conflict details stay behind the resource reader so
// this list remains safe to replicate and display.
func (m *Manager) Candidates(ctx context.Context, id string) ([]CandidateSummary, error) {
	if _, err := m.Workspace(ctx, id); err != nil {
		return nil, err
	}
	rows, err := m.state.DB().QueryContext(ctx, `SELECT id,base_snapshot,origin_kind,payload_kind,state,result_snapshot,created_at FROM res_candidate WHERE workspace=? ORDER BY created_at,id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []CandidateSummary{}
	for rows.Next() {
		var candidate CandidateSummary
		if err := rows.Scan(&candidate.ID, &candidate.BaseSnapshot, &candidate.OriginKind, &candidate.PayloadKind, &candidate.State, &candidate.ResultSnapshot, &candidate.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// Status 观察登记根；Git 检查只读仓库，plain 的目录内容变化仍保持未知。
func (m *Manager) Status(ctx context.Context, id string) (Status, error) {
	w, err := m.Workspace(ctx, id)
	if err != nil {
		return Status{}, err
	}
	result := Status{Workspace: w, Observation: "not_monitored", Snapshots: []Snapshot{}, OpenCandidates: []Candidate{}}
	if w.AuthorityNode != m.node || w.SourceKind != "local" {
		result.SourceReason = "remote_node_unsupported"
	} else if _, err := m.Resolve(ctx, logicalPath(w, ""), ""); err != nil {
		result.SourceReason = errs.Normalize(err).Reason
	} else {
		result.SourceAvailable = true
		if w.Kind == "git" || w.Kind == "hybrid" {
			observed, err := observeWorkspaceGit(ctx, w.SourcePath)
			if err != nil {
				return result, errs.New(errs.Unavailable, errs.Normalize(err).Reason, "无法取得已登记Git工作区的真实状态")
			}
			observed.HeadChanged = w.LiveRevision != nil && *w.LiveRevision != observed.Head
			result.Git = &observed
			result.Workspace.LiveRevision = &observed.Head
			external := observed.Dirty || observed.HeadChanged
			if w.Kind == "git" || external {
				result.ExternalChanges = &external
			}
			result.Observation = "git_status"
			if w.Kind == "hybrid" {
				result.Observation = "git_only"
			}
		}
	}
	rows, err := m.state.DB().QueryContext(ctx, `SELECT id,created_at FROM res_snapshot WHERE workspace=? ORDER BY created_at,id`, id)
	if err != nil {
		return Status{}, err
	}
	for rows.Next() {
		s := Snapshot{Locations: []Location{}}
		if err := rows.Scan(&s.ID, &s.CreatedAt); err != nil {
			rows.Close()
			return Status{}, err
		}
		result.Snapshots = append(result.Snapshots, s)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return Status{}, err
	}
	rows.Close()
	for i := range result.Snapshots {
		s := &result.Snapshots[i]
		rows, err = m.state.DB().QueryContext(ctx, `SELECT location,state FROM res_snapshot_location WHERE workspace=? AND snapshot=? ORDER BY location`, id, s.ID)
		if err != nil {
			return Status{}, err
		}
		for rows.Next() {
			var l Location
			if err := rows.Scan(&l.Name, &l.State); err != nil {
				rows.Close()
				return Status{}, err
			}
			s.Locations = append(s.Locations, l)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return Status{}, err
		}
		rows.Close()
	}
	rows, err = m.state.DB().QueryContext(ctx, `SELECT id,state FROM res_candidate WHERE workspace=? AND state IN ('submitted','checking','clean','conflict') ORDER BY created_at,id`, id)
	if err != nil {
		return Status{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.ID, &c.State); err != nil {
			return Status{}, err
		}
		result.OpenCandidates = append(result.OpenCandidates, c)
	}
	return result, rows.Err()
}
