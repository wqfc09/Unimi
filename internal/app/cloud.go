package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/resource"
	"github.com/wqfc09/unimi/core/core/work"
	"github.com/wqfc09/unimi/internal/unimissh"
	browser "github.com/wqfc09/unimi/plugins/browser"
	desktopagent "github.com/wqfc09/unimi/plugins/computer-use/agent"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
	fileagent "github.com/wqfc09/unimi/plugins/filesystem-files/agent"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
	sshagent "github.com/wqfc09/unimi/plugins/transport-ssh"
	unimitools "github.com/wqfc09/unimi/plugins/unimi-tools"
)

func cloudCaller(ctx context.Context) string {
	origin, _ := ctx.Value(developmentOrigin{}).(developmentCaller)
	return origin.mcp
}

func checkCloud(ctx context.Context, m *cloud.Module, name string) error {
	p := authz.Identity(ctx)
	origin, _ := ctx.Value(developmentOrigin{}).(developmentCaller)
	local := p.AgentThread == "" && p.ViaNode == ""
	switch {
	case name == "local.status", name == "local.execution_target", name == "local.connect", name == "local.work_sync", name == "work.handoff":
		if origin.browser || origin.mcp != "" || p.Access.ReadOnly && (name == "work.handoff" || name == "local.connect") {
			break
		}
		if local && p.Access.Owner && p.TokenHash == "" && p.SystemPlugin == "" {
			return nil
		}
	case name == "env.inspect", name == "env.admin_cancel":
		if local && origin.browser && p.Access.Owner && !p.Access.ReadOnly && p.SystemPlugin == "" {
			return nil
		}
	case name == "env.status", name == "env.set":
		if local && p.Access.Owner && (origin.browser || name == "env.status" && p.TokenHash == "") {
			return nil
		}
	case strings.HasPrefix(name, "env.") || m != nil && m.Declared(name):
		if local && m != nil && p.TokenHash != "" && m.Allows(origin.mcp, name) {
			return nil
		}
	default:
		if m == nil || name == "tools.search" || !m.HasClient(origin.mcp) && !m.HasClient(p.Client) {
			return nil
		}
	}
	return errs.New(errs.PermissionDenied, "cloud_client_denied", "该入口未获云端环境操作权限")
}

type cloudRuntime struct {
	version  func() int64
	manager  *work.Manager
	home     string
	links    *nodeChannels
	desktops desktopSessions
}

func (r *cloudRuntime) execute(ctx context.Context, b cloud.Binding, _ string, args any) (any, error) {
	if r.links == nil || !r.links.begin() {
		return nil, errs.New(errs.Unavailable, "cloud_offline", "节点服务不可用")
	}
	defer r.links.workers.Done()
	call := func(name, path string, input any) (any, error) {
		raw, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		result := r.links.call(ctx, nodeCallRequest{Target: b.Node, Request: op.Request{Name: name, Args: raw}})
		result = workspaceFileResult(result, name, path)
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Data, nil
	}
	switch in := args.(type) {
	case fileagent.ListInput:
		return call("fs.list", in.Path, files.ListInput{Workspace: b.Workspace, Path: in.Path})
	case fileagent.ReadInput:
		return call("fs.excerpt", in.Path, files.ExcerptInput{Workspace: b.Workspace, Path: in.Path, Offset: in.Offset, Limit: in.Limit, Query: in.Query})
	case fileagent.WriteInput:
		return call("fs.write", in.Path, files.WriteInput{Workspace: b.Workspace, Path: in.Path, Content: in.Content, IfRevision: in.Revision})
	case fileagent.EditInput:
		return call("fs.edit", in.Path, files.EditInput{Workspace: b.Workspace, Path: in.Path, Old: in.Old, New: in.New, Revision: in.Revision})
	case fileagent.GitInput:
		data, err := call("workspace.status", "", resource.WorkspaceInput{Workspace: b.Workspace})
		if err != nil {
			return nil, err
		}
		var status resource.Status
		if !decodeWorkspaceData(data, &status) {
			return nil, errs.New(errs.Internal, "cloud_git_invalid", "节点未返回工作区状态")
		}
		return map[string]any{"kind": status.Workspace.Kind, "git": status.Git, "source_available": status.SourceAvailable, "source_reason": status.SourceReason}, nil
	case sshagent.SSHInput, sshagent.SFTPInput, browser.PlaywrightInput, desktopagent.CUAReferenceInput, desktopagent.CUARunInput, desktopagent.CUAResetInput:
		client, err := r.authorizedSSH(ctx, b)
		if err != nil {
			return nil, err
		}
		if cmd, ok := args.(sshagent.SSHInput); ok {
			if strings.TrimSpace(cmd.Command) == "" {
				return nil, errs.New(errs.InvalidInput, "cloud_command_required", "请指定 Bash 命令")
			}
			if step := unimitools.ActiveSSH(ctx); step != nil {
				return r.followSSH(ctx, b, client, step, cmd.Command)
			}
			return client.Run(ctx, cmd.Command)
		}
		if browser, ok := args.(browser.PlaywrightInput); ok {
			return runPlaywright(ctx, client, b, browser)
		}
		if sftp, ok := args.(sshagent.SFTPInput); ok {
			return cloudSFTP(ctx, client, sftp)
		}
		return r.desktops.invoke(ctx, client, b, args)
	}
	return nil, errs.New(errs.Internal, "cloud_unknown_operation", "未配置此云端工具")
}

