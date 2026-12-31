package app

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/resource/peer"
	"github.com/wqfc09/unimi/plugins/development"
	"github.com/wqfc09/unimi/plugins/model-magpie"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
	"github.com/wqfc09/unimi/plugins/storage-restic"
)

var pluginSecretRef = regexp.MustCompile(`^secret://[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)

type pluginParameters struct {
	cloud            *cloud.Config
	development      *development.Config
	desktopApps      []string
	keynodeDirectory *string
	keynodeGrants    []peer.SecretGrant
	keynodeClient    *keynodeClientConfig
	restic           *restic.Config
	magpie           *magpie.Config
	sandbox          *sandboxPluginConfig
	agentEnv         *agentEnvironmentConfig
}

type keynodeClientConfig struct {
	primaryNode string
	address     string
}

func pluginParameterError(plugin, field, reason, message string) error {
	err := errs.New(errs.InvalidInput, reason, message).With("plugin", plugin)
	if field != "" {
		err = err.With("field", "plugin."+plugin+"."+field)
	}
	return err
}

func pluginObject(plugin, path string, raw json.RawMessage, allowed ...string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, pluginParameterError(plugin, path, "plugin_parameter_invalid", "插件参数必须是JSON对象")
	}
	allowedFields := make(map[string]bool, len(allowed))
	for _, field := range allowed {
		allowedFields[field] = true
	}
	keys := make([]string, 0, len(fields))
	for field := range fields {
		keys = append(keys, field)
	}
	sort.Strings(keys)
	for _, field := range keys {
		if !allowedFields[field] {
			unknown := field
			if path != "" {
				unknown = path + "." + field
			}
			return nil, pluginParameterError(plugin, unknown, "unknown_plugin_parameter", "插件参数包含未声明字段")
		}
	}
	return fields, nil
}

func requiredPluginString(plugin, path string, fields map[string]json.RawMessage, name string) (string, error) {
	raw, ok := fields[name]
	if !ok {
		return "", pluginParameterError(plugin, joinPluginPath(path, name), "plugin_parameter_required", "缺少必需的插件参数")
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || value == "" {
		return "", pluginParameterError(plugin, joinPluginPath(path, name), "plugin_parameter_invalid", "插件参数必须是非空字符串")
	}
	return value, nil
}

func optionalPluginString(plugin, path string, fields map[string]json.RawMessage, name string) (string, error) {
	raw, ok := fields[name]
	if !ok {
		return "", nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", pluginParameterError(plugin, joinPluginPath(path, name), "plugin_parameter_invalid", "插件参数必须是字符串")
	}
	return value, nil
}

func joinPluginPath(path, field string) string {
	if path == "" {
		return field
	}
	return path + "." + field
}

func parseKeynodeParameters(raw json.RawMessage) (string, []peer.SecretGrant, error) {
	fields, err := pluginObject("keynode", "", raw, "directory", "grants")
	if err != nil {
		return "", nil, err
	}
	directory, err := requiredPluginString("keynode", "", fields, "directory")
	if err != nil {
		return "", nil, err
	}
	if !filepath.IsAbs(directory) {
		return "", nil, pluginParameterError("keynode", "directory", "plugin_parameter_invalid", "密钥库目录必须是绝对路径")
	}
	var configured []struct {
		Node      string   `json:"node"`
		Principal string   `json:"principal"`
		Refs      []string `json:"refs"`
	}
	if data, ok := fields["grants"]; ok {
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&configured) != nil || decoder.Decode(new(any)) != io.EOF || configured == nil {
			return "", nil, pluginParameterError("keynode", "grants", "plugin_parameter_invalid", "授权必须是包含node、principal、refs的数组")
		}
	}
	grants := make([]peer.SecretGrant, 0, len(configured))
	for _, item := range configured {
		grant, err := peer.NewSecretGrant(item.Node, item.Principal, item.Refs)
		if err != nil {
			return "", nil, err
		}
		grants = append(grants, grant)
	}
	return directory, grants, nil
}

func parseKeynodeClientParameters(raw json.RawMessage) (keynodeClientConfig, error) {
	const id = "keynode-client"
	fields, err := pluginObject(id, "", raw, "primary_node", "address")
	if err != nil {
		return keynodeClientConfig{}, err
	}
	primaryNode, err := requiredPluginString(id, "", fields, "primary_node")
	if err != nil {
		return keynodeClientConfig{}, err
	}
	kind, _, err := ids.Parse(primaryNode)
	if err != nil || kind != ids.KindNode {
		return keynodeClientConfig{}, pluginParameterError(id, "primary_node", "plugin_parameter_invalid", "主密钥节点必须是合法 node ID")
	}
	address, err := requiredPluginString(id, "", fields, "address")
	if err != nil {
		return keynodeClientConfig{}, err
	}
	if !strictHTTPSOrigin(address) {
		return keynodeClientConfig{}, pluginParameterError(id, "address", "plugin_parameter_invalid", "主密钥节点地址必须是无附加路径的 HTTPS origin")
	}
	return keynodeClientConfig{primaryNode: primaryNode, address: address}, nil
}

func strictHTTPSOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") || u.Opaque != "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	return u.Port() == "" || validPort(u.Port(), false)
}

func configuredKeynodeDirectory(values config.Values) (string, error) {
	raw, ok := values.Plugin["keynode"]
	if !ok {
		return "", pluginParameterError("keynode", "directory", "plugin_parameters_required", "缺少密钥库目录参数")
	}
	directory, _, err := parseKeynodeParameters(raw)
	return directory, err
}

func parsePluginParameters(rawParameters map[string]json.RawMessage) (pluginParameters, error) {
	var result pluginParameters
	ids := make([]string, 0, len(rawParameters))
	for id := range rawParameters {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		raw := rawParameters[id]
		switch id {
		case cloud.ID:
			var c cloud.Config
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&c); err != nil {
				return result, pluginParameterError(id, "", "cloud_config_invalid", "云端环境绑定配置无效")
			}
			if err := c.Validate(); err != nil {
				return result, err
			}
			result.cloud = &c
		case development.ID:
			if _, err := pluginObject(id, "", raw, "node", "workspace", "client", "paths"); err != nil {
				return result, err
			}
			var c development.Config
			if err := json.Unmarshal(raw, &c); err != nil {
				return result, pluginParameterError(id, "", "development_config_invalid", "开发插件参数无效")
			}
			if err := c.Validate(); err != nil {
				return result, err
			}
			result.development = &c
		case "computer-use":
			fields, err := pluginObject(id, "", raw, "allowed_apps")
			if err != nil {
				return result, err
			}
			if err := json.Unmarshal(fields["allowed_apps"], &result.desktopApps); err != nil || len(result.desktopApps) == 0 {
				return result, pluginParameterError(id, "allowed_apps", "desktop_allowlist_required", "请指定节点允许操作的应用标识")
			}
		case "keynode":
			directory, grants, err := parseKeynodeParameters(raw)
			if err != nil {
				return result, err
			}
			result.keynodeDirectory = &directory
			result.keynodeGrants = grants
		case "keynode-client":
			parsed, err := parseKeynodeClientParameters(raw)
			if err != nil {
				return result, err
			}
			result.keynodeClient = &parsed
		case "restic":
			parsed, err := parseResticParameters(raw)
			if err != nil {
				return result, err
			}
			result.restic = &parsed
		case "magpie":
			parsed, err := parseMagpieParameters(raw)
			if err != nil {
				return result, err
			}
			result.magpie = &parsed
		case "sandbox":
			parsed, err := parseSandboxParameters(raw)
			if err != nil {
				return result, err
			}
			result.sandbox = &parsed
		case "agent-env":
			parsed, err := parseAgentEnvironmentParameters(raw)
			if err != nil {
				return result, err
			}
			result.agentEnv = &parsed
		case "agent":
			if _, err := pluginObject(id, "", raw); err != nil {
				return result, err
			}
		default:
			return result, pluginParameterError(id, "", "plugin_parameters_unsupported", "当前入口未接入该插件的参数 schema")
		}
	}
	return result, nil
}

func parseResticParameters(raw json.RawMessage) (restic.Config, error) {
	const id = "restic"
	fields, err := pluginObject(id, "", raw, "binary", "location", "access", "repositories")
	if err != nil {
		return restic.Config{}, err
	}
	binary, err := requiredPluginString(id, "", fields, "binary")
	if err != nil {
		return restic.Config{}, err
	}
	location, err := requiredPluginString(id, "", fields, "location")
	if err != nil {
		return restic.Config{}, err
	}
	access, err := requiredPluginString(id, "", fields, "access")
	if err != nil {
		return restic.Config{}, err
	}
	if !filepath.IsAbs(binary) || (access != "direct" && access != "restore") {
		return restic.Config{}, pluginParameterError(id, "", "plugin_parameter_invalid", "restic 需要绝对二进制路径和受支持的访问类别")
	}
	repositoriesRaw, ok := fields["repositories"]
	if !ok {
		return restic.Config{}, pluginParameterError(id, "repositories", "plugin_parameter_required", "缺少必需的插件参数")
	}
	var repositoryParameters map[string]json.RawMessage
	if err := json.Unmarshal(repositoriesRaw, &repositoryParameters); err != nil || repositoryParameters == nil || len(repositoryParameters) == 0 {
		return restic.Config{}, pluginParameterError(id, "repositories", "plugin_parameter_invalid", "至少需要一个 Workspace 仓库对象")
	}
	workspaces := make([]string, 0, len(repositoryParameters))
	for workspace := range repositoryParameters {
		workspaces = append(workspaces, workspace)
	}
	sort.Strings(workspaces)
	repositories := make(map[string]restic.Repository, len(repositoryParameters))
	for _, workspace := range workspaces {
		if workspace == "" || strings.ContainsAny(workspace, ",\x00\r\n") {
			return restic.Config{}, pluginParameterError(id, "repositories", "plugin_parameter_invalid", "仓库 Workspace 标识无效")
		}
		path := "repositories." + workspace
		repository, err := pluginObject(id, path, repositoryParameters[workspace], "path", "password_ref", "access", "oauth_ref", "route")
		if err != nil {
			return restic.Config{}, err
		}
		repositoryPath, err := requiredPluginString(id, path, repository, "path")
		if err != nil {
			return restic.Config{}, err
		}
		passwordRef, err := requiredPluginString(id, path, repository, "password_ref")
		if err != nil {
			return restic.Config{}, err
		}
		repositoryAccess := ""
		if _, ok := repository["access"]; ok {
			repositoryAccess, err = requiredPluginString(id, path, repository, "access")
			if err != nil {
				return restic.Config{}, err
			}
		}
		oauthRef := ""
		if _, ok := repository["oauth_ref"]; ok {
			oauthRef, err = requiredPluginString(id, path, repository, "oauth_ref")
			if err != nil {
				return restic.Config{}, err
			}
		}
		route := ""
		if _, ok := repository["route"]; ok {
			route, err = requiredPluginString(id, path, repository, "route")
			if err != nil {
				return restic.Config{}, err
			}
		}
		if !validResticRepositoryRef(repositoryPath) || !pluginSecretRef.MatchString(passwordRef) || oauthRef != "" && !pluginSecretRef.MatchString(oauthRef) || repositoryAccess != "" && repositoryAccess != "read" && repositoryAccess != "append-only" || route != "" && route != "direct" && route != "tailscale" && route != "cf-tunnel" {
			return restic.Config{}, pluginParameterError(id, path, "plugin_parameter_invalid", "仓库路径必须是本机绝对路径或受控 restic 远端引用，密码必须使用精确 secret:// 引用")
		}
		repositories[workspace] = restic.Repository{Path: repositoryPath, PasswordRef: passwordRef, Access: repositoryAccess, OAuthRef: oauthRef, Route: route}
	}
	return restic.Config{PluginID: id, Binary: binary, Location: location, Access: access, Repositories: repositories}, nil
}

func validResticRepositoryRef(ref string) bool {
	if filepath.IsAbs(ref) {
		return true
	}
	for _, prefix := range []string{"rest:", "rclone:", "sftp:", "s3:", "gs:", "azure:"} {
		if strings.HasPrefix(ref, prefix) {
			return true
		}
	}
	return false
}

func parseMagpieParameters(raw json.RawMessage) (magpie.Config, error) {
	const id = "magpie"
	fields, err := pluginObject(id, "", raw, "upstream_url", "secret_ref", "upstream_auth", "listen_address", "routes")
	if err != nil {
		return magpie.Config{}, err
	}
	upstreamURL, err := requiredPluginString(id, "", fields, "upstream_url")
	if err != nil {
		return magpie.Config{}, err
	}
	secretRef, err := requiredPluginString(id, "", fields, "secret_ref")
	if err != nil {
		return magpie.Config{}, err
	}
	upstreamAuth, err := requiredPluginString(id, "", fields, "upstream_auth")
	if err != nil {
		return magpie.Config{}, err
	}
	listenAddress, err := optionalPluginString(id, "", fields, "listen_address")
	if err != nil {
		return magpie.Config{}, err
	}
	if !pluginSecretRef.MatchString(secretRef) {
		return magpie.Config{}, pluginParameterError(id, "secret_ref", "plugin_parameter_invalid", "模型凭据必须使用精确 secret:// 引用")
	}
	if upstreamAuth != "bearer" && upstreamAuth != "x-api-key" {
		return magpie.Config{}, pluginParameterError(id, "upstream_auth", "plugin_parameter_invalid", "上游鉴权方式必须是 bearer 或 x-api-key")
	}
	if !loopbackURL(upstreamURL) {
		return magpie.Config{}, pluginParameterError(id, "upstream_url", "plugin_parameter_invalid", "Magpie 上游必须是数字 loopback HTTP(S) origin")
	}
	if listenAddress == "" {
		listenAddress = "127.0.0.1:0"
	}
	if !loopbackAddress(listenAddress) {
		return magpie.Config{}, pluginParameterError(id, "listen_address", "plugin_parameter_invalid", "模型端点只能监听数字 loopback 地址")
	}
	routesRaw, ok := fields["routes"]
	if !ok {
		return magpie.Config{}, pluginParameterError(id, "routes", "plugin_parameter_required", "缺少必需的插件参数")
	}
	var routeParameters []json.RawMessage
	if err := json.Unmarshal(routesRaw, &routeParameters); err != nil || routeParameters == nil || len(routeParameters) == 0 {
		return magpie.Config{}, pluginParameterError(id, "routes", "plugin_parameter_invalid", "至少需要一个路由声明")
	}
	routes := make([]magpie.RouteConfig, 0, len(routeParameters))
	seenRoutes := map[string]bool{}
	for index, rawRoute := range routeParameters {
		path := "routes[" + strconv.Itoa(index) + "]"
		route, err := pluginObject(id, path, rawRoute, "id", "label", "protos")
		if err != nil {
			return magpie.Config{}, err
		}
		routeID, err := requiredPluginString(id, path, route, "id")
		if err != nil {
			return magpie.Config{}, err
		}
		label, err := optionalPluginString(id, path, route, "label")
		if err != nil {
			return magpie.Config{}, err
		}
		protosRaw, ok := route["protos"]
		if !ok {
			return magpie.Config{}, pluginParameterError(id, joinPluginPath(path, "protos"), "plugin_parameter_required", "缺少必需的插件参数")
		}
		var protos []string
		if err := json.Unmarshal(protosRaw, &protos); err != nil || len(protos) == 0 {
			return magpie.Config{}, pluginParameterError(id, joinPluginPath(path, "protos"), "plugin_parameter_invalid", "路由协议必须是非空字符串数组")
		}
		if routeID == "default" || seenRoutes[routeID] {
			return magpie.Config{}, pluginParameterError(id, joinPluginPath(path, "id"), "plugin_parameter_invalid", "路由 ID 必须唯一且不能使用 default")
		}
		seenRoutes[routeID] = true
		seenProtos := map[string]bool{}
		for _, proto := range protos {
			if proto != "openai.chat" && proto != "openai.responses" && proto != "anthropic.messages" || seenProtos[proto] {
				return magpie.Config{}, pluginParameterError(id, joinPluginPath(path, "protos"), "plugin_parameter_invalid", "路由包含不支持或重复的协议")
			}
			seenProtos[proto] = true
		}
		routes = append(routes, magpie.RouteConfig{ID: routeID, Label: label, Protos: protos})
	}
	return magpie.Config{UpstreamURL: upstreamURL, SecretRef: secretRef, UpstreamAuth: upstreamAuth, ListenAddress: listenAddress, Routes: routes}, nil
}

func loopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	return err == nil && ip.IsLoopback() && (u.Scheme == "http" || u.Scheme == "https") && validPort(u.Port(), false) && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" && u.Opaque == ""
}

func loopbackAddress(raw string) bool {
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback() && validPort(port, true)
}

func validPort(raw string, allowZero bool) bool {
	if raw == "" {
		return false
	}
	for _, digit := range raw {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	port, err := strconv.Atoi(raw)
	return err == nil && port <= 65535 && (port > 0 || allowZero)
}
