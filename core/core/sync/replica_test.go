package sync

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/core/store"
)

func TestSummaryAndPullReadLocalFacts(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, data := range []string{`{"stage":"one"}`, `{"stage":"two"}`} {
		if err := s.Emit(ctx, event.Event{Type: event.WorkProgress, Resource: "work_fixture", Data: []byte(data)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Emit(ctx, event.Event{Type: event.NodeStateChanged, Resource: "node_local", Data: []byte(`{"state":"trusted"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES('node_peer','peer','peer','ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=','minimal','linux',0,'trusted',?)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO sync_peer(peer,mode,last_summary_at,last_seen_at,stale) VALUES('node_peer','linked',?,?,0)`, time.Now().UnixMilli(), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	r, err := New(s.DB(), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	summary, err := r.Summary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Node != "node_local" || summary.Versions["work_fixture"] != 2 || summary.PeersHealth["node_peer"].State != "linked" {
		t.Fatalf("摘要不完整: %+v", summary)
	}
	scoped, err := r.Summary(ctx, []string{"node_local"})
	if err != nil || len(scoped.PeersHealth) != 0 || scoped.Versions["node_local"] != 1 {
		t.Fatalf("资源摘要泄露或缺失: %+v %v", scoped, err)
	}
	items, err := r.Pull(ctx, envelope.Pull{ResourceIDs: []string{"work_fixture"}, Since: map[string]int64{"work_fixture": 1}}, 10)
	if err != nil || len(items) != 1 || items[0].Seq != 2 || string(items[0].Data) != `{"stage":"two"}` {
		t.Fatalf("补拉错误: %+v %v", items, err)
	}
	if _, err := r.Pull(ctx, envelope.Pull{ResourceIDs: []string{"work_fixture"}}, 0); err == nil {
		t.Fatal("无效补拉上限未拒绝")
	}
	needs, err := r.NeedsResync(ctx, "work_fixture", 0)
	if err != nil || needs {
		t.Fatalf("保留窗口内不应重同步: needs=%v err=%v", needs, err)
	}
	if _, err := s.DB().ExecContext(ctx, `DELETE FROM outbox WHERE resource='work_fixture' AND seq=1`); err != nil {
		t.Fatal(err)
	}
	needs, err = r.NeedsResync(ctx, "work_fixture", 0)
	if err != nil || !needs {
		t.Fatalf("缺失序号未触发重同步: needs=%v err=%v", needs, err)
	}
	if needs, err = r.NeedsResync(ctx, "work_fixture", 1); err != nil || needs {
		t.Fatalf("从保留首项开始不应重同步: needs=%v err=%v", needs, err)
	}
	if _, err := r.NeedsResync(ctx, "work_fixture", -1); err == nil {
		t.Fatal("负数重同步序号未拒绝")
	}
	if _, err := r.NeedsResync(ctx, "missing", 0); err == nil {
		t.Fatal("未知资源未拒绝重同步")
	}
}

func TestRefreshStaleAndClockWarning(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, peer := range []string{"node_idle", "node_linked"} {
		if _, err := s.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES(?,? ,?,'ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=','minimal','linux',0,'trusted',?)`, peer, peer, peer, time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	now := time.UnixMilli(2_000_000_000).UTC()
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO sync_peer(peer,mode,last_seen_at,stale) VALUES('node_idle','idle',?,0),('node_linked','linked',?,0)`, now.Add(-IdleStaleAfter-time.Second).UnixMilli(), now.Add(-LinkedStaleAfter-time.Second).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	r, err := New(s.DB(), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	changed, err := r.RefreshStale(ctx, now)
	if err != nil || changed != 2 {
		t.Fatalf("过期标记错误: changed=%d err=%v", changed, err)
	}
	if !ClockSkewWarning(31*time.Second) || !ClockSkewWarning(-31*time.Second) || ClockSkewWarning(30*time.Second) {
		t.Fatal("时钟偏差阈值错误")
	}
	summary, err := r.Summary(ctx)
	if err != nil || summary.PeersHealth["node_idle"].State != "stale" || summary.PeersHealth["node_linked"].State != "stale" {
		t.Fatalf("过期摘要错误: %+v %v", summary, err)
	}
	if err := r.MarkPeerSeen(ctx, "node_idle", now); err != nil {
		t.Fatal(err)
	}
	summary, err = r.Summary(ctx)
	if err != nil || summary.PeersHealth["node_idle"].State != "idle" || !summary.PeersHealth["node_idle"].LastSeen.Equal(now) {
		t.Fatalf("节点心跳未恢复: %+v %v", summary, err)
	}
	observed := now.Add(time.Second)
	if err := r.MarkSummarySeen(ctx, "node_idle", observed); err != nil {
		t.Fatal(err)
	}
	var lastSummary, lastSeen int64
	if err := s.DB().QueryRowContext(ctx, `SELECT last_summary_at,last_seen_at FROM sync_peer WHERE peer='node_idle'`).Scan(&lastSummary, &lastSeen); err != nil {
		t.Fatal(err)
	}
	if lastSummary != observed.UnixMilli() || lastSeen != observed.UnixMilli() {
		t.Fatalf("摘要时间未更新: summary=%d seen=%d want=%d", lastSummary, lastSeen, observed.UnixMilli())
	}
	if err := r.MarkPeerSeen(ctx, "node_missing", now); err == nil {
		t.Fatal("未登记节点未拒绝")
	}
	if err := r.MarkSummarySeen(ctx, "node_missing", now); err == nil {
		t.Fatal("未登记节点未拒绝摘要")
	}
}

func TestRecordClockCheckWritesLocalNodeFact(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES('node_peer','peer','peer','ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=','minimal','linux',0,'trusted',?)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	r, err := New(s.DB(), "node_local")
	if err != nil {
		t.Fatal(err)
	}
	checkedAt := time.UnixMilli(2_000_000_123).UTC()
	if err := r.RecordClockCheck(ctx, "node_peer", -31*time.Second, checkedAt); err != nil {
		t.Fatal(err)
	}
	var skew, checked int64
	if err := s.DB().QueryRowContext(ctx, `SELECT clock_skew_ms,clock_checked_at FROM res_node WHERE id='node_peer'`).Scan(&skew, &checked); err != nil {
		t.Fatal(err)
	}
	if skew != -31_000 || checked != checkedAt.UnixMilli() {
		t.Fatalf("时钟事实未写入: skew=%d checked_at=%d", skew, checked)
	}
	if err := r.RecordClockCheck(ctx, "node_missing", 0, checkedAt); err == nil {
		t.Fatal("未登记节点未拒绝时钟事实")
	}
}
