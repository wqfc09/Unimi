package config_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/store"
	migrations "github.com/wqfc09/unimi/core/migrations/core"
)

func TestPluginSelectionValidationAndRestartAtomicity(t *testing.T) {
	ctx, s, m, applied := setup(t)
	before := m.Snapshot()
	for _, extra := range []string{
		"[plugins]\nenabled=['']\n",
		"[plugins]\nenabled=['Files']\n",
		"[plugins]\nenabled=['files']\nother=true\n",
		"[plugins]\nenabled=['files']\n[roles]\n'unknown.role'='files'\n",
		"[plugins]\nenabled=['files']\n[roles]\n'source.access'='exec'\n",
		"[roles]\n'source.access'='files'\n",
		"[plugin.files]\nroot='/tmp'\n",
	} {
		if _, err := config.Parse([]byte(file("14d") + extra)); err == nil {
			t.Fatalf("invalid plugin configuration accepted: %s", extra)
		}
	}
	candidate, err := config.Parse([]byte(file("14d") + "[plugins]\nenabled=['files','exec','files']\n[roles]\n'source.access'='files'\n"))
	if err != nil {
		t.Fatal(err)
	}
	report, err := m.Test(candidate)
	if err != nil || strings.Join(report.NeedsRestart, ",") != "plugins.enabled,roles" || strings.Join(report.Values.Plugins.Enabled, ",") != "exec,files" {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	if _, err := m.Reload(ctx, candidate); err == nil {
		t.Fatal("reload accepted restart fields")
	}
	if !reflect.DeepEqual(m.Snapshot(), before) || *applied != 1 || count(t, ctx, s, "store_config_revision") != 1 || count(t, ctx, s, "outbox") != 0 {
		t.Fatal("rejected plugin reload partly changed configuration")
	}
	active, err := m.ActivateStartup(ctx, candidate)
	if err != nil || active.Version != 2 || active.Retention.LogInfo != 14*24*time.Hour {
		t.Fatalf("startup=%+v err=%v", active, err)
	}
	// 排序和去重保证列表顺序变化不会额外创建版本。
	reordered, err := config.Parse([]byte(file("14d") + "[plugins]\nenabled=['exec','files']\n[roles]\n'source.access'='files'\n"))
	if err != nil {
		t.Fatal(err)
	}
	if same, err := m.Reload(ctx, reordered); err != nil || same.Version != 2 {
		t.Fatalf("same=%+v err=%v", same, err)
	}
}

func TestPluginSelectionCopiesAndAssemblyValidation(t *testing.T) {
	ctx, s, _, _ := setup(t)
	var published config.Snapshot
	validate := func(v config.Values) error {
		for _, id := range v.Plugins.Enabled {
			if id == "future" {
				return errs.New(errs.InvalidInput, "plugin_unavailable", "当前装配不支持此插件")
			}
		}
		// 回调收到独立副本，修改不会影响被检查的候选。
		if len(v.Plugins.Enabled) > 0 {
			v.Plugins.Enabled[0] = "changed"
		}
		v.Roles["source.access"] = "changed"
		return nil
	}
	m, err := config.New(ctx, s, bootstrap(), func(v config.Snapshot) { published = v }, validate)
	if err != nil {
		t.Fatal(err)
	}
	values := m.Snapshot().Values
	values.Plugins.Enabled = []string{"files"}
	values.Roles["source.access"] = "files"
	candidate, err := config.Checked(values)
	if err != nil {
		t.Fatal(err)
	}
	values.Plugins.Enabled[0], values.Roles["source.access"] = "changed", "changed"
	copy := candidate.Values()
	copy.Plugins.Enabled[0], copy.Roles["source.access"] = "changed", "changed"
	checked, err := m.Test(candidate)
	if err != nil {
		t.Fatal(err)
	}
	checked.Values.Plugins.Enabled[0], checked.Values.Roles["source.access"] = "changed", "changed"
	active, err := m.ActivateStartup(ctx, candidate)
	if err != nil {
		t.Fatal(err)
	}
	active.Plugins.Enabled[0], active.Roles["source.access"] = "changed", "changed"
	published.Plugins.Enabled[0], published.Roles["source.access"] = "changed", "changed"
	snapshot := m.Snapshot()
	if snapshot.Plugins.Enabled[0] != "files" || snapshot.Roles["source.access"] != "files" {
		t.Fatal("copy mutation reached current configuration")
	}
	snapshot.Plugins.Enabled[0], snapshot.Roles["source.access"] = "changed", "changed"
	old, err := m.Revision(ctx, 2)
	if err != nil || old.Plugins.Enabled[0] != "files" || old.Roles["source.access"] != "files" {
		t.Fatalf("revision=%+v err=%v", old, err)
	}
	bad, err := config.Parse([]byte(file("30d") + "[plugins]\nenabled=['future']\n"))
	if err != nil {
		t.Fatal(err)
	}
	before := m.Snapshot()
	for _, call := range []func() error{
		func() error { _, err := m.Test(bad); return err },
		func() error { _, err := m.Reload(ctx, bad); return err },
		func() error { _, err := m.ActivateStartup(ctx, bad); return err },
	} {
		if err := call(); err == nil {
			t.Fatal("assembly validator was bypassed")
		}
	}
	if !reflect.DeepEqual(m.Snapshot(), before) || count(t, ctx, s, "store_config_revision") != 2 || count(t, ctx, s, "outbox") != 1 {
		t.Fatal("assembly rejection changed configuration")
	}
	// 新环境没有工作目录，仍可恢复旧 files 快照并以禁用插件的候选替换。
	restored, err := config.New(ctx, s, bootstrap(), nil, func(v config.Values) error {
		if len(v.Plugins.Enabled) > 0 {
			return errs.New(errs.Precondition, "workspace_required", "插件需要有效工作目录")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restored.ActivateStartup(ctx, candidate); err == nil {
		t.Fatal("invalid startup environment was accepted")
	}
	if !reflect.DeepEqual(restored.Snapshot(), before) || count(t, ctx, s, "store_config_revision") != 2 || count(t, ctx, s, "outbox") != 1 {
		t.Fatal("invalid startup environment changed persistent configuration")
	}
	empty, err := config.Parse([]byte(file("30d") + "[plugins]\nenabled=[]\n"))
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := restored.ActivateStartup(ctx, empty)
	if err != nil || replacement.Version != 3 || replacement.Plugins.Enabled == nil || len(replacement.Plugins.Enabled) != 0 {
		t.Fatalf("replacement=%+v err=%v", replacement, err)
	}
}

func TestPluginSelectionMigratesLegacyAndRestoresEmptyList(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "unimi.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// 用真实旧迁移生成数据库，再由 Store.Open 升级，覆盖旧行默认值。
	legacy := fstest.MapFS{}
	for _, name := range []string{"0001_init.sql", "0002_config.sql"} {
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
	if _, err := db.ExecContext(ctx, "INSERT INTO store_config_revision(version,node_id,node_profile,node_listen,log_info_ms,log_warn_ms,log_error_ms,created_at) VALUES(7,'node_test','minimal','unix',2592000000,7776000000,15552000000,1)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, path, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	m, err := config.New(ctx, s, bootstrap(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Snapshot(); got.Version != 7 || got.Plugins.Enabled != nil || len(got.Roles) != 0 {
		t.Fatalf("legacy snapshot=%+v", got)
	}
	empty, err := config.Parse([]byte(file("30d") + "[plugins]\nenabled=[]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ActivateStartup(ctx, empty); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = store.Open(ctx, path, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := config.New(ctx, s, bootstrap(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := restarted.Snapshot(); got.Version != 8 || got.Plugins.Enabled == nil || len(got.Plugins.Enabled) != 0 {
		t.Fatalf("empty selection lost on restart: %+v", got)
	}
	old, err := restarted.Revision(ctx, 7)
	if err != nil || old.Plugins.Enabled != nil || count(t, ctx, s, "store_config_revision") != 2 {
		t.Fatalf("legacy revision=%+v err=%v", old, err)
	}
}
