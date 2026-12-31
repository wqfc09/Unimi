package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/resource"
	"github.com/wqfc09/unimi/core/core/store"
)

func TestLANHomeRestartAndRebuild(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	type identity struct{ owner, client, public, token string }
	open := func(node string, previous identity) identity {
		t.Helper()
		home := filepath.Join(root, node)
		state, err := store.Open(ctx, filepath.Join(home, "state", "unimi.db"), node)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := state.Close(); err != nil {
				t.Fatal(err)
			}
		}()
		if _, err := resource.New(ctx, state, home, node, "minimal", "", nil); err != nil {
			t.Fatal(err)
		}
		local, err := NewLocalAuthenticator(ctx, state, node)
		if err != nil {
			t.Fatal(err)
		}
		p, err := local.authenticate(ctx)
		if err != nil || !p.Access.Owner {
			t.Fatalf("owner bootstrap failed: %v", err)
		}
		got := identity{owner: p.ID, client: p.Client, token: previous.token}
		if err := state.DB().QueryRow(`SELECT pubkey FROM res_node WHERE is_self=1 AND id=?`, node).Scan(&got.public); err != nil || got.public == "" {
			t.Fatalf("missing node identity: %v", err)
		}
		tokens := authz.NewTokens(state, node)
		if previous.token != "" {
			bound, err := tokens.Authenticate(ctx, previous.token)
			if p.ID == previous.owner {
				if err != nil || bound.ID != p.ID || got != previous {
					t.Fatalf("%s restart lost owner, client, key or grant: %v", node, err)
				}
			} else if err == nil || errs.Normalize(err).Code != errs.PermissionDenied {
				t.Fatalf("%s rebuilt database accepted old grant: %v", node, err)
			}
			return got
		}
		key, err := tokens.Issue(authz.WithPrincipal(ctx, p), authz.TokenIssueOptions{
			Label: "test", ExpiresAt: time.Now().Add(time.Hour),
			Scopes: []authz.TokenScope{{Node: node, Risk: []op.Risk{op.RiskRead}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		got.token = key.Key
		return got
	}
	a, b := open("node_a", identity{}), open("node_b", identity{})
	open("node_a", a)
	// 只移开已关闭的临时 A 库，保留同目录的节点私钥和 B 的整个 Home。
	db := filepath.Join(root, "node_a", "state", "unimi.db")
	if err := os.Rename(db, db+".old"); err != nil {
		t.Fatal(err)
	}
	after := open("node_a", a)
	if after.owner == a.owner || after.client == a.client || after.public != a.public {
		t.Fatal("database rebuild must preserve only the on-disk node key")
	}
	if open("node_b", b) != b {
		t.Fatal("rebuilding A affected B")
	}
}

func TestLANSQLiteWriteSample(t *testing.T) {
	const total = 512
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{ID: string(ids.NewPrincipal())})
	for _, writers := range []int{1, 4} {
		state, err := store.Open(ctx, filepath.Join(t.TempDir(), "unimi.db"), "node_sample")
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		latency := make([]time.Duration, total)
		var wg sync.WaitGroup
		start := time.Now()
		for i := range writers {
			wg.Go(func() {
				for j := i; j < total; j += writers {
					before := time.Now()
					err := authz.Audit(ctx, state.DB(), ids.NewOp(), "project.read", op.RiskRead, "allowed", "")
					if err != nil {
						t.Error(err)
						return
					}
					latency[j] = time.Since(before)
				}
			})
		}
		wg.Wait()
		elapsed := time.Since(start)
		var rows int
		if err := state.DB().QueryRow(`SELECT count(*) FROM audit`).Scan(&rows); err != nil || rows != total {
			t.Fatalf("committed %d of %d: %v", rows, total, err)
		}
		slices.Sort(latency)
		t.Logf("writers=%d rows=%d elapsed=%s rows/s=%.0f p95=%s max=%s", writers, rows, elapsed, total/elapsed.Seconds(), latency[(95*total+99)/100-1], latency[total-1])
	}
}
