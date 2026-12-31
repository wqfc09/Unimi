package app

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/source"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/framing/httpjson"
	"github.com/wqfc09/unimi/core/core/store"
)

type workspaceCatalogInput struct{ items []workspaceItem }
type workspaceItem struct {
	Kind      string `json:"kind,omitempty"`
	Workspace string `json:"workspace"`
	Label     string `json:"label"`
	Root      string `json:"root"`
	Writable  bool   `json:"writable"`
	Terminal  bool   `json:"terminal,omitempty"`
}
type workspaceNode struct {
	Network    *networkView    `json:"network,omitempty"`
	Managed    bool            `json:"managed,omitempty"`
	Route      string          `json:"route,omitempty"`
	LatencyMS  *int64          `json:"latency_ms,omitempty"`
	LastError  string          `json:"last_error,omitempty"`
	Node       string          `json:"node"`
	Label      string          `json:"label"`
	Online     bool            `json:"online"`
	Status     string          `json:"status"`
	LastSeen   *time.Time      `json:"last_seen,omitempty"`
	Workspaces []workspaceItem `json:"workspaces"`
}

// 只在源节点准备可见项目。已配对或持有一条同步投影，均不代表有目录读取权限。
func visibleWorkspaces(ctx context.Context, state *store.Store) ([]workspaceItem, error) {
	rows, err := state.DB().QueryContext(ctx, `SELECT n.id,w.id,w.label,w.kind,n.path_name,w.path_name FROM res_workspace w JOIN res_node n ON w.authority_node=n.id WHERE n.is_self=1 AND w.state='active' AND w.source_kind='local' ORDER BY w.label,w.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var node string
	items := []workspaceItem{}
	for rows.Next() {
		var item workspaceItem
		var hostName, name string
		if err := rows.Scan(&node, &item.Workspace, &item.Label, &item.Kind, &hostName, &name); err != nil {
			return nil, err
		}
		item.Root = "unimi://" + hostName + "/" + name
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	policy := authz.NewScopedPolicy(authz.NewTokens(state, node), authz.NewDelegations(state, node))
	visible := items[:0]
	for _, item := range items {
		access := authz.Request{Node: node, Resources: []string{item.Workspace}, Operation: "fs.list", Risk: op.RiskRead}
		if err := policy.Check(ctx, access); err != nil {
			if errs.Normalize(err).Code == errs.PermissionDenied {
				continue
			}
			return nil, err
		}
		access.Risk, access.Operation = op.RiskWrite, "fs.write"
		err := policy.Check(ctx, access)
		if err != nil && errs.Normalize(err).Code != errs.PermissionDenied {
			return nil, err
		}
		item.Writable = err == nil
		visible = append(visible, item)
	}
	return visible, nil
}

func workspaceCatalogDefinition() op.Def {
	return op.Def{Name: "workspace.list", Summary: "列出当前主体能读取的本机工作区", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: workspaceCatalogInput{}, Output: []workspaceItem{}, Handler: func(_ context.Context, args any, _ host.WorkHandle) (any, error) {
		return args.(workspaceCatalogInput).items, nil
	}}
}

func (c *clientFace) workspaceOwner(w http.ResponseWriter, r *http.Request, risk op.Risk) (context.Context, bool) {
	w.Header().Set("Cache-Control", "no-store")
	if !c.requireHost(w, r) {
		return nil, false
	}
	p, failure := c.authenticate(r)
	if failure != nil {
		httpjson.WriteTransportError(w, http.StatusUnauthorized, failure)
		return nil, false
	}
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || !strings.HasPrefix(cookie.Value, "web.") || len(r.Header.Values("Authorization")) > 0 || !c.sameOrigin(r) || !p.Access.Owner || p.AgentThread != "" {
		httpjson.WriteTransportError(w, http.StatusForbidden, errs.New(errs.PermissionDenied, "workspace_browser_required", "请通过一次性登录链接重新登录本人工作台"))
		return nil, false
	}
	ctx := authz.WithPrincipal(r.Context(), p)
	policy := authz.NewScopedPolicy(c.tokens, authz.LocalPolicy{})
	if err := policy.Check(ctx, authz.Request{Node: c.node, Operation: "workspace.browser", Risk: risk}); err != nil {
		httpjson.WriteTransportError(w, http.StatusForbidden, errs.Normalize(err))
		return nil, false
	}
	return ctx, true
}

func (c *clientFace) callTarget(ctx context.Context, node string, req op.Request) op.Result {
	if node == c.node {
		return c.call(ctx, req)
	}
	if c.nodes == nil || !c.nodes.begin() {
		return op.Result{Err: errs.New(errs.Unavailable, "node_unavailable", "节点服务不可用")}
	}
	defer c.nodes.workers.Done()
	risk, ok := c.nodes.dispatcher.Risk(req.Name)
	if !ok {
		return op.Result{Err: errs.New(errs.NotFound, "operation_not_found", "未启用该操作")}
	}
	if err := authz.NewScopedPolicy(c.tokens, authz.LocalPolicy{}).Check(ctx, authz.Request{Node: c.node, Operation: req.Name, Risk: risk}); err != nil {
		return op.Result{Err: errs.Normalize(err)}
	}
	return c.nodes.call(ctx, nodeCallRequest{Target: node, Request: req})
}

func (c *clientFace) workspaceDirectory(w http.ResponseWriter, r *http.Request) {
	ctx, ok := c.workspaceOwner(w, r, op.RiskRead)
	if !ok {
		return
	}
	nodes, err := c.workspaceNodes(ctx)
	if err != nil {
		httpjson.WriteResult(w, op.Result{Err: errs.Normalize(err)}, httpjson.StatusAlwaysOK)
		return
	}
	httpjson.WriteResult(w, op.Result{Data: map[string]any{"nodes": nodes}}, httpjson.StatusAlwaysOK)
}

func (c *clientFace) workspaceNodes(ctx context.Context) ([]workspaceNode, error) {
	nodes, err := c.nodes.directoryNodes(ctx)
	if err != nil {
		return nil, err
	}
	var group sync.WaitGroup
	var localErr error
	for i := range nodes {
		n := &nodes[i]
		group.Go(func() {
			callCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
			defer cancel()
			res := c.callTarget(callCtx, n.Node, op.Request{Name: "workspace.list"})
			if n.Node == c.node && res.Err != nil {
				localErr = res.Err
				return
			}
			n.applyCatalog(res)
			for j := range n.Workspaces {
				item := &n.Workspaces[j]
				item.Terminal = c.terminals.enabled(n.Node, item.Workspace)
			}
		})
	}
	group.Wait()
	return nodes, localErr
}

func (c *clientFace) workspaceInvoke(w http.ResponseWriter, r *http.Request) {
	ctx, ok := c.workspaceOwner(w, r, op.RiskRead)
	if !ok {
		return
	}
	if media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); strings.TrimSpace(media) != "application/json" {
		httpjson.WriteTransportError(w, http.StatusUnsupportedMediaType, errs.New(errs.InvalidInput, "json_required", "请求须为 application/json"))
		return
	}
	req, failure := httpjson.DecodeRequest(w, r, httpjson.MaxRequestBytes)
	if failure != nil {
		httpjson.WriteResult(w, op.Result{Err: failure}, httpjson.StatusAlwaysOK)
		return
	}
	switch req.Name {
	case "fs.list", "fs.read", "fs.stat", "fs.write", "op.status":
	default:
		httpjson.WriteTransportError(w, http.StatusForbidden, errs.New(errs.PermissionDenied, "workspace_operation_denied", "工作台不支持该操作"))
		return
	}
	q := r.URL.Query()
	result := c.workspaceCall(ctx, q.Get("target"), q.Get("workspace"), req)
	httpjson.WriteResult(w, result, httpjson.StatusAlwaysOK)
}

// 工作区编号只取自绑定目标，实际路径和授权在持有工作区的节点解析。
func (c *clientFace) workspaceCall(ctx context.Context, node, workspace string, req op.Request) op.Result {
	if kind, _, err := ids.Parse(workspace); err != nil || kind != ids.KindWorkspace || node == "" {
		return op.Result{Err: errs.New(errs.InvalidInput, "workspace_target_required", "请选择节点与工作区")}
	}
	var args map[string]json.RawMessage
	var relative string
	if json.Unmarshal(req.Args, &args) != nil || args == nil || req.Name != "op.status" && (json.Unmarshal(args["path"], &relative) != nil || relative == "") {
		return op.Result{Err: errs.New(errs.InvalidInput, "workspace_path_required", "请选择工作区内的路径")}
	}
	for k := range args {
		if strings.EqualFold(k, "workspace") || strings.EqualFold(k, "recursive") {
			return op.Result{Err: errs.New(errs.InvalidInput, "workspace_argument_invalid", "工作区由当前目标指定，目录仅列举一层")}
		}
	}
	args["workspace"], _ = json.Marshal(workspace)
	req.Args, _ = json.Marshal(args)
	return workspaceFileResult(c.callTarget(ctx, node, req), req.Name, relative)
}
func workspaceFileResult(result op.Result, name, relative string) op.Result {
	if result.Err != nil {
		return result
	}
	switch name {
	case "fs.list":
		var items []source.Info
		if !decodeWorkspaceData(result.Data, &items) {
			return op.Result{Op: result.Op, Err: errs.New(errs.Internal, "workspace_list_invalid", "文件列表无效")}
		}
		for i := range items {
			items[i].Path = path.Join(relative, path.Base(items[i].Path))
		}
		result.Data = items
	case "fs.stat", "fs.write", "fs.edit":
		var item source.Info
		if !decodeWorkspaceData(result.Data, &item) {
			return op.Result{Op: result.Op, Err: errs.New(errs.Internal, "workspace_info_invalid", "文件信息无效")}
		}
		item.Path = relative
		result.Data = item
	}
	return result
}
