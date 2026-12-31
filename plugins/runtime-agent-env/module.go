// Package agentenv 组装线程固定的 Pi 配置与临时能力。
package agentenv

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/roles/agentenv"
	"github.com/wqfc09/unimi/core/contract/roles/model"
	"github.com/wqfc09/unimi/core/contract/roles/runtime"
	"github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

const (
	defaultDriver  = "pi"
	defaultRoute   = "group/cheap"
	protoChat      = "openai.chat"
	protoResponses = "openai.responses"
	modelKeyEnv    = "UNIMI_MODEL_API_KEY"
	modelProvider  = "magpie"
	modelReasoning = "high"
)

// DefaultRoute is the fixed fixture route used when the caller does not
// provide a route. Keeping it here prevents the Core assembly layer from
// embedding driver-specific model identifiers.
func DefaultRoute() string { return defaultRoute }

// MCPRequest 把本次运行身份与精确 Workspace 集合交给可信宿主签发器。
type MCPRequest struct {
	Run        string
	Identity   string
	Node       string
	Workspaces []string
}

// MCPGrant 只返回本线程 Unimi HTTP MCP 的地址与授权头。
type MCPGrant struct {
	URL                 string
	AuthorizationHeader string
}

// MCPIssuer 与撤销器由可信宿主注入；插件本身不创建全机范围的默认入口。
type MCPIssuer func(context.Context, MCPRequest) (MCPGrant, error)
type MCPRevoker func(context.Context, string) error

// Config 是宿主可信装配参数，不含模型或 MCP 的临时凭据。
type Config struct {
	EnvVersion   string
	DefaultRoute string
	Protocol     string
	RunRoot      string
	SessionRoot  string
	IssueMCP     MCPIssuer
	RevokeMCP    MCPRevoker
}

type leaseRecord struct {
	Run             string    `json:"run"`
	Identity        string    `json:"identity"`
	RequestHash     string    `json:"request_hash"`
	ModelRoute      string    `json:"model_route"`
	EndpointExpires time.Time `json:"endpoint_expires"`
	ModelActive     bool      `json:"model_active"`
	MCPActive       bool      `json:"mcp_active"`
}

type runState struct {
	identity        string
	model           runtime.ModelRef
	requestHash     string
	spec            agentenv.EnvSpec
	endpointExpires time.Time
	modelActive     bool
	mcpActive       bool
	composed        bool
}

// Module 仅在内存保存活动运行及临时令牌；配置文件不含令牌。
type Module struct {
	mu           sync.Mutex
	config       Config
	endpoints    model.Endpoints
	backend      sandbox.Backend
	runs         map[string]runState
	sandboxReady bool
	sandboxWhy   string
}

// New 要求环境版本、默认路由、私有运行目录和真实 MCP 签发/撤销回调均显式配置。
func New(config Config) (*Module, error) {
	if strings.TrimSpace(config.EnvVersion) == "" || strings.TrimSpace(config.EnvVersion) != config.EnvVersion {
		return nil, errs.New(errs.InvalidInput, "env_version_required", "必须显式锁定 Agent 环境包版本")
	}
	if strings.TrimSpace(config.DefaultRoute) == "" || strings.ContainsAny(config.DefaultRoute, "\r\n") {
		return nil, errs.New(errs.InvalidInput, "default_route_required", "必须显式配置默认模型路由")
	}
	if config.Protocol != protoChat && config.Protocol != protoResponses {
		return nil, errs.New(errs.InvalidInput, "protocol_unsupported", "Pi 环境协议必须显式选择 openai.chat 或 openai.responses")
	}
	if !filepath.IsAbs(config.RunRoot) || filepath.Clean(config.RunRoot) != config.RunRoot {
		return nil, errs.New(errs.InvalidInput, "run_root_invalid", "运行配置目录必须使用规范绝对路径")
	}
	if !filepath.IsAbs(config.SessionRoot) || filepath.Clean(config.SessionRoot) != config.SessionRoot {
		return nil, errs.New(errs.InvalidInput, "session_root_invalid", "私有 Home 根目录必须使用规范绝对路径")
	}
	resolvedRunRoot, err := resolveConfigRoot(config.RunRoot)
	if err != nil {
		return nil, errs.Wrap(err, errs.InvalidInput, "run_root_invalid", "运行配置目录的现有父路径无效")
	}
	resolvedSessionRoot, err := resolveConfigRoot(config.SessionRoot)
	if err != nil {
		return nil, errs.Wrap(err, errs.InvalidInput, "session_root_invalid", "私有 Home 根目录的现有父路径无效")
	}
	config.RunRoot, config.SessionRoot = resolvedRunRoot, resolvedSessionRoot
	if pathContains(config.RunRoot, config.SessionRoot) || pathContains(config.SessionRoot, config.RunRoot) {
		return nil, errs.New(errs.InvalidInput, "storage_roots_overlap", "运行配置目录与私有 Home 目录不能重叠")
	}
	if config.IssueMCP == nil || config.RevokeMCP == nil {
		return nil, errs.New(errs.InvalidInput, "mcp_lifecycle_required", "必须同时配置可信 Unimi MCP 签发与撤销回调")
	}
	return &Module{config: config, runs: map[string]runState{}, sandboxWhy: "not_provisioned"}, nil
}

