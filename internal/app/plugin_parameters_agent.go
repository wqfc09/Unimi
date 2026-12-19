package app

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"

	sandboxrole "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	agentenv "github.com/wqfc09/unimi/plugins/runtime-agent-env"
)

type sandboxPluginConfig struct {
	HelperPath     string
	BubblewrapPath string
	CgroupParent   string
	Limits         sandboxrole.Limits
}

type agentEnvironmentConfig struct {
	PackageRoot  string
	Version      string
	DefaultRoute string
}

var agentPackageVersion = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func parseSandboxParameters(raw json.RawMessage) (sandboxPluginConfig, error) {
	const id = "sandbox"
	fields, err := pluginObject(id, "", raw, "helper_path", "bubblewrap_path", "cgroup_parent", "memory_bytes", "processes")
	if err != nil {
		return sandboxPluginConfig{}, err
	}
	var result sandboxPluginConfig
	for _, path := range []struct {
		name   string
		target *string
	}{{"helper_path", &result.HelperPath}, {"bubblewrap_path", &result.BubblewrapPath}, {"cgroup_parent", &result.CgroupParent}} {
		value, err := requiredPluginString(id, "", fields, path.name)
		if err != nil {
			return sandboxPluginConfig{}, err
		}
		if !filepath.IsAbs(value) || filepath.Clean(value) != value {
			return sandboxPluginConfig{}, pluginParameterError(id, path.name, "plugin_parameter_invalid", "沙箱路径必须是规范绝对路径")
		}
		*path.target = value
	}
	for _, number := range []struct {
		name   string
		target any
	}{{"memory_bytes", &result.Limits.MemoryBytes}, {"processes", &result.Limits.Processes}} {
		value, ok := fields[number.name]
		if !ok {
			return sandboxPluginConfig{}, pluginParameterError(id, number.name, "plugin_parameter_required", "缺少必需的插件参数")
		}
		if err := json.Unmarshal(value, number.target); err != nil {
			return sandboxPluginConfig{}, pluginParameterError(id, number.name, "plugin_parameter_invalid", "沙箱资源限制必须是范围内的正整数")
		}
	}
	if result.Limits.MemoryBytes <= 0 {
		return sandboxPluginConfig{}, pluginParameterError(id, "memory_bytes", "plugin_parameter_invalid", "内存字节数必须是正整数")
	}
	if result.Limits.Processes <= 0 {
		return sandboxPluginConfig{}, pluginParameterError(id, "processes", "plugin_parameter_invalid", "进程数必须是正整数")
	}
	return result, nil
}

func parseAgentEnvironmentParameters(raw json.RawMessage) (agentEnvironmentConfig, error) {
	const id = "agent-env"
	fields, err := pluginObject(id, "", raw, "package_root", "version", "default_route")
	if err != nil {
		return agentEnvironmentConfig{}, err
	}
	root, err := requiredPluginString(id, "", fields, "package_root")
	if err != nil {
		return agentEnvironmentConfig{}, err
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return agentEnvironmentConfig{}, pluginParameterError(id, "package_root", "plugin_parameter_invalid", "Agent环境包目录必须是规范绝对路径")
	}
	version, err := requiredPluginString(id, "", fields, "version")
	if err != nil {
		return agentEnvironmentConfig{}, err
	}
	if !agentPackageVersion.MatchString(version) || version == "." || version == ".." {
		return agentEnvironmentConfig{}, pluginParameterError(id, "version", "plugin_parameter_invalid", "环境版本必须是仅含字母数字点下划线连字符的单路径段")
	}
	route, err := optionalPluginString(id, "", fields, "default_route")
	if err != nil {
		return agentEnvironmentConfig{}, err
	}
	if route == "" {
		route = agentenv.DefaultRoute()
	}
	if strings.ContainsAny(route, "\r\n") || strings.Contains(route, " ") {
		return agentEnvironmentConfig{}, pluginParameterError(id, "default_route", "plugin_parameter_invalid", "默认模型路由必须是非空单行标识")
	}
	return agentEnvironmentConfig{PackageRoot: root, Version: version, DefaultRoute: route}, nil
}
