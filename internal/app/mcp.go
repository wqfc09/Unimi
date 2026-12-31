package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/dispatch"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
)

// 只有明确绑定的云端客户端能使用对端的 SSH、临时浏览器和桌面。
type apiKeyExecutionPolicy struct {
	base              authz.Authorizer
	checkAgent        func(context.Context, authz.Request) error
	developmentClient string
	cloud             *cloud.Module
}

func (p apiKeyExecutionPolicy) Check(ctx context.Context, request authz.Request) error {
	if err := checkCloud(ctx, p.cloud, request.Operation); err != nil {
		return err
	}
	if err := checkDevelopment(ctx, p.developmentClient, request); err != nil {
		return err
	}
	// 线程通过原生工具访问副本。目录、直接调用和 op.invoke 共用同一授权入口。
	if authz.Identity(ctx).AgentThread != "" {
		switch request.Operation {
		case "tools.search", "plan.get", "plan.update", "inbox.list", "inbox.ack", "inbox.send", "note.add", "note.list":
			if p.checkAgent == nil {
				return errs.New(errs.PermissionDenied, "agent_check_unavailable", "缺少线程授权核验器")
			}
			if !request.Discovery {
				if err := p.checkAgent(ctx, request); err != nil {
					return err
				}
			}
		case "work.cancel":
			return errs.New(errs.PermissionDenied, "agent_task_control_required", "Agent需通过线程管理入口中断执行，不能取消同一用户的其他宿主任务")
		default:
			return errs.New(errs.PermissionDenied, "agent_private_workspace_required", "线程仅可使用获准的协作操作，文件和命令由沙箱内原生工具执行")
		}
	}
	if authz.Identity(ctx).TokenHash != "" && request.Risk == op.RiskExec && (p.cloud == nil || !p.cloud.Allows(cloudCaller(ctx), request.Operation)) {
		return errs.New(errs.Precondition, "sandbox_execution_unavailable", "当前API key入口尚未接通隔离执行，不能启动宿主命令或Agent")
	}
	return p.base.Check(ctx, request)
}