func resolveConfigRoot(path string) (string, error) {
	current := path
	var suffix []string
	for {
		if _, err := os.Lstat(current); err == nil {
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(resolved)
			if err != nil {
				return "", err
			}
			if !info.IsDir() {
				return "", errors.New("existing path component is not a directory")
			}
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", errors.New("no existing parent directory")
		}
		suffix = append(suffix, filepath.Base(current))
		current = parent
	}
}

func pathContains(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && (relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator))))
}

func (*Module) Manifest() manifest.Manifest {
	return manifest.Manifest{
		ID:       "agent-env",
		Version:  "0.1.0",
		Contract: manifest.ContractMajor,
		Kind:     manifest.Builtin,
		Category: manifest.CategoryRuntime,
		Tier:     manifest.TierL2,
		Requires: map[string]string{model.Role: model.Version, sandbox.Role: sandbox.Version},
		Provides: map[string]manifest.Provision{agentenv.Role: {Version: agentenv.Version}},
	}
}

func (m *Module) Provision(ctx context.Context, h host.Host) error {
	modelRole, err := h.Role(model.Role)
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "model_endpoint_unavailable", "Agent 环境需要已就绪的模型端点")
	}
	endpoints, ok := modelRole.(model.Endpoints)
	if !ok {
		return errs.New(errs.Precondition, "model_endpoint_invalid", "模型端点提供者没有实现约定角色")
	}
	sandboxRole, err := h.Role(sandbox.Role)
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "sandbox_backend_unavailable", "Agent 环境需要已就绪的沙箱后端")
	}
	backend, ok := sandboxRole.(sandbox.Backend)
	if !ok {
		return errs.New(errs.Precondition, "sandbox_backend_invalid", "沙箱提供者没有实现约定角色")
	}
	m.mu.Lock()
	m.endpoints, m.backend = endpoints, backend
	m.mu.Unlock()
	if err := m.recoverLeases(ctx); err != nil {
		return errs.Wrap(err, errs.Unavailable, "agent_lease_recovery_failed", "Core 重启后无法确认旧 Agent 租约已撤销")
	}
	status, probeErr := backend.Probe(ctx)
	m.setSandboxStatus(status, probeErr)
	if err := ctx.Err(); err != nil {
		return err
	}
	return h.ProvideRole(agentenv.Role, m)
}

func (m *Module) Capabilities() []host.Capability {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.endpoints == nil || m.backend == nil || m.config.IssueMCP == nil || m.config.RevokeMCP == nil || m.config.EnvVersion == "" || m.config.RunRoot == "" || m.config.SessionRoot == "" {
		return []host.Capability{{Name: "agent.env", Ready: false, Reason: "agent_env_incomplete"}}
	}
	if !m.sandboxReady {
		reason := m.sandboxWhy
		if reason == "" {
			reason = "sandbox_unavailable"
		}
		return []host.Capability{{Name: "agent.env", Ready: false, Reason: reason}}
	}
	return []host.Capability{{Name: "agent.env", Ready: true}}
}

