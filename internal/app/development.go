package app

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/plugins/development"
	"github.com/wqfc09/unimi/plugins/filesystem-files"
)

// 仅由经过认证的入口设置。OAuth 应用与授权它的浏览器可能属于同一主体。
type developmentOrigin struct{}
type developmentCaller struct {
	mcp     string
	browser bool
}

func checkDevelopment(ctx context.Context, client string, request authz.Request) error {
	p := authz.Identity(ctx)
	origin, _ := ctx.Value(developmentOrigin{}).(developmentCaller)
	agent := client != "" && origin.mcp == client && p.TokenHash != "" && p.AgentThread == "" && p.ViaNode == ""
	switch request.Operation {
	case "dev.review", "dev.decide":
		if origin.browser && p.Access.Owner && p.AgentThread == "" && p.ViaNode == "" {
			return nil
		}
	case "dev.context", "dev.read", "dev.propose":
		if agent {
			return nil
		}
	default:
		// 指定的开发客户端只获得开发工具，不能从通用调用或 HTTP API 绕回宿主文件操作。
		if request.Operation == "tools.search" || client == "" || (!agent && client != p.Client) {
			return nil
		}
	}
	return errs.New(errs.PermissionDenied, "development_client_denied", "当前入口未获此开发操作权限")
}

func bindDevelopment(m *development.Module, links *nodeChannels) {
	call := func(ctx context.Context, name string, args any) op.Result {
		if !links.begin() {
			return op.Result{Err: errs.New(errs.Unavailable, "node_channel_stopping", "节点服务正在结束")}
		}
		defer links.workers.Done()
		raw, err := json.Marshal(args)
		if err != nil {
			return op.Result{Err: errs.Normalize(err)}
		}
		return links.call(ctx, nodeCallRequest{Target: m.Config.Node, Request: op.Request{Name: name, Args: raw}})
	}
	m.Read = func(ctx context.Context, path string) (development.File, error) {
		r := call(ctx, "fs.read", files.ReadInput{Workspace: m.Config.Workspace, Path: path})
		if r.Err != nil {
			return development.File{}, r.Err
		}
		var out development.File
		if !decodeWorkspaceData(r.Data, &out) {
			return out, errs.New(errs.Internal, "development_read_invalid", "文件节点返回无效数据")
		}
		return out, nil
	}
	m.Apply = func(ctx context.Context, p development.Proposal) op.Result {
		if strings.TrimSpace(p.Revision) == "" {
			return op.Result{Err: errs.New(errs.Precondition, "development_revision_required", "缺少文件基线")}
		}
		return call(ctx, "fs.write", files.WriteInput{Workspace: m.Config.Workspace, Path: p.Path, Content: p.After, IfRevision: p.Revision})
	}
}