// validateMCPListen 校验命令行覆盖的客户端面地址：只听回环（0097）。
func validateMCPListen(address string) error {
	if address == "" {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil || host != "127.0.0.1" && host != "::1" {
		return errs.New(errs.InvalidInput, "mcp_loopback_required", "客户端面（含MCP）监听必须显式使用127.0.0.1或[::1]")
	}
	return nil
}

// newMCPHandler逐HTTP请求认证，不用MCP session或客户端自报字段建立身份。
// authority 是客户端面监听地址；public 是 [listen].public_url，经 nginx 或 Cloudflare
// 访问时 Host 与 Origin 为该地址（反代须透传 Host）。
func newMCPHandler(tokens *authz.Tokens, dispatcher *dispatch.Dispatcher, authority string, public *url.URL, chat *chatOAuth, env *cloud.Module) (http.Handler, error) {
	invokeSchema, err := mcpInvokeSchema()
	if err != nil {
		return nil, err
	}
	skills, err := loadSkills()
	if err != nil {
		return nil, err
	}
	buildServer := func(ctx context.Context, viaOAuth bool) (*mcp.Server, error) {
		// Stateless模式每请求创建服务器；目录和权限不会从另一个客户端继承。
		var toolMeta mcp.Meta
		if viaOAuth {
			toolMeta = mcp.Meta{"securitySchemes": []map[string]any{{"type": "oauth2", "scopes": []string{"mcp"}}}}
		}
		catalog := dispatcher.CallFromMCP(ctx, op.Request{Name: "tools.search", Args: json.RawMessage(`{}`)})
		var instructions string
		if env != nil {
			instructions = env.Instructions(cloudCaller(ctx))
		}
		server := mcp.NewServer(&mcp.Implementation{Name: "unimi", Title: "Unimi", Description: "Workspace tasks and node status", Version: "0.1.0-alpha-dev"}, &mcp.ServerOptions{
			Instructions: instructions,
			Capabilities: &mcp.ServerCapabilities{
				Tools:      &mcp.ToolCapabilities{ListChanged: false},
				Resources:  &mcp.ResourceCapabilities{ListChanged: false},
				Extensions: map[string]any{skillsExtension: map[string]any{}},
			},
		})
		bound := env != nil && env.HasClient(cloudCaller(ctx))
		if catalog.Err != nil {
			return nil, catalog.Err
		}
		descriptions, ok := catalog.Data.([]op.Description)
		if !ok {
			return nil, errs.New(errs.Internal, "mcp_catalog_invalid", "工具目录无法读取")
		}
		var selected []skillManifest
		if bound {
			for _, s := range env.Skills(cloudCaller(ctx), descriptions) {
				selected = append(selected, agentSkillManifest(s))
			}
		} else if authz.Identity(ctx).AgentThread == "" {
			selected = skills
		}
		if err := registerSkills(server, selected); err != nil {
			return nil, err
		}
		seenExternal := map[string]string{}
		for _, description := range descriptions {
			if bound && !env.Basic(description.Name) {
				continue
			}
			if description.Visibility != op.VisAlways || description.Idempotency == op.IdemKeyed && (!bound || description.Mode != op.ModeWork) {
				continue
			}
			description := description
			name := description.ExternalName
			if bound {
				name = env.ExternalName(description.Name)
			}
			if name == "" {
				name = op.ExternalToolName(description.Name)
			}
			if previous, exists := seenExternal[name]; exists && previous != description.Name {
				return nil, errs.New(errs.Conflict, "mcp_external_name_collision", "两个操作映射到了同一个外部工具名").With("name", name)
			}
			seenExternal[name] = description.Name
			schema := externalToolSchema(description)
			if description.Idempotency == op.IdemKeyed {
				schema = op.KeyedToolSchema(schema)
			}
			server.AddTool(&mcp.Tool{Meta: toolMeta, Name: name, Description: description.Summary, InputSchema: schema, Annotations: mcpAnnotations(description)}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				args, err := adaptExternalArguments(description.Name, request.Params.Arguments)
				if err != nil {
					return mcpOperationResult(op.Result{Err: err}), nil
				}
				req := op.Request{Name: description.Name, Args: args}
				if description.Idempotency == op.IdemKeyed {
					var fields map[string]json.RawMessage
					if json.Unmarshal(args, &fields) != nil || json.Unmarshal(fields["idempotency_key"], &req.IdempotencyKey) != nil || strings.TrimSpace(req.IdempotencyKey) == "" || len(req.IdempotencyKey) > 128 {
						return mcpOperationResult(op.Result{Err: errs.New(errs.InvalidInput, "idempotency_key_required", "批次需要 1 至 128 字节的幂等键")}), nil
					}
					delete(fields, "idempotency_key")
					req.Args, _ = json.Marshal(fields)
				}
				return mcpOperationResult(dispatcher.CallFromMCP(ctx, req)), nil
			})
			// Keep the dotted alias during the MVP migration so existing MCP clients can
			// finish a session while all new model-facing names use underscores.
			if !bound && !viaOAuth && name != description.Name {
				legacy := description
				server.AddTool(&mcp.Tool{Name: legacy.Name, Description: legacy.Summary, InputSchema: legacy.InputSchema, Annotations: mcpAnnotations(legacy)}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return mcpOperationResult(dispatcher.CallFromMCP(ctx, op.Request{Name: legacy.Name, Args: request.Params.Arguments})), nil
				})
			}
		}
		if bound {
			return server, nil
		}
		invokeName := "op.invoke"
		if viaOAuth {
			invokeName = "op_invoke"
		}
		server.AddTool(&mcp.Tool{Meta: toolMeta, Name: invokeName, Description: "按当前权限调用tools.search发现的实际操作；幂等键放在idempotency_key，目标操作风险与资源权限逐次检查", InputSchema: invokeSchema, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPointer(true), OpenWorldHint: boolPointer(true)}}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var input op.Request
			decoder := json.NewDecoder(bytes.NewReader(request.Params.Arguments))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&input); err != nil {
				return mcpOperationResult(op.Result{Err: errs.New(errs.InvalidInput, "invalid_arguments", "op.invoke参数必须采用现有op.Request格式")}), nil
			}
			// 直接进入实际目标的公共流水线，不造read包装Def或内部parent上下文。
			if internal, ok := seenExternal[input.Name]; ok {
				input.Name = internal
			}
			return mcpOperationResult(dispatcher.CallFromMCP(ctx, input)), nil
		})
		return server, nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if (r.Host != authority && (public == nil || r.Host != public.Host)) || r.URL.Path != "/mcp" || r.URL.RawQuery != "" {
			http.Error(w, "mcp_endpoint_rejected", http.StatusForbidden)
			return
		}
		if origins := r.Header.Values("Origin"); len(origins) > 0 {
			if len(origins) != 1 {
				http.Error(w, "mcp_origin_rejected", http.StatusForbidden)
				return
			}
			origin, err := url.Parse(origins[0])
			local := origin != nil && origin.Scheme == "http" && origin.Host == authority
			remote := origin != nil && public != nil && origin.Scheme == public.Scheme && origin.Host == public.Host
			if err != nil || !local && !remote || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
				http.Error(w, "mcp_origin_rejected", http.StatusForbidden)
				return
			}
		}
		authorization := r.Header.Values("Authorization")
		if len(authorization) != 1 {
			mcpAuthenticationFailure(w, chat)
			return
		}
		fields := strings.Fields(authorization[0])
		if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
			mcpAuthenticationFailure(w, chat)
			return
		}
		principal, err := tokens.Authenticate(r.Context(), fields[1])
		mcpClient := principal.Client
		viaOAuth := false
		if err != nil && chat != nil {
			info, oauthErr := chat.server.ValidateMCPAccessToken(r.Context(), fields[1], chat.resource)
			if oauthErr == nil {
				principal, err = tokens.DelegatedClientIdentity(r.Context(), info.Subject, info.DelegatingClient)
				viaOAuth = err == nil
				mcpClient = "oauth:" + info.ClientID
			}
		}
		if err != nil {
			mcpAuthenticationFailure(w, chat)
			return
		}
		ctx := authz.WithPrincipal(r.Context(), principal)
		ctx = context.WithValue(ctx, developmentOrigin{}, developmentCaller{mcp: mcpClient})
		server, err := buildServer(ctx, viaOAuth)
		if err != nil {
			writeResult(w, op.Result{Err: errs.Normalize(err)})
			return
		}
		sdk := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, PropagateRequestCancellation: true, MaxRequestBodyBytes: 2 << 20})
		// 入口已精确核对公开 Host 与 Origin。交给回环 SDK 时使用实际监听地址，OAuth 发现仍使用公开 URL。
		r = r.WithContext(ctx)
		if public != nil && r.Host == public.Host {
			r.Host = authority
		}
		sdk.ServeHTTP(w, r)
	}), nil
}
func externalToolSchema(description op.Description) map[string]any {
	if description.Name != "fs.read" {
		return description.InputSchema
	}
	return map[string]any{"type": "object", "properties": map[string]any{
		"file_path": map[string]any{"type": "string", "description": "要读取的文件路径"},
		"encoding":  map[string]any{"type": "string", "enum": []string{"utf-8", "UTF-8"}, "default": "utf-8"},
		"offset":    map[string]any{"type": "integer", "minimum": 0, "description": "从 0 开始的行偏移"},
		"limit":     map[string]any{"type": "integer", "minimum": 1, "description": "最多返回的行数"},
	}, "required": []string{"file_path"}, "additionalProperties": false}
}