// RuntimeSpec 把已签发的运行清单交给可信装配层；Core 无需解析 Pi 配置。
// 返回值含临时令牌，只能通过私有运行时通道传递，不能持久化。
func (m *Module) RuntimeSpec(ctx context.Context, run, workdir, mode string) (runtime.ThreadSpec, error) {
	if err := ctx.Err(); err != nil {
		return runtime.ThreadSpec{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	state, ok := m.runs[run]
	if !ok || !state.composed || !state.modelActive || !state.mcpActive || !time.Now().Before(state.endpointExpires) {
		return runtime.ThreadSpec{}, errs.New(errs.Unavailable, "run_environment_unavailable", "线程没有有效的已组装运行清单")
	}
	spec := cloneSpec(state.spec)
	return runtime.ThreadSpec{Identity: state.identity, Workdir: workdir, Model: state.model,
		Policy: runtime.RuntimePolicy{Mode: mode, Sandbox: m.backend.Kind()}, MCP: spec.MCP, Skills: spec.Skills, Env: spec.Env}, nil
}

func (m *Module) Compose(ctx context.Context, req agentenv.ComposeRequest) (agentenv.EnvSpec, error) {
	request, err := m.normalizeRequest(req)
	if err != nil {
		return agentenv.EnvSpec{}, err
	}
	requestHash, err := hashJSON(struct {
		Request    agentenv.ComposeRequest `json:"request"`
		EnvVersion string                  `json:"env_version"`
		RunRoot    string                  `json:"run_root"`
	}{Request: request, EnvVersion: m.config.EnvVersion, RunRoot: m.config.RunRoot})
	if err != nil {
		return agentenv.EnvSpec{}, errs.Wrap(err, errs.Internal, "agent_env_hash_failed", "无法生成运行配置指纹")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return agentenv.EnvSpec{}, err
	}
	if m.endpoints == nil || m.backend == nil {
		return agentenv.EnvSpec{}, errs.New(errs.Unavailable, "agent_env_unavailable", "Agent 环境依赖尚未装配")
	}
	if existing, ok := m.runs[request.Run]; ok {
		if existing.requestHash != requestHash {
			return agentenv.EnvSpec{}, errs.New(errs.Conflict, "run_environment_conflict", "同一运行已绑定不同的身份、路由或 Workspace")
		}
		if !existing.composed {
			if err := m.releaseLocked(ctx, request.Run); err != nil {
				return agentenv.EnvSpec{}, err
			}
		} else if time.Now().Before(existing.endpointExpires) {
			return cloneSpec(existing.spec), nil
		} else {
			return agentenv.EnvSpec{}, errs.New(errs.Precondition, "run_endpoint_expired", "当前运行模型端点已过期，需要结束后重新启动线程")
		}
	}

	status, err := m.backend.Probe(ctx)
	m.setSandboxStatus(status, err)
	if err != nil || !status.Ready {
		return agentenv.EnvSpec{}, errs.New(errs.Unavailable, "sandbox_unavailable", "沙箱后端尚未通过无副作用可用性探测")
	}
	sessionDir, err := m.sessionDirectory(request)
	if err != nil {
		return agentenv.EnvSpec{}, err
	}
	root, configDir, err := m.createRunDirectories(request.Run)
	if err != nil {
		return agentenv.EnvSpec{}, err
	}
	state := runState{requestHash: requestHash, identity: request.Identity}
	endpoint, err := m.endpoints.Issue(ctx, request.Run, request.Route, m.config.Protocol)
	if err != nil {
		state.modelActive = mayHaveSideEffect(err) || endpoint.Token != "" || endpoint.BaseURL != ""
		return agentenv.EnvSpec{}, m.rollbackCompose(ctx, request.Run, root, state, err)
	}
	state.modelActive = true
	if err := validateEndpoint(endpoint, m.config.Protocol); err != nil {
		return agentenv.EnvSpec{}, m.rollbackCompose(ctx, request.Run, root, state, err)
	}
	grant, err := m.config.IssueMCP(ctx, MCPRequest{Run: request.Run, Identity: request.Identity, Node: request.Node, Workspaces: slices.Clone(request.Workspaces)})
	if err != nil {
		state.mcpActive = mayHaveSideEffect(err) || grant.URL != "" || grant.AuthorizationHeader != ""
		return agentenv.EnvSpec{}, m.rollbackCompose(ctx, request.Run, root, state, err)
	}
	state.mcpActive = true
	server, err := validateMCPGrant(grant)
	if err != nil {
		return agentenv.EnvSpec{}, m.rollbackCompose(ctx, request.Run, root, state, err)
	}
	modelFile, err := piModelsFile(endpoint, request.Route)
	if err != nil {
		return agentenv.EnvSpec{}, m.rollbackCompose(ctx, request.Run, root, state, err)
	}
	if err := writePiModelFile(configDir, modelFile); err != nil {
		return agentenv.EnvSpec{}, m.rollbackCompose(ctx, request.Run, root, state, errs.Wrap(err, errs.Unavailable, "agent_config_write_failed", "无法准备本线程只读 Pi 配置"))
	}
	skillDir, skills, err := installSkills(root)
	if err != nil {
		return agentenv.EnvSpec{}, m.rollbackCompose(ctx, request.Run, root, state, errs.Wrap(err, errs.Unavailable, "agent_skills_write_failed", "无法准备线程技能目录"))
	}
	spec := agentenv.EnvSpec{
		EnvVersion: m.config.EnvVersion,
		Home:       filepath.Join(sessionDir, "home"),
		Paths: []agentenv.PathSpec{
			{Path: configDir, Mode: agentenv.PathReadWrite},
			{Path: skillDir, Mode: agentenv.PathReadOnly},
			{Path: sessionDir, Mode: agentenv.PathReadWrite},
			{Path: filepath.Join(sessionDir, "home"), Mode: agentenv.PathReadWrite},
		},
		Driver: agentenv.DriverConfig{
			Files: map[string]string{"models.json": string(modelFile)},
			Env: map[string]string{
				"PI_CODING_AGENT_DIR":         configDir,
				"PI_CODING_AGENT_SESSION_DIR": sessionDir,
				"PI_SKIP_VERSION_CHECK":       "1",
				"PI_TELEMETRY":                "0",
				"UNIMI_MODEL_PROVIDER":        modelProvider,
				"UNIMI_MODEL_ID":              request.Route,
				"UNIMI_MODEL_ROUTE":           request.Route,
				"UNIMI_MODEL_PROTO":           endpoint.Proto,
				"UNIMI_MODEL_API":             modelAPI(endpoint.Proto),
				"UNIMI_MODEL_REASONING":       modelReasoning,
				"UNIMI_MODEL_BASE_URL":        endpoint.BaseURL,
				modelKeyEnv:                   endpoint.Token,
			},
		},
		MCP:    []runtime.MCPServer{server},
		Skills: skills,
		Hooks:  []string{},
		Env:    map[string]string{},
	}
	spec.Hash, err = hashJSON(hashMaterial{
		Request: request, EnvVersion: spec.EnvVersion, Model: publicEndpoint{Route: request.Route, BaseURL: endpoint.BaseURL, Proto: endpoint.Proto},
		MCP: publicMCP{Name: server.Name, URL: server.URL}, DriverFiles: spec.Driver.Files,
		DriverEnv: map[string]string{
			"PI_CODING_AGENT_DIR": configDir, "PI_CODING_AGENT_SESSION_DIR": sessionDir,
			"UNIMI_MODEL_PROVIDER": modelProvider, "UNIMI_MODEL_ID": request.Route,
			"UNIMI_MODEL_ROUTE": request.Route, "UNIMI_MODEL_PROTO": endpoint.Proto,
			"UNIMI_MODEL_API": modelAPI(endpoint.Proto), "UNIMI_MODEL_REASONING": modelReasoning, "UNIMI_MODEL_BASE_URL": endpoint.BaseURL,
		},
	})
	if err != nil {
		return agentenv.EnvSpec{}, m.rollbackCompose(ctx, request.Run, root, state, errs.Wrap(err, errs.Internal, "agent_env_hash_failed", "无法生成运行配置指纹"))
	}
	if err := ctx.Err(); err != nil {
		return agentenv.EnvSpec{}, m.rollbackCompose(ctx, request.Run, root, state, err)
	}
	state.model = runtime.ModelRef{Route: request.Route, Model: modelProvider + "/" + request.Route, BaseURL: endpoint.BaseURL, Proto: endpoint.Proto, Token: endpoint.Token}
	state.spec = cloneSpec(spec)
	state.endpointExpires = endpoint.ExpiresAt
	state.composed = true
	if err := m.persistLease(request, state); err != nil {
		return agentenv.EnvSpec{}, m.rollbackCompose(ctx, request.Run, root, state, errs.Wrap(err, errs.Unavailable, "agent_lease_persist_failed", "无法持久化 Agent 租约状态"))
	}
	m.runs[request.Run] = state
	return cloneSpec(spec), nil
}

func (m *Module) normalizeRequest(req agentenv.ComposeRequest) (agentenv.ComposeRequest, error) {
	for _, value := range []struct {
		id   string
		kind ids.Kind
	}{{req.Run, ids.KindThread}, {req.Identity, ids.KindAgent}, {req.Node, ids.KindNode}} {
		kind, _, err := ids.Parse(value.id)
		if err != nil || kind != value.kind {
			return agentenv.ComposeRequest{}, errs.New(errs.InvalidInput, "compose_identity_invalid", "运行、身份或节点标识无效")
		}
	}
	if req.Driver != defaultDriver {
		return agentenv.ComposeRequest{}, errs.New(errs.Precondition, "driver_unsupported", "当前环境只支持固定 T3 Pi 驱动")
	}
	if req.Route == "default" {
		req.Route = m.config.DefaultRoute
	}
	if strings.TrimSpace(req.Route) == "" || strings.ContainsAny(req.Route, "\r\n") || strings.Contains(req.Route, " ") {
		return agentenv.ComposeRequest{}, errs.New(errs.InvalidInput, "route_invalid", "模型路由必须是非空的单行标识")
	}
	if len(req.Workspaces) == 0 {
		return agentenv.ComposeRequest{}, errs.New(errs.InvalidInput, "workspace_required", "运行环境必须绑定至少一个明确 Workspace")
	}
	req.Workspaces = slices.Clone(req.Workspaces)
	for _, workspace := range req.Workspaces {
		kind, _, err := ids.Parse(workspace)
		if err != nil || kind != ids.KindWorkspace {
			return agentenv.ComposeRequest{}, errs.New(errs.InvalidInput, "workspace_invalid", "运行环境包含无效 Workspace 标识")
		}
	}
	sort.Strings(req.Workspaces)
	for i := 1; i < len(req.Workspaces); i++ {
		if req.Workspaces[i] == req.Workspaces[i-1] {
			return agentenv.ComposeRequest{}, errs.New(errs.InvalidInput, "workspace_duplicate", "运行环境不能重复声明 Workspace")
		}
	}
	return req, nil
}

func (m *Module) setSandboxStatus(status sandbox.Status, err error) {
	m.sandboxReady = err == nil && status.Ready
	switch {
	case err != nil:
		m.sandboxWhy = "sandbox_probe_failed"
	case !status.Ready && status.Reason != "":
		m.sandboxWhy = status.Reason
	case !status.Ready:
		m.sandboxWhy = "sandbox_unavailable"
	default:
		m.sandboxWhy = ""
	}
}

func validateEndpoint(endpoint model.Endpoint, proto string) error {
	parsed, err := url.Parse(endpoint.BaseURL)
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" {
		return errs.New(errs.Unavailable, "model_endpoint_invalid", "模型提供者返回了无效的本机端点")
	}
	if endpoint.Proto != proto || endpoint.Token == "" || !endpoint.ExpiresAt.After(time.Now()) {
		return errs.New(errs.Unavailable, "model_endpoint_invalid", "模型端点缺少有效协议、临时令牌或有效期")
	}
	return nil
}

func validateMCPGrant(grant MCPGrant) (runtime.MCPServer, error) {
	parsed, err := url.Parse(grant.URL)
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" {
		return runtime.MCPServer{}, errs.New(errs.Unavailable, "mcp_grant_invalid", "可信宿主没有返回有效的 Unimi MCP 地址")
	}
	if !strings.HasPrefix(grant.AuthorizationHeader, "Bearer ") || strings.TrimSpace(strings.TrimPrefix(grant.AuthorizationHeader, "Bearer ")) == "" || strings.ContainsAny(grant.AuthorizationHeader, "\r\n") {
		return runtime.MCPServer{}, errs.New(errs.Unavailable, "mcp_grant_invalid", "可信宿主没有返回有效的本线程 MCP 临时授权")
	}
	return runtime.MCPServer{Name: "unimi", URL: grant.URL, Headers: map[string]string{"Authorization": grant.AuthorizationHeader}}, nil
}

