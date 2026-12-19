package obs

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/store"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogRedactionAndRetention(t *testing.T) {
	dir := t.TempDir()
	l, err := OpenLog(dir, []string{"example-sensitive-value"})
	if err != nil {
		t.Fatal(err)
	}
	l.Logger().Info("request", "authorization", "Bearer hidden", "detail", "example-sensitive-value")
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, time.Now().UTC().Format("2006-01-02")+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "hidden") || strings.Contains(string(data), "example-sensitive-value") {
		t.Fatal("credential leaked")
	}
	now := time.Now().UTC()
	old := now.AddDate(0, 0, -40)
	path := filepath.Join(dir, old.Format("2006-01-02")+".jsonl")
	var lines []byte
	for _, level := range []string{"INFO", "WARN", "ERROR"} {
		b, err := json.Marshal(map[string]any{"time": old, "level": level, "msg": "old"})
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, b...)
		lines = append(lines, '\n')
	}
	if err := os.WriteFile(path, lines, 0600); err != nil {
		t.Fatal(err)
	}
	if err := l.Prune(now); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "INFO") || !strings.Contains(string(data), "WARN") || !strings.Contains(string(data), "ERROR") {
		t.Fatalf("retained=%s", data)
	}
}

func TestCauseIsLoggedButSecretIsRedacted(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	state, err := store.Open(ctx, filepath.Join(dir, "state.db"), "node_test")
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	log, err := OpenLog(filepath.Join(dir, "logs"), []string{"fixture-secret"})
	if err != nil {
		t.Fatal(err)
	}
	recorder := New(state.DB(), log.Logger())
	ctx, err = recorder.Begin(ctx, Meta{Op: ids.NewOp(), Node: "node_test", Name: "test.failure", Entry: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	failure := errs.Normalize(errors.New("upstream failed: fixture-secret"))
	if err := recorder.End(ctx, failure); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "logs", time.Now().UTC().Format("2006-01-02")+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "upstream failed") || strings.Contains(string(data), "fixture-secret") {
		t.Fatalf("invalid diagnostic redaction: %s", data)
	}
	public, err := json.Marshal(failure.Project())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(public), "upstream failed") {
		t.Fatal("cause exposed in public projection")
	}
}

func TestStartupDoesNotPruneBeforeConfiguredRetention(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	old := now.AddDate(0, 0, -40)
	path := filepath.Join(dir, old.Format("2006-01-02")+".jsonl")
	raw, err := json.Marshal(map[string]any{"time": old, "level": "INFO", "msg": "retained by configuration"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	log, err := OpenLog(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	log.SetRetention(90*24*time.Hour, 90*24*time.Hour, 180*24*time.Hour)
	if err := log.Prune(now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("startup used defaults before loading configured retention: %v", err)
	}
}