func adaptExternalArguments(name string, raw json.RawMessage) (json.RawMessage, *errs.Error) {
	if name != "fs.read" {
		return raw, nil
	}
	var input struct {
		FilePath string `json:"file_path"`
		Encoding string `json:"encoding,omitempty"`
		Offset   *int64 `json:"offset,omitempty"`
		Limit    *int64 `json:"limit,omitempty"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return nil, errs.New(errs.InvalidInput, "invalid_arguments", "fs_read 参数必须使用 file_path、encoding、offset、limit")
	}
	if input.FilePath == "" {
		return nil, errs.New(errs.InvalidInput, "file_path_required", "fs_read 必须提供 file_path")
	}
	args := map[string]any{"path": input.FilePath}
	if input.Encoding != "" {
		args["encoding"] = input.Encoding
	}
	if input.Offset != nil {
		args["line_offset"] = *input.Offset
	}
	if input.Limit != nil {
		args["line_limit"] = *input.Limit
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return nil, errs.New(errs.Internal, "arguments_encode_failed", "fs_read 参数编码失败")
	}
	return encoded, nil
}

func mcpAuthenticationFailure(w http.ResponseWriter, chat *chatOAuth) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="unimi"`)
	if chat != nil {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+chat.issuer+`/.well-known/oauth-protected-resource/mcp", scope="mcp"`)
	}
	http.Error(w, "api_key_required_or_revoked", http.StatusUnauthorized)
}
func boolPointer(value bool) *bool { return &value }
func mcpAnnotations(description op.Description) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: description.Risk == op.RiskRead, DestructiveHint: boolPointer(description.Risk != op.RiskRead), IdempotentHint: description.Idempotency == op.IdemNatural || description.Idempotency == op.IdemKeyed, OpenWorldHint: boolPointer(description.Risk == op.RiskExec || description.Risk == op.RiskExternal)}
}
func mcpOperationResult(result op.Result) *mcp.CallToolResult {
	var images []mcp.Content
	failed := false
	if response, ok := result.Data.(desktopReply); ok {
		for _, img := range response.Images {
			images = append(images, &mcp.ImageContent{MIMEType: img.MIMEType, Data: img.Data})
		}
		failed = response.Failed
	}
	data, err := json.Marshal(result)
	if err != nil {
		result = op.Result{Op: result.Op, Err: errs.New(errs.UnknownOutcome, "mcp_result_encoding", "操作已返回但结果无法编码，请查询原操作状态")}
		result.Err.SideEffect = errs.SideEffectPossible
		data, _ = json.Marshal(result)
	}
	text := data
	if response, ok := result.Data.(desktopReply); ok && len(response.Base64) > 0 {
		for _, image := range response.Base64 {
			response.ImageInfo = append(response.ImageInfo, image.Info)
		}
		response.Base64 = nil
		result.Data = response
		text, _ = json.Marshal(result)
	}
	return &mcp.CallToolResult{Content: append([]mcp.Content{&mcp.TextContent{Text: string(text)}}, images...), StructuredContent: json.RawMessage(data), IsError: failed || result.Err != nil}
}