func modelAPI(proto string) string {
	switch proto {
	case protoChat:
		return "openai-completions"
	case protoResponses:
		return "openai-responses"
	default:
		return ""
	}
}

func piModelsFile(endpoint model.Endpoint, route string) ([]byte, error) {
	api := modelAPI(endpoint.Proto)
	if api == "" {
		return nil, errs.New(errs.Precondition, "proto_unsupported", "Pi 环境不能配置此模型协议")
	}
	if strings.TrimSpace(route) == "" {
		return nil, errs.New(errs.InvalidInput, "route_invalid", "模型路由必须是非空标识")
	}
	configuration := struct {
		Schema    string         `json:"$schema"`
		Providers map[string]any `json:"providers"`
	}{
		Schema: "https://pi.dev/schemas/models.schema.json",
		Providers: map[string]any{modelProvider: map[string]any{
			"name": "Magpie", "baseUrl": endpoint.BaseURL, "api": api, "apiKey": "$" + modelKeyEnv, "authHeader": true,
			"compat": map[string]any{"supportsReasoningEffort": true, "thinkingFormat": "openai"},
			"models": []any{map[string]any{
				"id": route, "name": route, "reasoning": true, "contextWindow": 32768, "maxTokens": 1024,
				"thinkingLevelMap": map[string]string{"high": "high"},
			}},
		}},
	}
	data, err := json.MarshalIndent(configuration, "", "  ")
	if err != nil {
		return nil, errs.Wrap(err, errs.Internal, "agent_config_encode_failed", "无法生成 Pi 模型配置")
	}
	return append(data, '\n'), nil
}

