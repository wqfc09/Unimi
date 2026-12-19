package config_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/store"
)

func bootstrap() config.Bootstrap {
	return config.Bootstrap{Node: config.Node{ID: "node_test", Profile: "minimal", Listen: "unix"}}
}
func file(info string) string {
	return "[node]\nid='node_test'\nprofile='minimal'\nlisten='unix'\n[retention]\nlog_info='" + info + "'\n"
}
func setup(t *testing.T) (context.Context, *store.Store, *config.Manager, *int) {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "unimi.db"), "node_test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	applied := new(int)
	m, err := config.New(ctx, s, bootstrap(), func(config.Snapshot) { *applied++ }, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, s, m, applied
}
func count(t *testing.T, ctx context.Context, s *store.Store, table string) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestInvalidAndUnknownConfigNeverChangeState(t *testing.T) {
	ctx, s, m, applied := setup(t)
	before := m.Snapshot()
	for _, input := range []string{file("broken"), file("0d"), file("1h"), file("1ns"), file("30d") + "db_max='2GB'\n", file("30d") + "[backup]\n", file("30d") + "[backup]\nrepo='sftp:test'\n", file("30d") + "[plugin.test]\ntoken='fake-secret-value'\n", "[node]\nid='node_test'\nprofile='minimal'\nlisten='tailscale'\n", "[node]\nid='node_test'\nprofile='unknown'\nlisten='unix'\n", "[node]\nid='invalid'\nprofile='minimal'\nlisten='unix'\n"} {
		if _, err := config.Parse([]byte(input)); err == nil {
			t.Fatalf("invalid config accepted: %s", input)
		}
	}
	if _, err := m.Reload(ctx, config.Candidate{}); err == nil {
		t.Fatal("unchecked configuration accepted")
	}
	if !reflect.DeepEqual(m.Snapshot(), before) || *applied != 1 || count(t, ctx, s, "store_config_revision") != 1 || count(t, ctx, s, "outbox") != 0 {
		t.Fatal("invalid configuration changed state")
	}
	if _, err := config.Load(t.TempDir()); err == nil {
		t.Fatal("directory read failure hidden")
	}
	if _, err := config.Load(filepath.Join(t.TempDir(), "missing.toml")); err == nil {
		t.Fatal("missing explicit file hidden")
	}
	// 数据库不可写时，已校验的有效配置也不得改变内存和运行回调。
	s.DB().SetMaxOpenConns(1)
	if _, err := s.DB().ExecContext(ctx, `PRAGMA query_only=ON`); err != nil {
		t.Fatal(err)
	}
	valid, err := config.Parse([]byte(file("14d")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Reload(ctx, valid); err == nil {
		t.Fatal("read-only database accepted a new revision")
	}
	if !reflect.DeepEqual(m.Snapshot(), before) || *applied != 1 || count(t, ctx, s, "store_config_revision") != 1 || count(t, ctx, s, "outbox") != 0 {
		t.Fatal("database failure changed running state")
	}
	if _, err := s.DB().ExecContext(ctx, `PRAGMA query_only=OFF; CREATE TRIGGER test_reject_config_event BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT,'test event failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Reload(ctx, valid); err == nil {
		t.Fatal("event failure was hidden")
	}
	if !reflect.DeepEqual(m.Snapshot(), before) || *applied != 1 || count(t, ctx, s, "store_config_revision") != 1 || count(t, ctx, s, "outbox") != 0 {
		t.Fatal("event failure did not roll back the config revision")
	}
}

func TestReloadPersistsVersionEventAndSameCandidate(t *testing.T) {
	ctx, s, m, applied := setup(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(file("14d")), 0600); err != nil {
		t.Fatal(err)
	}
	candidate, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	report, err := m.Test(candidate)
	if err != nil || len(report.NeedsRestart) != 0 {
		t.Fatalf("test report=%+v err=%v", report, err)
	}
	if err := os.WriteFile(path, []byte("invalid = ["), 0600); err != nil {
		t.Fatal(err)
	}
	next, err := m.Reload(ctx, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if next.Version != 2 || next.Retention.LogInfo != 14*24*time.Hour || *applied != 2 {
		t.Fatalf("reload=%+v applies=%d", next, *applied)
	}
	snapshot := m.Snapshot()
	snapshot.Node.ID = "node_changed"
	if m.Snapshot().Node.ID != "node_test" {
		t.Fatal("snapshot was mutable")
	}
	old, err := m.Revision(ctx, 1)
	if err != nil || old.Retention.LogInfo != 30*24*time.Hour {
		t.Fatalf("old revision=%+v err=%v", old, err)
	}
	events, err := s.Pending(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Type != event.ConfigReloaded || events[0].Resource != "node_test" {
		t.Fatalf("reload event=%+v", events)
	}
	var data struct {
		Version int64 `json:"config_version"`
	}
	if err := json.Unmarshal(events[0].Data, &data); err != nil || data.Version != 2 {
		t.Fatalf("event data=%s err=%v", events[0].Data, err)
	}
	if _, err := m.Reload(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if count(t, ctx, s, "store_config_revision") != 2 || *applied != 2 {
		t.Fatal("unchanged config created another revision")
	}
	var dbPath string
	if err := s.DB().QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&dbPath); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(ctx, dbPath, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	var restored config.Snapshot
	restarted, err := config.New(ctx, reopened, bootstrap(), func(snapshot config.Snapshot) { restored = snapshot }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.Version() != 2 || !reflect.DeepEqual(restored, next) {
		t.Fatalf("restart config=%+v want=%+v", restored, next)
	}
	if count(t, ctx, reopened, "store_config_revision") != 2 || count(t, ctx, reopened, "outbox") != 1 {
		t.Fatal("restart created a new revision or event")
	}
}

func TestNodeChangesReportRestartAndRejectReload(t *testing.T) {
	ctx, s, m, applied := setup(t)
	for _, item := range []struct {
		field  string
		change func(*config.Values)
	}{{"node.profile", func(v *config.Values) { v.Node.Profile = "agent" }}} {
		v := m.Snapshot().Values
		item.change(&v)
		candidate, err := config.Checked(v)
		if err != nil {
			t.Fatal(err)
		}
		report, err := m.Test(candidate)
		if err != nil || strings.Join(report.NeedsRestart, ",") != item.field {
			t.Fatalf("restart report=%+v err=%v", report, err)
		}
		_, err = m.Reload(ctx, candidate)
		var standard *errs.Error
		if !errors.As(err, &standard) || standard.Code != errs.Precondition {
			t.Fatalf("restart reload=%v", err)
		}
	}
	if m.Version() != 1 || *applied != 1 || count(t, ctx, s, "store_config_revision") != 1 || count(t, ctx, s, "outbox") != 0 {
		t.Fatal("restart-only configuration changed state")
	}
	v := m.Snapshot().Values
	v.Node.ID = "node_other"
	differentNode, err := config.Checked(v)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []func() error{
		func() error { _, err := m.Test(differentNode); return err },
		func() error { _, err := m.Reload(ctx, differentNode); return err },
		func() error { _, err := m.ActivateStartup(ctx, differentNode); return err },
	} {
		var standard *errs.Error
		if err := check(); !errors.As(err, &standard) || standard.Code != errs.Precondition || standard.Reason != "node_identity_change_requires_new_home" {
			t.Fatalf("identity change did not require new Home: %v", err)
		}
	}
	v = m.Snapshot().Values
	v.Node.Profile = "agent"
	v.Retention.LogInfo = 14 * 24 * time.Hour
	startup, err := config.Checked(v)
	if err != nil {
		t.Fatal(err)
	}
	active, err := m.ActivateStartup(ctx, startup)
	if err != nil {
		t.Fatal(err)
	}
	if active.Node.Profile != "agent" || active.Retention.LogInfo != 14*24*time.Hour || active.Version != 2 || *applied != 2 || count(t, ctx, s, "outbox") != 1 {
		t.Fatalf("startup configuration was not activated: %+v", active)
	}
}

func TestReadableJSONAndBoundedFile(t *testing.T) {
	snapshot := config.Snapshot{Version: 7, Values: config.Values{Retention: config.Retention{LogInfo: 30 * 24 * time.Hour, LogWarn: 25 * time.Hour, LogError: 180 * 24 * time.Hour}}}
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var projected struct {
		Version   int64             `json:"config_version"`
		Retention map[string]string `json:"retention"`
	}
	if err := json.Unmarshal(data, &projected); err != nil {
		t.Fatal(err)
	}
	if projected.Version != 7 || projected.Retention["log_info"] != "30d" || projected.Retention["log_warn"] != "25h0m0s" || projected.Retention["log_error"] != "180d" {
		t.Fatalf("JSON projection=%s", data)
	}
	if strings.Contains(string(data), `"version":`) {
		t.Fatalf("obsolete version field=%s", data)
	}
	path := filepath.Join(t.TempDir(), "large.toml")
	content := file("30d")
	content += strings.Repeat(" ", (1<<20)-len(content))
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(path); err != nil {
		t.Fatalf("exact limit rejected: %v", err)
	}
	if err := os.WriteFile(path, []byte(content+" "), 0600); err != nil {
		t.Fatal(err)
	}
	var standard *errs.Error
	if _, err := config.Load(path); !errors.As(err, &standard) || standard.Code != errs.InvalidInput || standard.Reason != "config_file_too_large" {
		t.Fatalf("oversize file=%v", err)
	}
}
