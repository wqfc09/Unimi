//go:build !windows

package unimissh

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJobCancelAndMissing(t *testing.T) {
	dir := t.TempDir()
	cfg, ctx, stop := loopback(t, ServerConfig{Root: dir, Exec: true})
	defer stop()
	token := strings.Repeat("a", 64)
	if _, err := cfg.FollowJob(ctx, token, "", 0, nil); !errors.Is(err, ErrJobMissing) {
		t.Fatal("accepted missing token", err)
	}
	watch, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := cfg.FollowJob(watch, token, "sleep 12 & echo $! >pid; wait", 0, nil); done <- err }()
	pid := foregroundPID(t, dir)
	view, err := cfg.ObserveJob(ctx, token)
	if err != nil || view.ExitCode != nil {
		t.Fatal("状态查询影响运行中的命令", view, err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	waitStopped(t, pid)
	result, err := cfg.FollowJob(ctx, token, "", 0, nil)
	if err != nil || result.ExitCode != 137 {
		t.Fatal(result, err)
	}
}

func TestJobReceiptAfterLostResponse(t *testing.T) {
	dir := t.TempDir()
	cfg, ctx, stop := loopback(t, ServerConfig{Root: dir, Exec: true})
	defer stop()
	token := strings.Repeat("b", 64)
	stream, err := cfg.openSubsystem(ctx, jobSubsystem)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err = json.NewEncoder(stream).Encode(jobRequest{Action: "start", Token: token, Command: "echo once >>marker; printf hello; sleep .25; printf tail >&2; exit 9"}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(dir, "marker")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stream.Close()
	var buf strings.Builder
	result, err := cfg.FollowJob(ctx, token, "", 0, &buf)
	if err != nil || result.ExitCode != 9 || result.Stdout != "hello" || result.Stderr != "tail" || buf.String() != "hellotail" {
		t.Fatal(result, err, buf.String())
	}
	buf.Reset()
	if _, err = cfg.FollowJob(ctx, token, "", 5, &buf); err != nil || buf.String() != "tail" {
		t.Fatal(buf.String(), err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "marker")); err != nil || string(data) != "once\n" {
		t.Fatal("duplicate start", err)
	}
}

func TestJobMirrorReadOnlyAndMonotonic(t *testing.T) {
	dir := t.TempDir()
	cfg, ctx, stop := loopback(t, ServerConfig{Root: dir, Exec: true})
	defer stop()
	token := strings.Repeat("d", 64)
	start := JobMirror{Version: 3, State: "running", PlanDigest: strings.Repeat("e", 64), Steps: 2, Uncertain: true, Receipts: []string{strings.Repeat("a", 64)}}
	if _, err := cfg.SyncJob(ctx, token, &start); !errors.Is(err, ErrJobMissing) {
		t.Fatal("镜像不应启动命令", err)
	}
	result, err := cfg.FollowMirroredJob(ctx, token, "echo once >> marker", 0, nil, &start)
	if err != nil || result.ExitCode != 0 {
		t.Fatal(err)
	}
	first, err := cfg.ObserveJob(ctx, token)
	if err != nil || first.Mirror == nil || first.Mirror.PlanDigest != start.PlanDigest || len(first.Mirror.Receipts) != 1 {
		t.Fatal("执行端未保留首个检查点", err)
	}
	next := start
	next.Uncertain = false
	next.Receipts = []string{start.Receipts[0], strings.Repeat("b", 64)}
	if _, err = cfg.SyncJob(ctx, token, &next); err != nil {
		t.Fatal(err)
	}
	changed := next
	changed.Version++
	changed.Receipts = []string{strings.Repeat("f", 64), next.Receipts[1]}
	stale := next
	stale.Version--
	for _, invalid := range []*JobMirror{&start, &changed, &stale} {
		if _, err = cfg.SyncJob(ctx, token, invalid); err == nil {
			t.Fatal("不允许缩短、改写或回退已确认记录")
		}
	}
	last, err := cfg.ObserveJob(ctx, token)
	if err != nil || last.Mirror == nil || last.Mirror.Uncertain || len(last.Mirror.Receipts) != 2 {
		t.Fatal("回执被旧版本覆盖", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "marker")); err != nil || string(data) != "once\n" {
		t.Fatal("镜像触发了重复执行", err)
	}
}