//go:embed skills/*/SKILL.md
var skillFiles embed.FS

// 独立于可写 Pi 配置，由沙箱只读挂载，随本次运行回收。
func installSkills(root string) (string, []string, error) {
	dir := filepath.Join(root, "skills")
	ids := []string{"unimi-run", "unimi-checkpoint"}
	for _, id := range ids {
		data, err := skillFiles.ReadFile("skills/" + id + "/SKILL.md")
		if err != nil {
			return "", nil, err
		}
		if err := os.MkdirAll(filepath.Join(dir, id), 0700); err != nil {
			return "", nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, id, "SKILL.md"), data, 0400); err != nil {
			return "", nil, err
		}
	}
	return dir, ids, nil
}

func writePiModelFile(directory string, data []byte) error {
	file, err := os.OpenFile(filepath.Join(directory, "models.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0400)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	// Pi creates/updates auth.json while loading models.json. Keep the file
	// read-only, but leave its private directory writable for that bookkeeping.
	return os.Chmod(directory, 0700)
}

func (m *Module) sessionDirectory(request agentenv.ComposeRequest) (string, error) {
	directory := filepath.Join(m.config.SessionRoot, request.Node, request.Identity, request.Run)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return "", errs.Wrap(err, errs.Unavailable, "session_directory_unavailable", "无法准备 Agent 私有会话目录")
	}
	info, err := os.Stat(directory)
	if err != nil {
		return "", errs.Wrap(err, errs.Unavailable, "session_directory_unavailable", "无法检查 Agent 私有会话目录")
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", errs.New(errs.Precondition, "session_directory_not_private", "Agent 私有会话目录必须仅当前用户可访问")
	}
	home := filepath.Join(directory, "home")
	if err := os.MkdirAll(home, 0700); err != nil {
		return "", errs.Wrap(err, errs.Unavailable, "session_directory_unavailable", "无法准备 Agent 私有 Home")
	}
	return directory, nil
}

func (m *Module) createRunDirectories(run string) (string, string, error) {
	if err := os.MkdirAll(m.config.RunRoot, 0700); err != nil {
		return "", "", errs.Wrap(err, errs.Unavailable, "run_root_unavailable", "无法准备私有运行环境目录")
	}
	info, err := os.Stat(m.config.RunRoot)
	if err != nil {
		return "", "", errs.Wrap(err, errs.Unavailable, "run_root_unavailable", "无法检查私有运行环境目录")
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", "", errs.New(errs.Precondition, "run_root_not_private", "运行环境目录必须是仅当前用户可访问的目录")
	}
	root := filepath.Join(m.config.RunRoot, run)
	if err := os.Mkdir(root, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", "", errs.New(errs.Conflict, "run_environment_exists", "该运行已有未回收的环境目录")
		}
		return "", "", errs.Wrap(err, errs.Unavailable, "run_environment_create_failed", "无法创建本线程环境目录")
	}
	configDir := filepath.Join(root, "pi")
	if err := os.Mkdir(configDir, 0700); err != nil {
		return "", "", errors.Join(err, os.RemoveAll(root))
	}
	return root, configDir, nil
}

