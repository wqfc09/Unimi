package config

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/store"
)

// Manager 以 SQLite 配置版本为权威；内存仅保存当前只读快照。
type Manager struct {
	mu       sync.RWMutex
	state    *store.Store
	current  Snapshot
	apply    func(Snapshot)
	validate func(Values) error
}

// New 恢复最新持久版本；空库使用 Bootstrap 建立版本一。
// apply 必须不可失败、不可调用 Manager，且只能原子发布已准备好的运行参数。
// validate 由装配层校验实际支持的插件、平台和角色实现，只检查并返回错误。
// 恢复已有快照时只校验持久数据结构，允许启动候选替换旧环境配置。
// 入口在应用启动候选后，须在接收流量和创建插件资源前校验最终 Snapshot。
func New(ctx context.Context, state *store.Store, bootstrap Bootstrap, apply func(Snapshot), validate func(Values) error) (*Manager, error) {
	m := &Manager{state: state, apply: apply, validate: validate}
	err := state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		current, err := readSnapshot(ctx, tx, `SELECT version,node_id,node_profile,node_listen,log_info_ms,log_warn_ms,log_error_ms,plugins_enabled_json,roles_json,plugin_parameters_json,network_json FROM store_config_revision ORDER BY version DESC LIMIT 1`)
		if errors.Is(err, sql.ErrNoRows) {
			candidate, err := bootstrapCandidate(bootstrap)
			if err != nil {
				return err
			}
			if err := m.validateValues(candidate.values); err != nil {
				return err
			}
			current = Snapshot{Version: 1, Values: candidate.values}
			if err := insertSnapshot(ctx, tx, current); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		m.current = current
		return nil
	})
	if err != nil {
		return nil, err
	}
	if apply != nil {
		apply(cloneSnapshot(m.current))
	}
	return m, nil
}

// Snapshot 返回当前值副本；调用者的修改不会改变运行配置。
func (m *Manager) Snapshot() Snapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneSnapshot(m.current)
}

// Version 返回新调用应绑定的配置版本。
func (m *Manager) Version() int64 { return m.Snapshot().Version }

// Report 列出当前候选中必须重启才能生效的字段。
type Report struct {
	Values       Values   `json:"values"`
	NeedsRestart []string `json:"needs_restart"`
}

