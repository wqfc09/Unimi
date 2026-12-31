package app

import (
	"context"
	"database/sql"
	"errors"
	"github.com/wqfc09/unimi/core/contract/host"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/resource"
	"github.com/wqfc09/unimi/core/core/store"
	coresync "github.com/wqfc09/unimi/core/core/sync"
	"github.com/wqfc09/unimi/core/core/work"
	agentplugin "github.com/wqfc09/unimi/plugins/agent"
	"github.com/wqfc09/unimi/plugins/collaboration-collab"
	computeruse "github.com/wqfc09/unimi/plugins/computer-use"
	"github.com/wqfc09/unimi/plugins/development"
	execplugin "github.com/wqfc09/unimi/plugins/execution-exec"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
)

// newScopePreparer 在组装层把具体插件输入转换成可信授权范围。
func newScopePreparer(state *store.Store, resources *resource.Manager, workspaceRoot string) dispatch.Preparer {
	return func(ctx context.Context, def op.Def, args any) (dispatch.Prepared, error) {
		prepared := dispatch.Prepared{Args: args}
		if def.Resource != nil {
			prepared.Resources = def.Resource(args)
		}
		remote := authz.Identity(ctx).ViaNode != ""
		token := authz.Identity(ctx).TokenHash != ""
		restricted := remote || token
		setScope := func(workspace string) {
			prepared.Workspace = workspace
			prepared.Resources = nil
			if workspace != "" {
				prepared.Resources = []string{workspace}
			}
		}
		filePath := func(input string) (string, error) {
			native, workspace, err := resolveFileScope(ctx, resources, workspaceRoot, input, restricted)
			if err == nil {
				setScope(workspace)
			}
			return native, err
		}
		workspaceFile := func(input, workspace string) (string, error) {
			if workspace == "" {
				return filePath(input)
			}
			if !fs.ValidPath(input) || strings.ContainsAny(input, "\\:\x00") {
				return "", errs.New(errs.InvalidInput, "invalid_workspace_path", "工作区需要相对路径")
			}
			resolved, err := resources.Resolve(ctx, input, workspace)
			if err != nil {
				return "", err
			}
			if remote && (def.Name == "fs.read" || def.Name == "fs.write" || def.Name == "fs.edit" || def.Name == "fs.excerpt") && input != "." && resolved.RelativePath != input {
				return "", errs.New(errs.PermissionDenied, "workspace_link_denied", "跨节点操作须使用文件的真实工作区相对路径")
			}
			setScope(resolved.Workspace.ID)
			return filepath.Join(resolved.Workspace.SourcePath, filepath.FromSlash(input)), nil
		}
		workScope := func(id string) error {
			var workspace, owner string
			err := state.DB().QueryRowContext(ctx, `SELECT COALESCE(workspace,''),COALESCE(principal,'') FROM work WHERE id=?`, id).Scan(&workspace, &owner)
			if errors.Is(err, sql.ErrNoRows) {
				return errs.New(errs.NotFound, "work_not_found", "长任务不存在")
			}
			if err != nil {
				return err
			}
			if restricted && owner != authz.Identity(ctx).ID {
				return errs.New(errs.PermissionDenied, "work_owner_required", "不能访问其他主体的任务")
			}
			if restricted && workspace == "" {
				return errs.New(errs.PermissionDenied, "work_scope_unavailable", "原任务没有可授权的工作区归属")
			}
			setScope(workspace)
			return nil
		}
		agentScope := func(thread, identity, request string) error {
			var workspace string
			var err error
			switch {
			case thread != "":
				err = state.DB().QueryRowContext(ctx, `SELECT coalesce(workspace,'') FROM p_agent_thread WHERE id=?`, thread).Scan(&workspace)
			case identity != "":
				err = state.DB().QueryRowContext(ctx, `SELECT coalesce(workspace,'') FROM p_agent_identity WHERE id=?`, identity).Scan(&workspace)
			case request != "":
				err = state.DB().QueryRowContext(ctx, `SELECT coalesce(t.workspace,'') FROM p_agent_request r JOIN p_agent_thread t ON t.id=r.thread WHERE r.id=?`, request).Scan(&workspace)
			default:
				return remoteScopeUnavailable()
			}
			if errors.Is(err, sql.ErrNoRows) {
				return errs.New(errs.NotFound, "agent_scope_not_found", "Agent操作没有对应的持久工作区归属")
			}
			if err != nil {
				return err
			}
			if workspace == "" {
				return remoteScopeUnavailable()
			}
			setScope(workspace)
			return nil
		}
		noteScope := func(kind, ref string) error {
			switch kind {
			case "workspace":
				setScope(ref)
				return nil
			case "work":
				return workScope(ref)
			case "session":
				idKind, _, err := ids.Parse(ref)
				if err != nil {
					return err
				}
				if idKind == ids.KindThread {
					return agentScope(ref, "", "")
				}
				if idKind != ids.KindSession {
					return errs.New(errs.InvalidInput, "session_kind_unavailable", "需要真实用户会话或Agent线程")
				}
				var workspace string
				err = state.DB().QueryRowContext(ctx, `SELECT coalesce(workspace,'') FROM authz_session WHERE id=? AND principal=?`, ref, authz.Identity(ctx).ID).Scan(&workspace)
				if errors.Is(err, sql.ErrNoRows) {
					return errs.New(errs.NotFound, "session_not_found", "当前用户没有该会话")
				}
				if err != nil {
					return err
				}
				if workspace == "" && restricted {
					return remoteScopeUnavailable()
				}
				setScope(workspace)
				return nil
			default:
				if restricted {
					return remoteScopeUnavailable()
				}
				return nil
			}
		}
		syncResourceScope := func(resources []string) error {
			if len(resources) == 0 {
				return errs.New(errs.InvalidInput, "sync_resources_required", "同步操作需要显式资源清单")
			}
			for _, resourceID := range resources {
				if !strings.HasPrefix(resourceID, "node_") && !strings.HasPrefix(resourceID, "ws_") {
					return errs.New(errs.Precondition, "sync_resource_unavailable", "当前节点未适配该同步资源").With("resource", resourceID)
				}
			}
			return nil
		}
		var err error
		switch in := args.(type) {
		case collab.PlanGetInput:
			var workspace string
			err = state.DB().QueryRowContext(ctx, `SELECT workspace FROM p_collab_plan WHERE id=?`, in.Plan).Scan(&workspace)
			if errors.Is(err, sql.ErrNoRows) {
				err = errs.New(errs.NotFound, "plan_not_found", "计划不存在")
			}
			if err == nil {
				setScope(workspace)
			}
		case collab.PlanUpdateInput:
			setScope(in.Workspace)
		case collab.NoteAddInput:
			err = noteScope(in.Scope, in.ScopeRef)
		case collab.NoteListInput:
			err = noteScope(in.Scope, in.ScopeRef)

		case agentplugin.ThreadStartInput:
			err = agentScope("", in.Identity, "")
		case agentplugin.ItemListInput:
			if err := agentScope(in.Thread, "", ""); err != nil {
				return prepared, err
			}
			var owner string
			err := state.DB().QueryRowContext(ctx, `SELECT w.principal FROM work w JOIN p_agent_thread t ON t.work=w.id WHERE t.id=?`, in.Thread).Scan(&owner)
			if err != nil {
				return prepared, err
			}
			if owner == "" || owner != authz.Identity(ctx).ID {
				return prepared, errs.New(errs.PermissionDenied, "agent_message_owner_required", "线程消息只对原任务用户及其授权Agent开放")
			}
		case agentplugin.ThreadInput:
			err = agentScope(in.Thread, "", "")
		case agentplugin.TurnInput:
			err = agentScope(in.Thread, "", "")
		case agentplugin.CompleteInput:
			err = agentScope(in.Thread, "", "")
		case agentplugin.RespondInput:
			err = agentScope("", "", in.Request)
		case agentplugin.ThreadListInput:
			if in.Workspace != "" {
				setScope(in.Workspace)
			} else if in.Identity != "" {
				err = agentScope("", in.Identity, "")
			} else if restricted {
				err = remoteScopeUnavailable()
			}
		case agentplugin.IdentityInput:
			setScope(in.Workspace)

		case collab.SendInput:
			// 仅受管线程从可信来源取得本次工作区，普通令牌和远端仍不能代用户发信。
			if caller := authz.Identity(ctx); caller.AgentThread != "" && !remote {
				err = agentScope(caller.AgentThread, "", "")
			} else if restricted {
				err = remoteScopeUnavailable()
			}
		case collab.ListInput, collab.AckInput:
			if caller := authz.Identity(ctx); caller.AgentThread != "" {
				err = agentScope(caller.AgentThread, "", "")
			} else if remote {
				err = remoteScopeUnavailable()
			}
			// 人类收件人由插件从可信主体取得。此处保留空资源，
		// ScopedPolicy 因而要求该节点的权限，单工作区令牌不能读整个人的收件箱。
		case computeruse.InspectInput, computeruse.ClickInput, computeruse.TypeInput:
			// 桌面是节点资源。无 Workspace 的请求需有相应节点范围和 owner 身份。
			if remote || !authz.Identity(ctx).Access.Owner || authz.Identity(ctx).AgentThread != "" {
				err = errs.New(errs.PermissionDenied, "desktop_owner_required", "桌面访问需要节点用户的授权")
			}
		case host.BoundInput, cloud.StatusInput, cloud.SetInput, cloud.InspectInput, cloud.AdminCancelInput, cloud.ContextInput, cloud.SearchInput, cloud.DescribeInput, cloud.SkillInput,
			development.ContextInput, development.ReadInput, development.ProposeInput, development.DecisionInput:
			// 入口机按节点令牌授权，实际工作区由插件固定并在文件节点重新核权。
			if remote {
				err = remoteScopeUnavailable()
			}
		case restoreFileInput:
			setScope(in.Target)
		case workspaceCatalogInput:
			var items []workspaceItem
			items, err = visibleWorkspaces(ctx, state)
			for _, item := range items {
				prepared.Resources = append(prepared.Resources, item.Workspace)
			}
			prepared.Args = workspaceCatalogInput{items: items}
		case files.StatInput:
			in.Path, err = workspaceFile(in.Path, in.Workspace)
			prepared.Args = in
		case files.ListInput:
			in.Path, err = workspaceFile(in.Path, in.Workspace)
			prepared.Args = in
		case files.EditInput:
			in.Path, err = workspaceFile(in.Path, in.Workspace)
			prepared.Args = in
		case files.ExcerptInput:
			in.Path, err = workspaceFile(in.Path, in.Workspace)
			prepared.Args = in
		case files.ReadInput:
			in.Path, err = workspaceFile(in.Path, in.Workspace)
			prepared.Args = in
		case files.SearchInput:
			in.Path, err = filePath(in.Path)
			prepared.Args = in
		case files.TransferReadInput:
			in.Path, err = workspaceFile(in.Path, in.Workspace)
			prepared.Args = in
		case files.TransferWriteInput:
			in.Path, err = workspaceFile(in.Path, in.Workspace)
			prepared.Args = in
		case files.WriteInput:
			in.Path, err = workspaceFile(in.Path, in.Workspace)
			prepared.Args = in
		case resource.PathInput:
			var resolved resource.Resolved
			resolved, err = resources.Resolve(ctx, in.Path, in.Workspace)
			if err == nil {
				in.Path, in.Workspace = resolved.NativePath, resolved.Workspace.ID
				setScope(in.Workspace)
				prepared.Args = in
			}
		case resource.WorkspaceInput:
			if remote && def.Name != "workspace.status" && def.Name != "snapshot.list" {
				err = remoteScopeUnavailable()
			}
			if token || def.Name == "snapshot.list" {
				setScope(in.Workspace)
			}
		case resource.SnapshotCreateInput:
			setScope(in.Workspace)
		case resource.SnapshotLocationInput:
			setScope(in.Workspace)
		case resource.SnapshotCopyInput:
			setScope(in.Workspace)
		case snapshotLookup:
			setScope(in.Workspace)
		case transportrole.SnapshotFetchRequest:
			// snapshot.fetch 是来源节点上的内部取件操作；它仍需把
			// 请求中的 Workspace 带入普通项目级授权，具体快照校验仍由 Handler 完成。
			setScope(in.Workspace)
		case resource.SnapshotRestoreInput:
			if in.Workspace == "" {
				err = errs.New(errs.InvalidInput, "workspace_required", "快照恢复必须指定工作区")
				break
			}
			var resolved resource.Resolved
			resolved, err = resources.Resolve(ctx, in.Dst, in.Workspace)
			if err == nil {
				in.Dst = resolved.NativePath
				setScope(in.Workspace)
				prepared.Args = in
			}
		case files.WorkspaceCheckoutInput:
			if remote {
				err = remoteScopeUnavailable()
			} else if in.Workspace == "" {
				err = errs.New(errs.InvalidInput, "workspace_required", "取件必须指定工作区")
			} else {
				_, err = resources.Workspace(ctx, in.Workspace)
				if err == nil {
					setScope(in.Workspace)
				}
			}
		case resource.SubmitInput:
			if remote {
				err = remoteScopeUnavailable()
			} else if in.Workspace == "" {
				err = errs.New(errs.InvalidInput, "workspace_required", "候选提交必须指定工作区")
			} else {
				_, err = resources.Workspace(ctx, in.Workspace)
				if err == nil {
					setScope(in.Workspace)
				}
			}
		case resource.CandidateRejectInput:
			if remote {
				err = remoteScopeUnavailable()
			} else if in.Workspace == "" {
				err = errs.New(errs.InvalidInput, "workspace_required", "拒绝候选必须指定工作区")
			} else {
				var candidateWorkspace string
				err = state.DB().QueryRowContext(ctx, `SELECT workspace FROM res_candidate WHERE id=?`, in.Candidate).Scan(&candidateWorkspace)
				if errors.Is(err, sql.ErrNoRows) {
					err = errs.New(errs.NotFound, "candidate_not_found", "候选尚未登记")
				} else if err == nil && candidateWorkspace != in.Workspace {
					err = errs.New(errs.Conflict, "candidate_workspace_mismatch", "候选属于另一个工作区")
				} else if err == nil {
					setScope(in.Workspace)
				}
			}
		case coresync.SummaryInput:
			if remote {
				err = syncResourceScope(in.ResourceIDs)
			}
		case coresync.PullInput:
			if remote {
				err = syncResourceScope(in.ResourceIDs)
			}
		case coresync.ResyncInput:
			if remote {
				err = syncResourceScope([]string{in.ResourceID})
			}
		case authz.SessionStartInput:
			if remote {
				err = remoteScopeUnavailable()
			} else if token {
				setScope(in.Workspace)
			}
		case authz.SessionEndInput:
			if remote {
				err = remoteScopeUnavailable()
			} else if token {
				var workspace, owner, client string
				err = state.DB().QueryRowContext(ctx, `SELECT COALESCE(workspace,''),principal,client FROM authz_session WHERE id=?`, in.Session).Scan(&workspace, &owner, &client)
				if errors.Is(err, sql.ErrNoRows) {
					err = errs.New(errs.NotFound, "session_not_found", "会话不存在")
				} else if err == nil && (owner != authz.Identity(ctx).ID || client != authz.Identity(ctx).Client) {
					err = errs.New(errs.PermissionDenied, "session_owner_required", "令牌只能访问本客户端会话")
				}
				if err == nil {
					setScope(workspace)
				}
			}
		case execplugin.RunInput:
			serveRoot, rootErr := filepath.Abs(workspaceRoot)
			if rootErr != nil {
				return prepared, rootErr
			}
			if filepath.IsAbs(in.Cwd) {
				return prepared, errs.New(errs.InvalidInput, "relative_cwd_required", "cwd 必须使用相对路径")
			}
			if in.Workspace != "" {
				cwd := in.Cwd
				if cwd == "" {
					cwd = "."
				}
				var resolved resource.Resolved
				resolved, err = resources.Resolve(ctx, cwd, in.Workspace)
				if err == nil {
					setScope(resolved.Workspace.ID)
					in.Cwd, err = filepath.Rel(serveRoot, resolved.NativePath)
				}
			} else {
				cwd := in.Cwd
				if cwd == "" {
					cwd = "."
				}
				var native string
				native, err = filePath(cwd)
				if err == nil {
					in.Cwd, err = filepath.Rel(serveRoot, native)
					in.Workspace = prepared.Workspace
				}
			}
			prepared.Args = in
		case obs.TraceInput:
			if restricted {
				if def.Name != "op.status" {
					err = remoteScopeUnavailable()
					break
				}
				var owner, workspace string
				err = state.DB().QueryRowContext(ctx, `SELECT COALESCE(principal,''),COALESCE(target,'') FROM op_log WHERE id=?`, in.Op).Scan(&owner, &workspace)
				if errors.Is(err, sql.ErrNoRows) {
					err = errs.New(errs.NotFound, "operation_not_found", "找不到操作")
				} else if err == nil && owner != authz.Identity(ctx).ID {
					err = errs.New(errs.PermissionDenied, "operation_owner_required", "不能读取其他主体的操作状态")
				} else if err == nil && in.Workspace != "" && in.Workspace != workspace {
					err = errs.New(errs.PermissionDenied, "operation_workspace_mismatch", "原操作与工作区不一致")
				} else if err == nil && workspace == "" {
					err = remoteScopeUnavailable()
				}
				if err == nil {
					setScope(workspace)
				}
			}
		case work.WorkInput:
			err = workScope(in.Work)
		case work.WaitInput:
			err = workScope(in.Work)
		case execplugin.InputInput:
			err = workScope(in.Work)
		case execplugin.AttachInput:
			err = workScope(in.Work)
		default:
			// 全局读取和未知插件尚无可验证项目范围，远端入口保持关闭。
			if remote {
				err = remoteScopeUnavailable()
			}
			// 节点主人的令牌（含浏览器会话）可读少数已知的节点级摘要，所见不超过本机命令行主人；
			// 之后 ScopedPolicy 仍要求令牌带本节点的 read 范围。未知插件与全局写、执行保持关闭。
			ownerRead := authz.Identity(ctx).Access.Owner && def.Risk == op.RiskRead && ownerSummaryReads[def.Name]
			if token && len(prepared.Resources) == 0 && def.Name != "tools.search" && def.Name != "node.list" && !ownerRead {
				err = remoteScopeUnavailable()
			}
		}
		if err == nil && token {
			for _, workspace := range prepared.Resources {
				var present int
				lookupErr := state.DB().QueryRowContext(ctx, `SELECT 1 FROM res_workspace w JOIN res_node n ON n.id=w.authority_node WHERE w.id=? AND w.state='active' AND n.is_self=1`, workspace).Scan(&present)
				if errors.Is(lookupErr, sql.ErrNoRows) {
					err = errs.New(errs.PermissionDenied, "token_workspace_unavailable", "令牌需要本机真实登记的活动工作区")
					break
				}
				if lookupErr != nil {
					err = lookupErr
					break
				}
			}
		}
		return prepared, err
	}
}