// persistLease writes only non-secret lease metadata. Tokens remain in memory and
// are never recovered from disk. The record lets a new Core process revoke
// resources issued before a crash instead of silently reusing stale credentials.
func (m *Module) persistLease(request agentenv.ComposeRequest, state runState) error {
	record := leaseRecord{Run: request.Run, Identity: request.Identity, RequestHash: state.requestHash, ModelRoute: request.Route, EndpointExpires: state.endpointExpires, ModelActive: state.modelActive, MCPActive: state.mcpActive}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	path := filepath.Join(m.config.RunRoot, request.Run, "lease.json")
	return os.WriteFile(path, append(data, '\n'), 0600)
}

// recoverLeases is deliberately conservative: after a Core restart an in-memory
// token cannot be reconstructed, so every discovered lease is revoked before
// the module advertises readiness. Failed revocation keeps its directory for a
// later retry and prevents startup from claiming the environment is clean.
func (m *Module) recoverLeases(ctx context.Context) error {
	entries, err := os.ReadDir(m.config.RunRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		run := entry.Name()
		kind, _, parseErr := ids.Parse(run)
		if parseErr != nil || kind != ids.KindThread {
			continue
		}
		record := leaseRecord{Run: run, ModelActive: true, MCPActive: true}
		var runFailures []error
		data, readErr := os.ReadFile(filepath.Join(m.config.RunRoot, run, "lease.json"))
		if readErr == nil {
			if err := json.Unmarshal(data, &record); err != nil {
				runFailures = append(runFailures, err)
			}
		} else if !errors.Is(readErr, os.ErrNotExist) {
			runFailures = append(runFailures, readErr)
		}
		if record.Run != "" && record.Run != run {
			runFailures = append(runFailures, errors.New("lease record run mismatch"))
		}
		if len(runFailures) == 0 && record.ModelActive {
			if err := m.endpoints.Revoke(ctx, run); err != nil {
				runFailures = append(runFailures, errs.Wrap(err, errs.Unavailable, "model_revoke_unconfirmed", "无法撤销重启前的模型租约"))
			}
		}
		if len(runFailures) == 0 && record.MCPActive {
			if err := m.config.RevokeMCP(ctx, run); err != nil {
				runFailures = append(runFailures, errs.Wrap(err, errs.Unavailable, "mcp_revoke_unconfirmed", "无法撤销重启前的 MCP 租约"))
			}
		}
		if len(runFailures) == 0 {
			if err := removeRunDirectory(filepath.Join(m.config.RunRoot, run)); err != nil {
				runFailures = append(runFailures, err)
			}
		}
		failures = append(failures, runFailures...)
	}
	return errors.Join(failures...)
}