// 每次开 SSH 通道前复核工作区委托，命令权限由对端独立的 UnimiSSH 授予。
func (r *cloudRuntime) authorizedSSH(ctx context.Context, b cloud.Binding) (unimissh.ClientConfig, error) {
	raw, err := json.Marshal(files.StatInput{Workspace: b.Workspace, Path: "."})
	if err != nil {
		return unimissh.ClientConfig{}, err
	}
	result := r.links.call(ctx, nodeCallRequest{Target: b.Node, Request: op.Request{Name: "fs.stat", Args: raw}})
	if result.Err != nil {
		return unimissh.ClientConfig{}, result.Err
	}
	return unimissh.ClientConfig{Address: "unix:" + filepath.Join(r.home, "run", "ssh-"+b.Node+".sock"), User: b.SSHUser, IdentityFile: b.IdentityFile, HostPublicKeyFile: b.HostPublicKeyFile}, nil
}

func jobToken(binding, work, attempt string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(binding+":"+work+":"+attempt)))
}

// 以原绑定、Work 和步骤尝试确定同一远端任务。重连路径只携带令牌与已落库的游标。
func (r *cloudRuntime) followSSH(ctx context.Context, b cloud.Binding, client unimissh.ClientConfig, step *unimitools.SSHStep, command string) (any, error) {
	wid := step.Handle.ID()
	identity := authz.Identity(ctx)
	ref := bindingRef(identity, b)
	token := jobToken(ref, string(wid), string(step.Attempt))
	var checkpoint *unimissh.JobMirror
	if !step.Observe {
		snapshot, err := r.manager.Mirror(ctx, wid, identity.ID, ref, r.version())
		if err != nil {
			return nil, err
		}
		if snapshot.LastAttempt != step.Attempt || snapshot.LastKind != "env.ssh" || snapshot.State != "running" {
			return nil, errs.New(errs.Conflict, "ssh_attempt_changed", "原 SSH 尝试已改变")
		}
		checkpoint = sshMirror(snapshot)
	}
	cursor := 0
	if step.Observe {
		size, err := r.manager.OutputSize(ctx, wid)
		if err != nil || size < step.Offset {
			return nil, errs.New(errs.UnknownOutcome, "ssh_cursor_unknown", "无法确认原步骤的输出位置")
		}
		cursor = size - step.Offset
		command = ""
	}
	watch, detach := context.WithCancelCause(ctx)
	defer detach(nil)
	stop := context.AfterFunc(r.links.ctx, func() { detach(unimissh.ErrJobDetached) })
	defer stop()
	result, err := client.FollowMirroredJob(watch, token, command, cursor, r.manager.Output(watch, wid), checkpoint)
	if err == nil {
		return result, nil
	}
	if errors.Is(err, unimissh.ErrJobNotStarted) {
		return nil, errs.New(errs.Unavailable, "ssh_job_not_started", "执行节点未受理后台命令，请检查 UnimiSSH 版本、连接及可用容量")
	}
	failure := errs.New(errs.UnknownOutcome, "ssh_result_unconfirmed", "尚未收到远端命令的退出回执。请用原 Work 接回，勿重复启动命令")
	if errors.Is(err, unimissh.ErrJobMissing) {
		failure = errs.New(errs.UnknownOutcome, "ssh_job_missing", "执行节点已无原命令回执，请核对目标状态，勿重复执行")
	}
	failure.SideEffect = errs.SideEffectPossible
	return nil, failure
}

func cloudSFTP(ctx context.Context, c unimissh.ClientConfig, in sshagent.SFTPInput) (any, error) {
	path := in.Path
	if !fs.ValidPath(path) {
		return nil, errs.New(errs.InvalidInput, "cloud_sftp_path", "需要相对路径")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	s, err := c.OpenSFTP(ctx)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	info, err := s.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		entries, err := s.ReadDir(path)
		if err != nil {
			return nil, err
		}
		items := make([]map[string]any, 0, len(entries))
		for _, entry := range entries {
			items = append(items, map[string]any{"name": entry.Name(), "size": entry.Size(), "is_dir": entry.IsDir()})
		}
		return map[string]any{"entries": items}, nil
	}
	f, err := s.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const maxText = 16 << 10
	if in.Offset < 0 || in.Offset > info.Size() {
		return nil, errs.New(errs.InvalidInput, "cloud_sftp_offset", "偏移超出文件范围")
	}
	data, err := io.ReadAll(io.NewSectionReader(f, in.Offset, maxText+1))
	if err != nil {
		return nil, err
	}
	more := len(data) > maxText
	if more {
		n := maxText
		for n > maxText-3 && !utf8.RuneStart(data[n]) {
			n--
		}
		data = data[:n]
	}
	if !utf8.Valid(data) {
		return nil, errs.New(errs.InvalidInput, "cloud_sftp_text", "文件需要 UTF-8 文本和对齐的字节偏移")
	}
	return map[string]any{"content": string(data), "truncated": more, "next_offset": in.Offset + int64(len(data))}, nil
}
