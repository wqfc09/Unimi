package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/op"
)

func TestDrainTimeoutStillStopsExecution(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "unimi-stop-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	workspace := filepath.Join(root, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	result := make(chan error, 1)
	returned := false
	go func() { result <- Serve(ctx, home, "node_test", workspace, false) }()
	defer func() {
		if returned {
			return
		}
		stop()
		select {
		case <-result:
		case <-time.After(12 * time.Second):
			t.Error("cleanup did not finish")
		}
	}()
	ready := time.Now().Add(5 * time.Second)
	for {
		r, err := Call(context.Background(), home, op.Request{Name: "hub.overview"})
		if err == nil && r.Err == nil {
			break
		}
		if time.Now().After(ready) {
			t.Fatal("service not ready", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	raw, _ := json.Marshal(map[string]any{"argv": []string{"/bin/sh", "-c", "echo $$ > worker.pid; exec /bin/sleep 60"}})
	started, err := Call(context.Background(), home, op.Request{Name: "exec.run", Args: raw, IdempotencyKey: "shutdown-test"})
	if err != nil || started.Err != nil {
		t.Fatalf("start: %+v %v", started, err)
	}
	workID := started.Data.(map[string]any)["work"].(string)
	var pid int
	for {
		data, err := os.ReadFile(filepath.Join(workspace, "worker.pid"))
		if err == nil {
			pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
			if err == nil {
				break
			}
		}
		if time.Now().After(ready) {
			t.Fatal("worker did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 只清理本测试刚创建的进程组，确保断言失败时不留下sleep。
	defer func() { _ = syscall.Kill(-pid, syscall.SIGKILL) }()
	waitArgs, _ := json.Marshal(map[string]any{"work": workID, "timeout": 60})
	waiter := make(chan struct{})
	go func() {
		defer close(waiter)
		_, _ = Call(context.Background(), home, op.Request{Name: "work.wait", Args: waitArgs})
	}()
	db, err := sql.Open("sqlite", filepath.Join(home, "state", "unimi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for {
		var n int
		err := db.QueryRow(`SELECT count(*) FROM op_log WHERE name='work.wait' AND ended_at IS NULL`).Scan(&n)
		if err == nil && n == 1 {
			break
		}
		if time.Now().After(ready) {
			t.Fatal("wait request did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	select {
	case err := <-result:
		returned = true
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("service did not clean up within bounded shutdown")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("worker still exists after shutdown: %v", err)
	}
	select {
	case <-waiter:
	case <-time.After(time.Second):
		t.Fatal("request not closed")
	}
}

func TestRestartUsesStoredIdentityWhenUnspecified(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "unimi-identity-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	for _, node := range []string{"node_custom", ""} {
		ctx, stop := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- Serve(ctx, home, node, "", false) }()
		var result op.Result
		var requestErr error
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			result, requestErr = Call(context.Background(), home, op.Request{Name: "hub.overview"})
			if requestErr == nil && result.Err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("shutdown timed out")
		}
		if requestErr != nil || result.Err != nil {
			t.Fatalf("restart failed: %+v %v", result, requestErr)
		}
		if result.Data.(map[string]any)["node"] != "node_custom" {
			t.Fatalf("stored identity was replaced: %+v", result.Data)
		}
	}
	if err := Serve(context.Background(), home, "node_wrong", "", false); err == nil {
		t.Fatal("explicit conflicting identity accepted")
	}
}