// mcpInvokeSchema只描述既有op.Request字段，RawMessage args保持业务对象，不新增response_format或身份字段。
func mcpInvokeSchema() (map[string]any, error) {
	properties := make(map[string]any)
	required := []string{}
	typ := reflect.TypeFor[op.Request]()
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		parts := strings.Split(field.Tag.Get("json"), ",")
		name := parts[0]
		if name == "" || name == "-" {
			continue
		}
		var schema map[string]any
		switch field.Type {
		case reflect.TypeFor[string]():
			schema = map[string]any{"type": "string"}
		case reflect.TypeFor[json.RawMessage]():
			schema = map[string]any{"type": "object", "description": "实际目标操作的业务参数，遵循tools.search返回的input_schema"}
		case reflect.TypeFor[*int64]():
			schema = map[string]any{"type": []string{"integer", "null"}}
		case reflect.TypeFor[time.Time]():
			schema = map[string]any{"type": "string", "format": "date-time"}
		default:
			return nil, errs.New(errs.Internal, "mcp_request_schema_invalid", "既有操作请求包含尚未支持的输入字段类型")
		}
		optional := false
		for _, option := range parts[1:] {
			optional = optional || option == "omitempty" || option == "omitzero"
		}
		if !optional {
			required = append(required, name)
		}
		properties[name] = schema
	}
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}, nil
}