// ownerSummaryReads 是节点主人令牌可调用的无项目范围只读操作：只返回节点级摘要，
// 不读取项目内容或宿主文件。新增前须确认它不按调用者以外的范围泄露内容。
var ownerSummaryReads = map[string]bool{
	"hub.overview":       true,
	"hub.listeners":      true,
	"plugin.list":        true,
	"plugin.catalog":     true,
	"plugin.composition": true,
}

func remoteScopeUnavailable() error {
	return errs.New(errs.PermissionDenied, "scope_operation_unavailable", "该操作尚未提供可验证的项目范围")
}

// resolveFileScope 保持文件路径语义，真实位置只用于边界校验。
func resolveFileScope(ctx context.Context, resources *resource.Manager, root, input string, remote bool) (string, string, error) {
	if strings.HasPrefix(input, "unimi://") {
		resolved, err := resources.Resolve(ctx, input, "")
		if err != nil {
			return "", "", err
		}
		address, err := url.Parse(input)
		if err != nil {
			return "", "", err
		}
		_, relative, _ := strings.Cut(strings.TrimPrefix(address.Path, "/"), "/")
		// Resolve 已验证归属；文件层仍需看到原路径的末端链接以保留 stat/write 语义。
		native := filepath.Join(resolved.Workspace.SourcePath, filepath.FromSlash(relative))
		return native, resolved.Workspace.ID, nil
	}
	if root == "" || input == "" || strings.ContainsRune(input, 0) {
		return "", "", errs.New(errs.InvalidInput, "invalid_path", "需要显式工作根内的有效路径")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", "", err
	}
	native := input
	if !filepath.IsAbs(input) {
		if !fs.ValidPath(filepath.ToSlash(input)) {
			return "", "", errs.New(errs.InvalidInput, "invalid_path", "文件路径必须是工作根内的有效相对路径")
		}
		native = filepath.Join(absRoot, input)
	}
	relative, err := filepath.Rel(absRoot, native)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", "", errs.New(errs.PermissionDenied, "outside_root", "路径超出显式工作根")
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", "", err
	}
	realPath, err := scopeCanonicalPath(native)
	if err != nil {
		return "", "", err
	}
	relative, err = filepath.Rel(realRoot, realPath)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", "", errs.New(errs.PermissionDenied, "outside_root", "路径真实位置超出显式工作根")
	}
	resolved, err := resources.Resolve(ctx, native, "")
	if err == nil {
		return native, resolved.Workspace.ID, nil
	}
	// 仅本机保留未登记路径；逻辑地址、越界和已登记目录失效都不能进入此分支。
	reason := errs.Normalize(err).Reason
	if !remote && (reason == "outside_workspace" || reason == "workspace_root_required") {
		return native, "", nil
	}
	return "", "", err
}

// scopeCanonicalPath 允许尚未创建的叶路径，现有祖先必须能解析到真实位置。
func scopeCanonicalPath(input string) (string, error) {
	current := input
	var missing []string
	for {
		real, err := filepath.EvalSymlinks(current)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				real = filepath.Join(real, missing[i])
			}
			return real, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if info, statErr := os.Lstat(current); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", errs.New(errs.PermissionDenied, "symlink_unavailable", "符号链接目标不可用，无法确认项目范围")
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}
