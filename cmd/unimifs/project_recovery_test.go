//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/unimifs/ledger"
	"github.com/wqfc09/unimi/unimifs/view"
)

func TestProjectRecoveryPoint(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	root, source := dir+"/active", dir+"/src"
	runCmd := func(args ...string) map[string]any {
		t.Helper()
		out := new(bytes.Buffer)
		if err := run(ctx, append([]string{"project"}, args...), out); err != nil {
			t.Fatal(args, err)
		}
		var result map[string]any
		if err := json.Unmarshal(out.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source+"/data", []byte("v0"), 0600); err != nil {
		t.Fatal(err)
	}
	initial := runCmd("init", "-root", root, "-kind", "plain", "-source", source)
	task := runCmd("fork", "-root", root, "-session", "root_A", "-executor", "child_B")
	if err := os.WriteFile(task["Directory"].(string)+"/data", []byte("draft"), 0600); err != nil {
		t.Fatal(err)
	}
	branch := []string{"-branch", task["ID"].(string), "-session", "root_A", "-executor", "child_B"}
	draft := runCmd(append([]string{"checkpoint", "-root", root}, branch...)...)
	point, standby := dir+"/safe", dir+"/standby"
	runCmd("backup", "-root", root, "-dest", point)
	for _, args := range [][]string{{"restore", "-root", root, "-version", initial["Head"].(string)}, {"backup", "-root", root}, {"recover", "-root", point}} {
		if err := run(ctx, append(append([]string{"project"}, args...), "-dest", source+"/new"), new(bytes.Buffer)); err == nil {
			t.Fatal("允许写回源目录", args)
		}
		if _, err := os.Stat(source + "/new"); !os.IsNotExist(err) {
			t.Fatal("源目录产生副作用")
		}
	}
	if err := os.Rename(root, root+".offline"); err != nil {
		t.Fatal(err)
	}
	runCmd("recover", "-root", point, "-dest", standby)
	if head := runCmd("head", "-root", standby); head["Head"] != initial["Head"] {
		t.Fatal(head)
	}
	if got := runCmd("events", "-root", standby); got["Origin"] == initial["Origin"] {
		t.Fatal("沿用故障主机来源")
	}
	if err := run(ctx, append([]string{"project", "checkpoint", "-root", standby}, branch...), new(bytes.Buffer)); !errors.Is(err, ledger.ErrDenied) {
		t.Fatalf("旧线程被重用: %v", err)
	}
	runCmd("restore", "-root", standby, "-version", draft["Head"].(string), "-dest", dir+"/restored")
	if data, err := os.ReadFile(dir + "/restored/data"); err != nil || string(data) != "draft" {
		t.Fatal(err, string(data))
	}
	if err := os.Remove(filepath.Join(point, "versions", draft["Head"].(string), "data")); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"project", "recover", "-root", point, "-dest", dir + "/partial"}, new(bytes.Buffer)); err == nil {
		t.Fatal("缺少版本仍恢复")
	}
	if _, err := os.Stat(dir + "/partial"); !os.IsNotExist(err) {
		t.Fatal("失败恢复留下可用目录")
	}
	db, err := projectDB(point, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("DELETE FROM revision WHERE id=?", draft["Head"]); err != nil {
		t.Fatal(err)
	}
	if err = run(ctx, []string{"project", "recover", "-root", point, "-dest", dir + "/partial"}, new(bytes.Buffer)); err == nil {
		t.Fatal("分支引用的整个草稿记录缺失时仍恢复成功")
	}
}

func TestProjectObserveAndReplay(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src := dir + "/src"
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	b := ledger.Binding{Principal: "u", Session: "root", Executor: "parent"}
	newStore := func(name string) *ledger.Store {
		root := dir + "/" + name
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", root+"/ledger.db")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		s, err := ledger.Init(ctx, db, root, src, view.Spec{Kind: "plain"}, b)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s, up := newStore("a"), newStore("b")
	child := ledger.Binding{Principal: "u", Session: "root", Executor: "child", Work: "w", Attempt: "a"}
	work, err := s.Fork(ctx, b, child)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(work.Directory+"/edited", []byte("v"), 0600); err != nil {
		t.Fatal(err)
	}
	observeCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- s.Observe(observeCtx, child, work.ID, 20*time.Millisecond) }()
	limit := time.Now().Add(5 * time.Second)
	for {
		current, err := s.Head(ctx, child, work.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.Head != work.Head {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("没有捕获离线修改")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	events, err := s.Since(ctx, b, 0)
	if err != nil || len(events) != 3 {
		t.Fatal(events, err)
	}
	if events[2].Event.Actor != child || events[2].Event.Paths[0] != "edited" {
		t.Fatal(events[2])
	}
	if _, err := up.Receive(ctx, b, s.Origin(), events[1:]); err == nil {
		t.Fatal("接收缺号记录")
	}
	for _, part := range [][]ledger.Entry{events[:1], events, events[1:]} {
		if _, err = up.Receive(ctx, b, s.Origin(), part); err != nil {
			t.Fatal(err)
		}
	}
	if seq, err := up.Receive(ctx, b, s.Origin(), nil); seq != 3 || err != nil {
		t.Fatal(seq, err)
	}
	events[1].Event.Actor.Executor = "other"
	if _, err = up.Receive(ctx, b, s.Origin(), events); !errors.Is(err, ledger.ErrChanged) {
		t.Fatal("重复编号篡改", err)
	}
	if err = os.Rename(work.Directory, work.Directory+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(work.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	head, err := s.Head(ctx, child, work.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Checkpoint(ctx, child, head); err == nil {
		t.Fatal("根目录替换被记录成删除")
	}
}
