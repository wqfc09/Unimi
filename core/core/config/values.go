// Package config 校验本机已支持的配置，并管理 SQLite 中的版本快照。
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
)

// Node 的 ID 在同一 Home 中固定；profile 和 listen 变化需要重启。
type Node struct {
	ID      string `json:"id" toml:"id"`
	Profile string `json:"profile" toml:"profile"`
	Listen  string `json:"listen" toml:"listen"`
}

// Retention 是按日志级别配置的保留时间。
type Retention struct {
	LogInfo  time.Duration `json:"log_info"`
	LogWarn  time.Duration `json:"log_warn"`
	LogError time.Duration `json:"log_error"`
}

// MarshalJSON 用带单位的字符串投影日志保留时间。
func (r Retention) MarshalJSON() ([]byte, error) {
	format := func(d time.Duration) string {
		if d%(24*time.Hour) == 0 {
			return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + "d"
		}
		return d.String()
	}
	return json.Marshal(struct {
		LogInfo  string `json:"log_info"`
		LogWarn  string `json:"log_warn"`
		LogError string `json:"log_error"`
	}{format(r.LogInfo), format(r.LogWarn), format(r.LogError)})
}

// Plugins 的 nil Enabled 沿用入口默认装配，显式空列表禁用全部插件。
type Plugins struct {
	Enabled []string `json:"enabled" toml:"enabled"`
}

// Values 只包含当前可以兑现的字段；对外返回时复制切片和映射。
type Values struct {
	Topology  Topology                   `json:"topology"`
	Node      Node                       `json:"node"`
	Retention Retention                  `json:"retention"`
	Plugins   Plugins                    `json:"plugins"`
	Roles     map[string]string          `json:"roles"`
	Plugin    map[string]json.RawMessage `json:"plugin"`
	// Listen 与 Peers 见 0097；变化需要重启。
	Listen     Listen      `json:"listen"`
	Peers      []PeerRoute `json:"peers"`
	MCPClients []MCPClient `json:"mcp_clients,omitempty"`
}

// Bootstrap 在入口明确选择无配置文件启动且尚无持久快照时提供初始值。
type Bootstrap = Values

// Snapshot 是持久化配置的只读值副本。
type Snapshot struct {
	Version int64 `json:"config_version"`
	Values
}

// Candidate 保存单次文件读取后经过校验的配置，不再读取源文件。
type Candidate struct {
	values Values
	valid  bool
}

// Values 返回候选配置的值副本。
func (c Candidate) Values() Values { return cloneValues(c.values) }

func cloneValues(v Values) Values {
	v.Plugins.Enabled = slices.Clone(v.Plugins.Enabled)
	v.Roles = maps.Clone(v.Roles)
	v.Plugin = maps.Clone(v.Plugin)
	v.Topology.Devices = slices.Clone(v.Topology.Devices)
	v.Peers = slices.Clone(v.Peers)
	for i := range v.Peers {
		v.Peers[i].Traffic = slices.Clone(v.Peers[i].Traffic)
	}
	v.MCPClients = slices.Clone(v.MCPClients)
	for i := range v.MCPClients {
		v.MCPClients[i].RedirectURIs = slices.Clone(v.MCPClients[i].RedirectURIs)
	}
	for id, value := range v.Plugin {
		v.Plugin[id] = bytes.Clone(value)
	}
	return v
}

func cloneSnapshot(s Snapshot) Snapshot {
	s.Values = cloneValues(s.Values)
	return s
}

var pluginID = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)

// DefaultRetention 返回规格中的默认保留时间。
func DefaultRetention() Retention {
	return Retention{LogInfo: 30 * 24 * time.Hour, LogWarn: 90 * 24 * time.Hour, LogError: 180 * 24 * time.Hour}
}

func bootstrapCandidate(v Bootstrap) (Candidate, error) {
	defaults := DefaultRetention()
	if v.Retention.LogInfo == 0 {
		v.Retention.LogInfo = defaults.LogInfo
	}
	if v.Retention.LogWarn == 0 {
		v.Retention.LogWarn = defaults.LogWarn
	}
	if v.Retention.LogError == 0 {
		v.Retention.LogError = defaults.LogError
	}
	return Checked(v)
}

