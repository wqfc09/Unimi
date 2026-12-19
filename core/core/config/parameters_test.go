package config_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/store"
	"github.com/wqfc09/unimi/core/core/work"
	migrations "github.com/wqfc09/unimi/core/migrations/core"
)

func TestPluginParameterParsingPrecisionAndBoundaries(t *testing.T) {
	input := file("30d") + "[plugins]\nenabled=['fixture']\n[plugin.fixture]\nlimit=9223372036854775807\n[plugin.fixture.nested]\nvalues=[9007199254740993,-9223372036854775808]\n"
	candidate, err := config.Parse([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	parameters := string(candidate.Values().Plugin["fixture"])
	if parameters != `{"limit":9223372036854775807,"nested":{"values":[9007199254740993,-9223372036854775808]}}` {
		t.Fatalf("整数精度丢失: %s", parameters)
	}
	for _, tail := range []string{
		"[plugin.fixture]\nlimit=1\n",
		"[plugins]\nenabled=[]\n[plugin.fixture]\nlimit=1\n",
		"[plugins]\nenabled=['fixture']\n[plugin.Future]\nlimit=1\n",
		"[plugins]\nenabled=['fixture']\n[plugin]\nfixture=1\n",
		"[plugins]\nenabled=['fixture']\n[plugin.fixture]\nlimit=nan\n",
	} {
		if _, err := config.Parse([]byte(file("30d") + tail)); err == nil {
			t.Fatalf("非法插件参数被接收: %s", tail)
		}
	}
	values := candidate.Values()
	for _, bad := range []string{`null`, `[]`, `1`, `"value"`, `{} {}`} {
		values.Plugin["fixture"] = json.RawMessage(bad)
		if _, err := config.Checked(values); err == nil {
			t.Fatalf("非对象或多文档被接收: %s", bad)
		}
	}
	values.Plugin["fixture"] = json.RawMessage(`{"value":"` + strings.Repeat("a", 1<<20) + `"}`)
	if _, err := config.Checked(values); errs.Normalize(err).Reason != "config_file_too_large" {
		t.Fatalf("JSON边界未执行: %v", err)
	}
	if _, err := config.Parse(bytes.Repeat([]byte(" "), (1<<20)+1)); errs.Normalize(err).Reason != "config_file_too_large" {
		t.Fatalf("TOML边界未执行: %v", err)
	}
}

func fixtureParameterValidator(v config.Values) error {
	for id, raw := range v.Plugin {
		if id != "fixture" {
			return errs.New(errs.InvalidInput, "fixture_schema_rejected", "测试装配不支持此插件参数")
		}
		var value struct {
			Limit int64 `json:"limit"`
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&value) != nil {
			return errs.New(errs.InvalidInput, "fixture_schema_rejected", "测试装配拒绝未知字段或错误类型")
		}
		// 装配校验器拿到副本，不能改变候选或当前快照。
		raw[0] = '['
	}
	return nil
}

func TestPluginParameterVersionsRestartAndCopies(t *testing.T) {
	ctx, state, _, _ := setup(t)
	configEvents := func() int {
		var n int
		if err := state.DB().QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE type='config.reloaded'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var applied config.Snapshot
	manager, err := config.New(ctx, state, bootstrap(), func(v config.Snapshot) { applied = v }, fixtureParameterValidator)
	if err != nil {
		t.Fatal(err)
	}
	values := manager.Snapshot().Values
	values.Plugins.Enabled = []string{"fixture"}
	values.Plugin["fixture"] = json.RawMessage(`{"limit":9007199254740993}`)
	candidate, err := config.Checked(values)
	if err != nil {
		t.Fatal(err)
	}
	values.Plugin["fixture"][0] = '['
	copy := candidate.Values()
	copy.Plugin["fixture"][0] = '['
	active, err := manager.ActivateStartup(ctx, candidate)
	if err != nil || active.Version != 2 {
		t.Fatalf("首次参数版本: %+v %v", active, err)
	}
	active.Plugin["fixture"][0] = '['
	applied.Plugin["fixture"][0] = '['
	current := manager.Snapshot()
	current.Plugin["fixture"][0] = '['
	if string(manager.Snapshot().Plugin["fixture"]) != `{"limit":9007199254740993}` {
		t.Fatal("RawMessage修改影响当前快照")
	}
	workManager := work.New(state)
	release := make(chan struct{})
	started := workManager.Start(ctx, work.Spec{Op: ids.NewOp(), Name: "fixture.wait", Plugin: "fixture", ConfigVersion: manager.Version()}, func(context.Context, any, host.WorkHandle) (any, error) { <-release; return nil, nil }, nil)
	if started.Err != nil {
		close(release)
		t.Fatal(started.Err)
	}
	t.Cleanup(func() {
		close(release)
		if _, err := workManager.Wait(ctx, started.Data.(op.WorkResult).Work); err != nil {
			t.Error(err)
		}
	})
	nextValues := candidate.Values()
	nextValues.Plugin["fixture"] = json.RawMessage(`{"limit":9007199254740994}`)
	nextValues.Retention.LogInfo = 14 * 24 * time.Hour
	next, err := config.Checked(nextValues)
	if err != nil {
		t.Fatal(err)
	}
	report, err := manager.Test(next)
	if err != nil || !reflect.DeepEqual(report.NeedsRestart, []string{"plugin"}) {
		t.Fatalf("重启边界: %+v %v", report, err)
	}
	before := manager.Snapshot()
	if _, err := manager.Reload(ctx, next); errs.Normalize(err).Reason != "config_needs_restart" {
		t.Fatalf("插件参数热更新未拒绝: %v", err)
	}
	if !reflect.DeepEqual(before, manager.Snapshot()) || count(t, ctx, state, "store_config_revision") != 2 || configEvents() != 1 {
		t.Fatal("参数重启拒绝仍应用了其他字段")
	}
	if _, err := state.DB().Exec(`CREATE TRIGGER reject_parameter_event BEFORE INSERT ON outbox WHEN NEW.type='config.reloaded' BEGIN SELECT RAISE(FAIL,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ActivateStartup(ctx, next); err == nil {
		t.Fatal("事件失败仍提交插件参数版本")
	}
	if !reflect.DeepEqual(before, manager.Snapshot()) || count(t, ctx, state, "store_config_revision") != 2 {
		t.Fatal("参数版本与事件没有原子回滚")
	}
	if _, err := state.DB().Exec(`DROP TRIGGER reject_parameter_event`); err != nil {
		t.Fatal(err)
	}
	if active, err := manager.ActivateStartup(ctx, next); err != nil || active.Version != 3 {
		t.Fatalf("启动激活: %+v %v", active, err)
	}
	old, err := manager.Revision(ctx, 2)
	if err != nil || string(old.Plugin["fixture"]) != `{"limit":9007199254740993}` {
		t.Fatalf("历史参数: %+v %v", old, err)
	}
	old.Plugin["fixture"][0] = '['
	bound, err := workManager.Get(ctx, started.Data.(op.WorkResult).Work)
	if err != nil || bound.ConfigVersion != 2 {
		t.Fatalf("旧Work配置版本改变: %+v %v", bound, err)
	}
	badValues := manager.Snapshot().Values
	badValues.Plugin["fixture"] = json.RawMessage(`{"password":"test-only-rejected"}`)
	bad, err := config.Checked(badValues)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ActivateStartup(ctx, bad); errs.Normalize(err).Reason != "fixture_schema_rejected" {
		t.Fatalf("未校验字段写入版本: %v", err)
	}
	withoutValidator, err := config.New(ctx, state, bootstrap(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := withoutValidator.Test(next); errs.Normalize(err).Reason != "plugin_parameters_validator_required" {
		t.Fatalf("缺少装配校验器仍接受参数: %v", err)
	}
	if count(t, ctx, state, "store_config_revision") != 3 || configEvents() != 2 {
		t.Fatal("拒绝参数改变持久状态")
	}
}

func TestPluginParametersLegacyMigrationAndRestoration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "unimi.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	legacy := fstest.MapFS{}
	for _, name := range []string{"0001_init.sql", "0002_config.sql", "0003_plugin_config.sql", "0004_delegation.sql", "0005_pairing.sql"} {
		data, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		legacy[name] = &fstest.MapFile{Data: data}
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, legacy, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO store_config_revision(version,node_id,node_profile,node_listen,log_info_ms,log_warn_ms,log_error_ms,created_at,plugins_enabled_json) VALUES(7,'node_test','minimal','unix',2592000000,7776000000,15552000000,1,'["fixture"]')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(ctx, path, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := state.Close(); err != nil {
			t.Error(err)
		}
	})
	manager, err := config.New(ctx, state, bootstrap(), nil, fixtureParameterValidator)
	if err != nil {
		t.Fatal(err)
	}
	if got := manager.Snapshot(); got.Version != 7 || got.Plugin == nil || len(got.Plugin) != 0 {
		t.Fatalf("旧行未恢复空参数: %+v", got)
	}
	values := manager.Snapshot().Values
	values.Plugin["fixture"] = json.RawMessage(`{"limit":9223372036854775807}`)
	candidate, err := config.Checked(values)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ActivateStartup(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	restarted, err := config.New(ctx, state, bootstrap(), nil, fixtureParameterValidator)
	if err != nil {
		t.Fatal(err)
	}
	if got := restarted.Snapshot(); got.Version != 8 || string(got.Plugin["fixture"]) != `{"limit":9223372036854775807}` {
		t.Fatalf("重启参数丢失: %+v", got)
	}
	old, err := restarted.Revision(ctx, 7)
	if err != nil || len(old.Plugin) != 0 {
		t.Fatalf("旧版本被覆盖: %+v %v", old, err)
	}
	if _, err := state.DB().ExecContext(ctx, `UPDATE store_config_revision SET plugin_parameters_json='{' WHERE version=8`); err == nil {
		t.Fatal("参数列未执行json_valid约束")
	}
}