func (m *Module) rollbackCompose(ctx context.Context, run, root string, state runState, cause error) error {
	cleanupErr := m.cleanupResources(ctx, run, &state)
	if cleanupErr == nil && root != "" {
		cleanupErr = removeRunDirectory(root)
	}
	if cleanupErr != nil {
		state.composed = false
		m.runs[run] = state
		return outcomeUnconfirmed(errors.Join(cause, cleanupErr), "Agent 环境组装失败且临时能力回收状态无法确认")
	}
	return cause
}

func (m *Module) Release(ctx context.Context, run string) error {
	kind, _, err := ids.Parse(run)
	if err != nil || kind != ids.KindThread {
		return errs.New(errs.InvalidInput, "run_id_invalid", "回收需要有效的线程运行 ID")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.endpoints == nil {
		return errs.New(errs.Unavailable, "agent_env_unavailable", "模型端点提供者尚未装配，无法确认令牌已作废")
	}
	return m.releaseLocked(ctx, run)
}

func (m *Module) releaseLocked(ctx context.Context, run string) error {
	state, tracked := m.runs[run]
	if !tracked {
		state.modelActive, state.mcpActive = true, true
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var failures []error
	if state.modelActive {
		if err := m.endpoints.Revoke(ctx, run); err != nil {
			failures = append(failures, errs.Wrap(err, errs.Unavailable, "model_revoke_unconfirmed", "无法确认模型端点令牌已作废"))
		} else {
			state.modelActive = false
		}
	}
	if state.mcpActive {
		if err := m.config.RevokeMCP(ctx, run); err != nil {
			failures = append(failures, errs.Wrap(err, errs.Unavailable, "mcp_revoke_unconfirmed", "无法确认本线程 MCP 授权已作废"))
		} else {
			state.mcpActive = false
		}
	}
	if err := errors.Join(failures...); err != nil {
		state.composed = false
		m.runs[run] = state
		return releaseUnconfirmed(err)
	}
	if err := removeRunDirectory(filepath.Join(m.config.RunRoot, run)); err != nil {
		state.composed = false
		m.runs[run] = state
		return errs.Wrap(err, errs.Unavailable, "agent_config_cleanup_failed", "无法回收本线程配置目录")
	}
	delete(m.runs, run)
	return nil
}

func removeRunDirectory(root string) error {
	configDir := filepath.Join(root, "pi")
	if info, err := os.Lstat(configDir); err == nil && info.IsDir() {
		if err := os.Chmod(configDir, 0700); err != nil {
			return err
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.RemoveAll(root)
}

func (m *Module) cleanupResources(ctx context.Context, run string, state *runState) error {
	var failures []error
	if state.modelActive && m.endpoints != nil {
		if err := m.endpoints.Revoke(ctx, run); err != nil {
			failures = append(failures, errs.Wrap(err, errs.Unavailable, "model_revoke_unconfirmed", "无法确认模型端点令牌已作废"))
		} else {
			state.modelActive = false
		}
	}
	if state.mcpActive {
		if err := m.config.RevokeMCP(ctx, run); err != nil {
			failures = append(failures, errs.Wrap(err, errs.Unavailable, "mcp_revoke_unconfirmed", "无法确认本线程 MCP 授权已作废"))
		} else {
			state.mcpActive = false
		}
	}
	return errors.Join(failures...)
}

func (m *Module) Close(ctx context.Context) error {
	return nil
}

func mayHaveSideEffect(err error) bool {
	if err == nil {
		return false
	}
	var typed *errs.Error
	if errors.As(err, &typed) {
		return typed.SideEffect == errs.SideEffectPossible || typed.SideEffect == errs.SideEffectDone || typed.Code == errs.UnknownOutcome
	}
	return true
}

func releaseUnconfirmed(err error) error {
	return outcomeUnconfirmed(err, "无法确认 Agent 环境的全部临时能力已经撤销")
}

func outcomeUnconfirmed(cause error, message string) *errs.Error {
	e := errs.Wrap(cause, errs.UnknownOutcome, "agent_env_cleanup_unconfirmed", message)
	e.SideEffect = errs.SideEffectPossible
	return e
}

type publicEndpoint struct {
	Route   string `json:"route"`
	BaseURL string `json:"base_url"`
	Proto   string `json:"proto"`
}

type publicMCP struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type hashMaterial struct {
	Request     agentenv.ComposeRequest `json:"request"`
	EnvVersion  string                  `json:"env_version"`
	Model       publicEndpoint          `json:"model"`
	MCP         publicMCP               `json:"mcp"`
	DriverFiles map[string]string       `json:"driver_files"`
	DriverEnv   map[string]string       `json:"driver_env"`
}

func hashJSON(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func cloneSpec(spec agentenv.EnvSpec) agentenv.EnvSpec {
	spec.Driver.Files = cloneStringMap(spec.Driver.Files)
	spec.Driver.Env = cloneStringMap(spec.Driver.Env)
	spec.Paths = slices.Clone(spec.Paths)
	spec.Env = cloneStringMap(spec.Env)
	spec.Skills = slices.Clone(spec.Skills)
	spec.Hooks = slices.Clone(spec.Hooks)
	spec.MCP = slices.Clone(spec.MCP)
	for i := range spec.MCP {
		spec.MCP[i].Command = slices.Clone(spec.MCP[i].Command)
		spec.MCP[i].Env = cloneStringMap(spec.MCP[i].Env)
		spec.MCP[i].Headers = cloneStringMap(spec.MCP[i].Headers)
	}
	return spec
}

func cloneStringMap(input map[string]string) map[string]string {
	if input == nil {
		return nil
	}
	result := make(map[string]string, len(input))
	for key, value := range input {
		result[key] = value
	}
	return result
}

var _ host.Module = (*Module)(nil)
var _ agentenv.Env = (*Module)(nil)