// Checked 在入口验证显式提供的配置值。
func Checked(v Values) (Candidate, error) {
	invalid := func(field string) (Candidate, error) {
		return Candidate{}, errs.New(errs.InvalidInput, "invalid_config_value", "配置字段取值无效").With("field", field)
	}
	if kind, _, err := ids.Parse(v.Node.ID); err != nil || kind != ids.KindNode {
		return invalid("node.id")
	}
	switch v.Node.Profile {
	case "agent", "storage", "relay", "minimal":
	default:
		return invalid("node.profile")
	}
	if v.Node.Listen != "unix" {
		return Candidate{}, errs.New(errs.InvalidInput, "unsupported_config_value", "管理面固定为 unix；网络监听写在 [listen]").With("field", "node.listen")
	}
	if len(v.MCPClients) > 0 && v.Listen.Client == "" {
		return invalid("listen.client")
	}
	if err := checkMCPClients(v.MCPClients); err != nil {
		return Candidate{}, err
	}
	if err := v.Topology.check(); err != nil {
		return Candidate{}, err
	}
	if err := checkNetwork(v.Node.ID, v.Listen, v.Peers); err != nil {
		return Candidate{}, err
	}
	for _, item := range []struct {
		name  string
		value time.Duration
	}{{"retention.log_info", v.Retention.LogInfo}, {"retention.log_warn", v.Retention.LogWarn}, {"retention.log_error", v.Retention.LogError}} {
		if item.value < 24*time.Hour || item.value%time.Millisecond != 0 {
			return invalid(item.name)
		}
	}
	v = cloneValues(v)
	for _, id := range v.Plugins.Enabled {
		if !pluginID.MatchString(id) {
			return invalid("plugins.enabled")
		}
	}
	if v.Plugins.Enabled != nil {
		slices.Sort(v.Plugins.Enabled)
		v.Plugins.Enabled = slices.Compact(v.Plugins.Enabled)
	}
	for role, provider := range v.Roles {
		switch role {
		case "source.access", "snapshot.store", "secret.backend", "agent.runtime", "policy.reviewer", "model.endpoint", "agent.env", "sandbox.backend":
		default:
			return invalid("roles." + role)
		}
		if !slices.Contains(v.Plugins.Enabled, provider) {
			return Candidate{}, errs.New(errs.InvalidInput, "role_provider_not_enabled", "角色提供者必须在显式启用的插件集合中").With("field", "roles."+role)
		}
	}
	if v.Roles == nil {
		v.Roles = map[string]string{}
	}
	if v.Plugin == nil {
		v.Plugin = map[string]json.RawMessage{}
	}
	for id, parameters := range v.Plugin {
		if !pluginID.MatchString(id) {
			return invalid("plugin." + id)
		}
		if !slices.Contains(v.Plugins.Enabled, id) {
			return Candidate{}, errs.New(errs.InvalidInput, "plugin_parameters_not_enabled", "插件参数必须属于显式启用的插件").With("field", "plugin."+id)
		}
		if len(parameters) > maxConfigSize {
			return Candidate{}, configTooLarge()
		}
		decoder := json.NewDecoder(bytes.NewReader(parameters))
		decoder.UseNumber()
		var object map[string]any
		if decoder.Decode(&object) != nil || object == nil || decoder.Decode(new(any)) != io.EOF {
			return Candidate{}, errs.New(errs.InvalidInput, "invalid_plugin_parameters", "插件参数必须为JSON对象").With("field", "plugin."+id)
		}
		encoded, err := json.Marshal(object)
		if err != nil {
			return Candidate{}, errs.New(errs.InvalidInput, "invalid_plugin_parameters", "插件参数不能转换为JSON对象").With("field", "plugin."+id)
		}
		v.Plugin[id] = encoded
	}
	parameters, err := json.Marshal(v.Plugin)
	if err != nil {
		return Candidate{}, errs.New(errs.InvalidInput, "invalid_plugin_parameters", "插件参数不能转换为JSON对象")
	}
	if len(parameters) > maxConfigSize {
		return Candidate{}, configTooLarge()
	}
	return Candidate{values: v, valid: true}, nil
}

