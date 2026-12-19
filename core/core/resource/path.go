package resource

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
)

// Resolved 是内部文件路由结果；NativePath 仅可在当前本机使用。
type Resolved struct {
	Workspace    Workspace `json:"workspace"`
	NativePath   string    `json:"native_path"`
	RelativePath string    `json:"relative_path"`
	LogicalPath  string    `json:"logical_path"`
	ServiceNode  string    `json:"service_node"`
	Revision     *string   `json:"revision"`
}

// Resolve 接受本机路径、逻辑地址及带工作区 ID 的相对路径。
// 返回前验证真实路径仍在登记根内，尚不存在的叶路径可用于后续文件写入。
func (m *Manager) Resolve(ctx context.Context, input, workspace string) (Resolved, error) {
	if input == "" || strings.ContainsRune(input, 0) {
		return Resolved{}, errs.New(errs.InvalidInput, "invalid_path", "需要有效路径")
	}
	if m.source == nil {
		return Resolved{}, errs.New(errs.Precondition, "workspace_root_required", "需要显式配置本机工作根")
	}
	var w Workspace
	var native string
	var err error
	if strings.HasPrefix(input, "unimi://") {
		u, parseErr := url.Parse(input)
		if parseErr != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !pathName.MatchString(u.Host) {
			return Resolved{}, errs.New(errs.InvalidInput, "invalid_logical_path", "逻辑地址格式无效")
		}
		name, relative, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
		if !pathName.MatchString(name) || strings.ContainsRune(relative, 0) {
			return Resolved{}, errs.New(errs.InvalidInput, "invalid_logical_path", "逻辑地址格式无效")
		}
		var localName string
		if err := m.state.DB().QueryRowContext(ctx, `SELECT path_name FROM res_node WHERE id=? AND is_self=1`, m.node).Scan(&localName); err != nil {
			return Resolved{}, err
		}
		if u.Host != localName {
			return Resolved{}, errs.New(errs.Unavailable, "remote_node_unsupported", "当前仅能解析本机已登记的工作区")
		}
		w, err = scanWorkspace(m.state.DB().QueryRowContext(ctx, workspaceSelect+` WHERE w.authority_node=? AND w.path_name=? AND w.state='active'`, m.node, name))
		if errors.Is(err, sql.ErrNoRows) {
			return Resolved{}, errs.New(errs.NotFound, "not_in_view", "逻辑地址未对应已登记的本机工作区")
		}
		if err != nil {
			return Resolved{}, err
		}
		if workspace != "" && w.ID != workspace {
			return Resolved{}, errs.New(errs.InvalidInput, "workspace_mismatch", "逻辑地址与指定工作区不一致")
		}
		native = filepath.Join(w.SourcePath, filepath.FromSlash(relative))
		// Join 会规范化点段；越出登记根的点段在此拒绝。
		if !inside(w.SourcePath, native) {
			return Resolved{}, errs.New(errs.PermissionDenied, "outside_workspace", "逻辑地址超出工作区边界")
		}
	} else if filepath.IsAbs(input) {
		native, err = m.rootPath(input)
		if err != nil {
			return Resolved{}, err
		}
		rows, err := m.state.DB().QueryContext(ctx, workspaceSelect+` WHERE w.authority_node=? AND w.state='active'`, m.node)
		if err != nil {
			return Resolved{}, err
		}
		for rows.Next() {
			candidate, scanErr := scanWorkspace(rows)
			if scanErr != nil {
				rows.Close()
				return Resolved{}, scanErr
			}
			if inside(candidate.SourcePath, native) {
				w = candidate
				break
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return Resolved{}, err
		}
		rows.Close()
		if w.ID == "" {
			return Resolved{}, errs.New(errs.PermissionDenied, "outside_workspace", "本机路径不在已登记工作区内")
		}
		if workspace != "" && w.ID != workspace {
			return Resolved{}, errs.New(errs.InvalidInput, "workspace_mismatch", "本机路径与指定工作区不一致")
		}
	} else {
		if workspace == "" {
			return Resolved{}, errs.New(errs.InvalidInput, "workspace_required", "相对路径需要指定工作区 ID")
		}
		w, err = m.Workspace(ctx, workspace)
		if err != nil {
			return Resolved{}, err
		}
		native = filepath.Join(w.SourcePath, input)
		if !inside(w.SourcePath, native) {
			return Resolved{}, errs.New(errs.PermissionDenied, "outside_workspace", "相对路径超出工作区边界")
		}
	}
	if w.AuthorityNode != m.node || w.SourceKind != "local" {
		return Resolved{}, errs.New(errs.Unavailable, "remote_node_unsupported", "当前仅能解析本机 local 工作区")
	}
	if w.State != "active" {
		return Resolved{}, errs.New(errs.Precondition, "workspace_inactive", "工作区未处于活动状态")
	}
	if !inside(m.root, w.SourcePath) {
		return Resolved{}, errs.New(errs.PermissionDenied, "outside_root", "登记工作区不在当前显式工作根内")
	}
	info, statErr := m.source.Stat(ctx, w.SourcePath)
	if statErr != nil || !info.IsDir {
		return Resolved{}, errs.Wrap(statErr, errs.Unavailable, "workspace_unavailable", "登记工作区目录当前不可用")
	}
	realWorkspace, err := filepath.EvalSymlinks(w.SourcePath)
	if err != nil {
		return Resolved{}, errs.Wrap(err, errs.Unavailable, "workspace_unavailable", "登记工作区目录当前不可用")
	}
	if !inside(m.realRoot, realWorkspace) {
		return Resolved{}, errs.New(errs.PermissionDenied, "outside_root", "登记目录的真实位置超出显式工作根")
	}
	registeredRelative, err := filepath.Rel(m.root, w.SourcePath)
	if err != nil {
		return Resolved{}, err
	}
	if realWorkspace != filepath.Join(m.realRoot, registeredRelative) {
		return Resolved{}, errs.New(errs.PermissionDenied, "workspace_path_changed", "登记目录的真实位置已改变，需要重新确认工作区")
	}
	realPath, err := canonicalPath(native)
	if err != nil {
		return Resolved{}, err
	}
	if !inside(realWorkspace, realPath) {
		return Resolved{}, errs.New(errs.PermissionDenied, "outside_workspace", "路径的真实位置超出工作区边界")
	}
	relative, err := filepath.Rel(realWorkspace, realPath)
	if err != nil {
		return Resolved{}, err
	}
	if relative == "." {
		relative = ""
	}
	relative = filepath.ToSlash(relative)
	// 对内统一成真实目录在登记根下的位置，避免把链接别名传给文件层。
	native = filepath.Join(w.SourcePath, filepath.FromSlash(relative))
	return Resolved{Workspace: w, NativePath: native, RelativePath: relative, LogicalPath: logicalPath(w, relative), ServiceNode: m.node, Revision: nil}, nil
}

func logicalPath(w Workspace, relative string) string {
	p := "/" + w.PathName
	if relative != "" {
		p += "/" + relative
	}
	return (&url.URL{Scheme: "unimi", Host: w.NodePathName, Path: p}).String()
}
