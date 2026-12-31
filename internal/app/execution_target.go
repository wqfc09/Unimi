package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/source"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/resource"
	files "github.com/wqfc09/unimi/plugins/filesystem-files"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
	unimitools "github.com/wqfc09/unimi/plugins/unimi-tools"
	"github.com/wqfc09/unimi/unimifs"
)

// ExecutionTargetInput 由站主按流量成本从低到高列出可替代的绑定。指定一个即可固定节点。
type ExecutionTargetInput struct {
	Client    string   `json:"client"`
	Bindings  []string `json:"bindings"`
	Operation string   `json:"operation,omitempty"`
	Workspace string   `json:"workspace,omitempty"`
	Path      string   `json:"path,omitempty"`
	Snapshot  string   `json:"snapshot,omitempty"`
	Work      string   `json:"work,omitempty"`
}

type executionCandidate struct {
	Binding   string `json:"binding"`
	Node      string `json:"node,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Bytes     *int64 `json:"bytes,omitempty"`
}

type executionPlan struct {
	Action     string               `json:"action"`
	Binding    string               `json:"binding,omitempty"`
	Tool       string               `json:"tool,omitempty"`
	Work       string               `json:"work,omitempty"`
	State      string               `json:"state,omitempty"`
	Candidates []executionCandidate `json:"candidates,omitempty"`
	Next       string               `json:"next"`
}

func (m *nodeChannels) executionTarget(env *cloud.Module, home string) op.Def {
	return op.Def{Name: "local.execution_target", Summary: "按站主流量优先顺序探测授权工作区，已有任务只查原绑定", Input: ExecutionTargetInput{}, Output: executionPlan{}, Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch,
		Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			return m.selectExecution(ctx, env, home, args.(ExecutionTargetInput))
		}}
}

func (m *nodeChannels) selectExecution(ctx context.Context, env *cloud.Module, home string, in ExecutionTargetInput) (executionPlan, error) {
	if env == nil {
		return executionPlan{}, errs.New(errs.Unavailable, "cloud_unconfigured", "未配置云环境绑定")
	}
	if in.Client == "" || len(in.Bindings) == 0 {
		return executionPlan{}, errs.New(errs.InvalidInput, "target_bindings_required", "请指定客户端和按流量优先排列的绑定")
	}
	if in.Work != "" {
		return m.originalExecution(ctx, env, in)
	}
	if in.Path == "" {
		in.Path = "."
	}
	if in.Path != "." && unimifs.CheckPath(in.Path) != nil || in.Snapshot != "" && in.Workspace == "" {
		return executionPlan{}, errs.New(errs.InvalidInput, "target_source_invalid", "需要工作区内相对路径，固定快照还需工作区标识")
	}
	if in.Operation == "" {
		in.Operation = "work_run"
	}
	name := map[string]string{"work_run": "env.run", "ssh_exec": "env.ssh", "files_read": "env.read", "files_ls": "env.ls", "ssh_sftp": "env.sftp", "browser_playwright": "env.playwright"}[in.Operation]
	if name == "" {
		return executionPlan{}, errs.New(errs.InvalidInput, "target_operation_invalid", "请使用支持的公开执行或读取工具名")
	}
	if !m.begin() {
		return executionPlan{}, errs.New(errs.Unavailable, "node_channel_stopping", "节点服务正在结束")
	}
	defer m.workers.Done()
	plan := executionPlan{Action: "blocked", Next: "请检查候选的授权、能力和数据位置"}
	for _, id := range in.Bindings {
		if err := ctx.Err(); err != nil {
			return executionPlan{}, err
		}
		b, ok := env.Binding(in.Client, id)
		c := executionCandidate{Binding: id}
		switch {
		case !ok:
			c.Reason = "binding_unavailable"
		case !env.Enabled(id):
			c.Reason = "binding_paused"
		case in.Workspace != "" && in.Workspace != b.Workspace:
			c.Reason = "workspace_mismatch"
		case !env.Supports(b, name):
			c.Reason = "capability_missing"
		default:
			c.Node, c.Workspace = b.Node, b.Workspace
			probe, cancel := context.WithTimeout(ctx, 4*time.Second)
			c.Reason = m.probeExecution(probe, in, &c)
			if (c.Reason == "" || c.Reason == "restore_required") && name != "env.read" && name != "env.ls" && !executionSSHReady(probe, home, b.Node) {
				c.Reason = "ssh_unavailable"
			}
			cancel()
		}
		plan.Candidates = append(plan.Candidates, c)
		if c.Reason == "restore_required" {
			plan.Action, plan.Binding = "restore_required", id
			plan.Next = "先在目标节点核验仓库、空间与恢复授权，按需恢复到独立目录，再确认绑定路径。未读取快照正文"
			break
		}
		if c.Reason == "" {
			plan.Action, plan.Binding, plan.Tool = "result_only", id, in.Operation
			plan.Next = "由原授权客户端以该绑定 id 调用工具，只回传所需结果"
			if name != "env.read" && name != "env.ls" {
				plan.Next += "。SSH 身份、执行权限及运行环境由调用时核验"
			}
			if name == "env.run" {
				plan.Next += "。传入 command 和唯一 idempotency_key，保存 work，后续用同一 id 调用 work_wait 或 work_attach"
			}
			break
		}
	}
	return plan, nil
}

// 原任务也可能已结束。只取回执状态，避免读取命令、输出或用户凭据。
func (m *nodeChannels) originalExecution(ctx context.Context, env *cloud.Module, in ExecutionTargetInput) (executionPlan, error) {
	p := executionPlan{Action: "blocked", Work: in.Work, Next: "请核对原任务与绑定，勿重新提交或改派"}
	var principal authz.Principal
	var ref, state string
	err := m.state.DB().QueryRowContext(ctx, `SELECT w.provider_ref,w.state,o.principal,o.client FROM work w JOIN op_log o ON o.id=w.op AND o.work=w.id AND o.principal=w.principal
	WHERE w.id=? AND w.plugin=? AND o.client IS NOT NULL AND w.provider_ref IS NOT NULL`, in.Work, unimitools.ID).Scan(&ref, &state, &principal.ID, &principal.Client)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	for _, id := range in.Bindings {
		b, ok := env.Binding(in.Client, id)
		if ok && principal.ID == authz.Identity(ctx).ID && strings.HasPrefix(ref, unimitools.ID+":"+bindingRef(principal, b)+":") {
			p.Action, p.Binding, p.Tool, p.State = "reconcile", id, "work_status", state
			p.Next = "用原客户端和绑定核对 work_status。结果未知时仅接回原任务，勿重发命令"
			if !env.Enabled(id) {
				p.Next = "原绑定已暂停。核对任务状态，恢复授权后才能用原客户端接回，勿重发命令"
			}
			break
		}
	}
	return p, nil
}

func (m *nodeChannels) probeExecution(ctx context.Context, in ExecutionTargetInput, c *executionCandidate) string {
	call := func(name string, input any, out any) string {
		raw, err := json.Marshal(input)
		if err != nil {
			return "invalid_request"
		}
		result := m.call(ctx, nodeCallRequest{Target: c.Node, Request: op.Request{Name: name, Args: raw}})
		if result.Err != nil {
			switch result.Err.Code {
			case errs.PermissionDenied:
				return "access_denied"
			case errs.NotFound:
				return "source_missing"
			default:
				return "probe_unavailable"
			}
		}
		body, err := json.Marshal(result.Data)
		if err != nil || json.Unmarshal(body, out) != nil {
			return "invalid_metadata"
		}
		return ""
	}
	if in.Snapshot != "" {
		// 固定版本只认权威登记和已验证位置。实时工作区可能已经改变。
		var item host.Resource
		if reason := call(envelope.SnapshotInspect, snapshotLookup{Workspace: c.Workspace, Snapshot: in.Snapshot}, &item); reason != "" {
			return reason
		}
		var data host.SnapshotData
		if item.Kind != "snapshot" || item.Node != c.Node || item.ID != in.Snapshot || json.Unmarshal(item.Data, &data) != nil || data.Workspace != c.Workspace || data.Abandoned || data.SourceRevision == nil || *data.SourceRevision == "" {
			return "snapshot_unconfirmed"
		}
		var records []resource.SnapshotRecord
		if reason := call("snapshot.list", resource.WorkspaceInput{Workspace: c.Workspace}, &records); reason != "" {
			return reason
		}
		for _, r := range records {
			if r.Snapshot != in.Snapshot || r.Workspace != c.Workspace {
				continue
			}
			for _, loc := range r.Locations {
				if loc.State == "verified" && loc.VerifiedAt != nil {
					c.Bytes = r.Size
					return "restore_required"
				}
			}
		}
		return "snapshot_unverified"
	}
	var info source.Info
	if reason := call("fs.stat", files.StatInput{Workspace: c.Workspace, Path: in.Path}, &info); reason != "" {
		return reason
	}
	if info.Revision == "" || info.Size < 0 || (!info.IsDir && !info.Mode.IsRegular()) {
		return "invalid_metadata"
	}
	if !info.IsDir {
		c.Bytes = &info.Size
	}
	switch in.Operation {
	case "files_read":
		if info.IsDir {
			return "file_required"
		}
	case "files_ls":
		if !info.IsDir {
			return "directory_required"
		}
	}
	return ""
}

// 经节点通道确认 SSH 服务能应答。认证留给原客户端的工具调用。
func executionSSHReady(ctx context.Context, home, node string) bool {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(home, "run", "ssh-"+node+".sock"))
	if err != nil {
		return false
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if conn.SetReadDeadline(deadline) != nil {
		return false
	}
	var banner [8]byte
	_, err = io.ReadFull(conn, banner[:])
	return err == nil && string(banner[:]) == "SSH-2.0-"
}