// Parse 严格解析已支持字段；未知字段与未接入字段均拒绝。
func Parse(data []byte) (Candidate, error) {
	if len(data) > maxConfigSize {
		return Candidate{}, configTooLarge()
	}
	raw := struct {
		Topology   Topology                  `toml:"topology"`
		Node       Node                      `toml:"node"`
		Plugins    Plugins                   `toml:"plugins"`
		Roles      map[string]string         `toml:"roles"`
		Plugin     map[string]map[string]any `toml:"plugin"`
		Listen     *rawListen                `toml:"listen"`
		Peers      []PeerRoute               `toml:"peers"`
		MCPClients []MCPClient               `toml:"mcp_clients"`
		Retention  struct {
			LogInfo  string `toml:"log_info"`
			LogWarn  string `toml:"log_warn"`
			LogError string `toml:"log_error"`
		} `toml:"retention"`
	}{}
	raw.Retention.LogInfo, raw.Retention.LogWarn, raw.Retention.LogError = "30d", "90d", "180d"
	decoder := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil {
		return Candidate{}, errs.New(errs.InvalidInput, "invalid_config_file", "配置语法、字段或字段类型无效")
	}
	v := Values{Topology: raw.Topology, Node: raw.Node, Plugins: raw.Plugins, Roles: raw.Roles, Listen: raw.Listen.values(), Peers: raw.Peers, MCPClients: raw.MCPClients}
	v.Plugin = make(map[string]json.RawMessage, len(raw.Plugin))
	for id, parameters := range raw.Plugin {
		encoded, err := json.Marshal(parameters)
		if err != nil {
			return Candidate{}, errs.New(errs.InvalidInput, "invalid_plugin_parameters", "插件参数必须能表示为JSON对象").With("field", "plugin."+id)
		}
		v.Plugin[id] = encoded
	}
	for _, item := range []struct {
		name, value string
		target      *time.Duration
	}{{"retention.log_info", raw.Retention.LogInfo, &v.Retention.LogInfo}, {"retention.log_warn", raw.Retention.LogWarn, &v.Retention.LogWarn}, {"retention.log_error", raw.Retention.LogError, &v.Retention.LogError}} {
		duration, err := parseDuration(item.value)
		if err != nil {
			return Candidate{}, errs.Wrap(err, errs.InvalidInput, "invalid_config_duration", "日志保留时间无效").With("field", item.name)
		}
		*item.target = duration
	}
	return Checked(v)
}

func parseDuration(s string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		count, err := strconv.ParseInt(days, 10, 64)
		if err != nil {
			return 0, err
		}
		if count <= 0 || count > int64((1<<63-1)/(24*time.Hour)) {
			return 0, strconv.ErrRange
		}
		return time.Duration(count) * 24 * time.Hour, nil
	}
	return time.ParseDuration(s)
}

// Load 严格读取一次指定文件，包含文件不存在在内的任何读取错误均返回调用者。
func Load(path string) (Candidate, error) {
	if path == "" {
		return Candidate{}, errs.New(errs.InvalidInput, "config_path_required", "需要配置文件路径")
	}
	info, err := os.Stat(path)
	if err != nil {
		return Candidate{}, errs.Wrap(err, errs.Unavailable, "config_read_failed", "无法读取配置文件")
	}
	if !info.Mode().IsRegular() {
		return Candidate{}, errs.New(errs.InvalidInput, "config_not_regular_file", "配置路径必须是普通文件")
	}
	if info.Size() > maxConfigSize {
		return Candidate{}, configTooLarge()
	}
	file, err := os.Open(path)
	if err != nil {
		return Candidate{}, errs.Wrap(err, errs.Unavailable, "config_read_failed", "无法读取配置文件")
	}
	data, readErr := io.ReadAll(io.LimitReader(file, maxConfigSize+1))
	if err := errors.Join(readErr, file.Close()); err != nil {
		return Candidate{}, errs.Wrap(err, errs.Unavailable, "config_read_failed", "无法读取配置文件")
	}
	if len(data) > maxConfigSize {
		return Candidate{}, configTooLarge()
	}
	return Parse(data)
}

const maxConfigSize = 1 << 20

func configTooLarge() error {
	return errs.New(errs.InvalidInput, "config_file_too_large", "配置文件及插件参数不能超过 1 MiB")
}