// Test 检查已读取候选与当前运行配置的差异，不写库或修改运行参数。
func (m *Manager) Test(candidate Candidate) (Report, error) {
	if !candidate.valid {
		return Report{}, errs.New(errs.InvalidInput, "config_not_checked", "需要先读取并检查候选配置")
	}
	if err := m.validateValues(candidate.values); err != nil {
		return Report{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return report(candidate.values, m.current.Values)
}

func report(next, current Values) (Report, error) {
	if next.Node.ID != current.Node.ID {
		return Report{}, errs.New(errs.Precondition, "node_identity_change_requires_new_home", "节点 ID 与当前 Home 不符，请为新节点使用新 Home").With("field", "node.id")
	}
	r := Report{Values: cloneValues(next), NeedsRestart: []string{}}
	if next.Node.Profile != current.Node.Profile {
		r.NeedsRestart = append(r.NeedsRestart, "node.profile")
	}
	if next.Node.Listen != current.Node.Listen {
		r.NeedsRestart = append(r.NeedsRestart, "node.listen")
	}
	if !slices.Equal(next.Plugins.Enabled, current.Plugins.Enabled) || (next.Plugins.Enabled == nil) != (current.Plugins.Enabled == nil) {
		r.NeedsRestart = append(r.NeedsRestart, "plugins.enabled")
	}
	if !maps.Equal(next.Roles, current.Roles) {
		r.NeedsRestart = append(r.NeedsRestart, "roles")
	}
	if !maps.EqualFunc(next.Plugin, current.Plugin, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }) {
		r.NeedsRestart = append(r.NeedsRestart, "plugin")
	}
	if next.Listen != current.Listen {
		r.NeedsRestart = append(r.NeedsRestart, "listen")
	}
	if !reflect.DeepEqual(next.MCPClients, current.MCPClients) {
		r.NeedsRestart = append(r.NeedsRestart, "mcp_clients")
	}
	if !reflect.DeepEqual(next.Topology, current.Topology) {
		r.NeedsRestart = append(r.NeedsRestart, "topology")
	}
	if !reflect.DeepEqual(next.Peers, current.Peers) {
		r.NeedsRestart = append(r.NeedsRestart, "peers")
	}
	return r, nil
}

// Reload 使用同一个候选完成检查与应用；先提交版本与事件，再发布内存参数。
// apply 是不可失败的内存赋值回调，数据库失败时绝不调用。
func (m *Manager) Reload(ctx context.Context, candidate Candidate) (Snapshot, error) {
	return m.applyCandidate(ctx, candidate, false)
}

// ActivateStartup 仅供入口在接收流量之前应用启动文件；节点 ID 变化需要新 Home。
// app 的启动调用位置保证该边界；运行期只能调用 Reload。
func (m *Manager) ActivateStartup(ctx context.Context, candidate Candidate) (Snapshot, error) {
	return m.applyCandidate(ctx, candidate, true)
}

func (m *Manager) applyCandidate(ctx context.Context, candidate Candidate, startup bool) (Snapshot, error) {
	if !candidate.valid {
		return Snapshot{}, errs.New(errs.InvalidInput, "config_not_checked", "需要先读取并检查候选配置")
	}
	if err := m.validateValues(candidate.values); err != nil {
		return Snapshot{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r, err := report(candidate.values, m.current.Values)
	if err != nil {
		return Snapshot{}, err
	}
	if !startup && len(r.NeedsRestart) > 0 {
		return Snapshot{}, errs.New(errs.Precondition, "config_needs_restart", "配置包含需要重启的字段").With("needs_restart", r.NeedsRestart)
	}
	if reflect.DeepEqual(candidate.values, m.current.Values) {
		return cloneSnapshot(m.current), nil
	}
	next := Snapshot{Version: m.current.Version + 1, Values: candidate.values}
	err = m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var latest int64
		if err := tx.QueryRowContext(ctx, `SELECT max(version) FROM store_config_revision`).Scan(&latest); err != nil {
			return err
		}
		if latest != m.current.Version {
			return errs.New(errs.Conflict, "config_version_changed", "数据库配置版本已变化，请重新加载当前快照")
		}
		if err := insertSnapshot(ctx, tx, next); err != nil {
			return err
		}
		return m.state.Emit(ctx, event.Event{Type: event.ConfigReloaded, Op: obs.Context(ctx).Op, Resource: next.Node.ID, Data: []byte(`{"config_version":` + strconv.FormatInt(next.Version, 10) + `}`)})
	})
	if err != nil {
		return Snapshot{}, err
	}
	m.current = next
	if m.apply != nil {
		m.apply(cloneSnapshot(next))
	}
	return cloneSnapshot(next), nil
}

// Revision 读取已生效的历史配置，供绑定旧 config_version 的 Work 回查。
func (m *Manager) Revision(ctx context.Context, version int64) (Snapshot, error) {
	snapshot, err := readSnapshot(ctx, m.state.DB(), `SELECT version,node_id,node_profile,node_listen,log_info_ms,log_warn_ms,log_error_ms,plugins_enabled_json,roles_json,plugin_parameters_json,network_json FROM store_config_revision WHERE version=?`, version)
	if errors.Is(err, sql.ErrNoRows) {
		return Snapshot{}, errs.New(errs.NotFound, "config_revision_not_found", "配置版本不存在")
	}
	return snapshot, err
}

func (m *Manager) validateValues(v Values) error {
	if m.validate == nil {
		if len(v.Plugin) > 0 {
			return errs.New(errs.Precondition, "plugin_parameters_validator_required", "插件参数必须由装配层校验后才能生效")
		}
		return nil
	}
	return m.validate(cloneValues(v))
}

func insertSnapshot(ctx context.Context, tx *sql.Tx, s Snapshot) error {
	var enabled any
	if s.Plugins.Enabled != nil {
		data, err := json.Marshal(s.Plugins.Enabled)
		if err != nil {
			return err
		}
		enabled = string(data)
	}
	roles, err := json.Marshal(s.Roles)
	if err != nil {
		return err
	}
	parameters, err := json.Marshal(s.Plugin)
	if err != nil {
		return err
	}
	networkJSON, err := json.Marshal(network{Topology: s.Topology, Listen: s.Listen, Peers: s.Peers, MCPClients: s.MCPClients})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO store_config_revision(version,node_id,node_profile,node_listen,log_info_ms,log_warn_ms,log_error_ms,created_at,plugins_enabled_json,roles_json,plugin_parameters_json,network_json) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, s.Version, s.Node.ID, s.Node.Profile, s.Node.Listen, s.Retention.LogInfo.Milliseconds(), s.Retention.LogWarn.Milliseconds(), s.Retention.LogError.Milliseconds(), time.Now().UTC().UnixMilli(), enabled, string(roles), string(parameters), string(networkJSON))
	return err
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readSnapshot(ctx context.Context, q queryer, query string, args ...any) (Snapshot, error) {
	var s Snapshot
	var info, warn, failure int64
	var enabled sql.NullString
	var roles, parameters, networkJSON string
	if err := q.QueryRowContext(ctx, query, args...).Scan(&s.Version, &s.Node.ID, &s.Node.Profile, &s.Node.Listen, &info, &warn, &failure, &enabled, &roles, &parameters, &networkJSON); err != nil {
		return Snapshot{}, err
	}
	s.Retention = Retention{LogInfo: time.Duration(info) * time.Millisecond, LogWarn: time.Duration(warn) * time.Millisecond, LogError: time.Duration(failure) * time.Millisecond}
	if enabled.Valid {
		if err := json.Unmarshal([]byte(enabled.String), &s.Plugins.Enabled); err != nil {
			return Snapshot{}, err
		}
	}
	if err := json.Unmarshal([]byte(roles), &s.Roles); err != nil {
		return Snapshot{}, err
	}
	if err := json.Unmarshal([]byte(parameters), &s.Plugin); err != nil {
		return Snapshot{}, err
	}
	var stored network
	if err := json.Unmarshal([]byte(networkJSON), &stored); err != nil {
		return Snapshot{}, err
	}
	s.Topology = stored.Topology
	s.Listen, s.Peers, s.MCPClients = stored.Listen, stored.Peers, stored.MCPClients
	candidate, err := Checked(s.Values)
	if err != nil {
		return Snapshot{}, err
	}
	s.Values = candidate.values
	return s, nil
}
