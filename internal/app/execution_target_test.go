package app

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

func TestExecutionTargetWork(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("SSH 夹具需要 Node")
	}
	f, client, enable, _ := startCloudFixture(t, "/unused")
	status := nodeEntryLocal(t, f.a, nodeEntryRequest("env.status", struct{}{})).Data.(map[string]any)
	in := ExecutionTargetInput{Client: status["bindings"].([]any)[0].(map[string]any)["client"].(string), Bindings: []string{"foreign", "sibling", "sample"}, Path: "data.txt"}
	plan := func() executionPlan {
		t.Helper()
		result := nodeEntryLocal(t, f.a, nodeEntryRequest("local.execution_target", in))
		var p executionPlan
		if !decodeWorkspaceData(result.Data, &p) {
			t.Fatal("无效建议", result.Data)
		}
		raw, _ := json.Marshal(result.Data)
		for _, secret := range []string{f.workspace, "host.pub", "identity_file", "seed", "/unused", "private-repository", "native-secret"} {
			if strings.Contains(string(raw), secret) {
				t.Fatal("泄露路径、配置或正文")
			}
		}
		return p
	}
	if result := f.admin("local.execution_target", in); result.Err == nil {
		t.Fatal("浏览器越权")
	}
	p := plan()
	if p.Action != "result_only" || p.Tool != "work_run" || p.Binding != "sample" || len(p.Candidates) != 3 || p.Candidates[0].Reason != "binding_unavailable" || p.Candidates[1].Reason != "capability_missing" || p.Candidates[2].Bytes == nil || *p.Candidates[2].Bytes != 4 {
		t.Fatal(p)
	}
	call := func(tool string, args any) map[string]any {
		t.Helper()
		return requireMCPResult(t, mcpCall(t, client, tool, args)).Data.(map[string]any)
	}
	submit := map[string]any{"id": p.Binding, "command": "wc -c < data.txt", "idempotency_key": "target-read-1"}
	in.Work = call(p.Tool, submit)["work"].(string)
	claim := map[string]any{"id": p.Binding, "work": in.Work}
	if call("work_wait", claim)["state"] != "succeeded" {
		t.Fatal("原任务未完成")
	}
	output := call("work_attach", claim)["text"].(string)
	if strings.TrimSpace(output) != "4" {
		t.Fatal("未取得原节点处理结果")
	}
	syncReq := workSyncInput{Work: in.Work, Client: in.Client, Binding: p.Binding}
	got := nodeEntryLocal(t, f.a, nodeEntryRequest("local.work_sync", syncReq))
	var view workView
	if !decodeWorkspaceData(got.Data, &view) || view.Remote != "exited" || view.State != "succeeded" || view.Observation == nil || view.Observation.ExitCode == nil || *view.Observation.ExitCode != 0 || view.Observation.OutputBytes != len(output) {
		t.Fatal("远端进度", got)
	}
	if m := view.Observation.Mirror; m == nil || m.Uncertain || m.State != "succeeded" || len(m.Receipts) != 1 || m.Version != view.Version {
		t.Fatal("完成回执未同步", m)
	}
	if result := f.admin("local.work_sync", syncReq); result.Err == nil {
		t.Fatal("浏览器不应同步任务")
	}
	enable(false)
	if paused, err := Call(t.Context(), f.a, nodeEntryRequest("local.work_sync", syncReq)); err != nil || paused.Err == nil {
		t.Fatal("绑定暂停后仍然同步", err, paused)
	}
	if p = plan(); p.Action != "reconcile" || p.Binding != "sample" || p.Tool != "work_status" || p.State != "succeeded" {
		t.Fatal(p)
	}
	in.Bindings = []string{"sibling"}
	if p = plan(); p.Action != "blocked" || p.Binding != "" {
		t.Fatal("已有任务被改派", p)
	}
	in.Bindings = []string{"sample"}
	in.Work = ""
	if p = plan(); p.Action != "blocked" || p.Candidates[0].Reason != "binding_paused" {
		t.Fatal(p)
	}
	enable(true)
	in.Operation = "files_read"
	in.Bindings = []string{"sibling", "sample"}
	if p = plan(); p.Binding != "sibling" || len(p.Candidates) != 1 {
		t.Fatal("未按站主顺序选择或产生多余探测", p)
	}
	in.Operation = "work_run"
	in.Bindings = []string{"sample"}
	in.Snapshot, in.Workspace = "S-0001", "ws_remote"
	if p = plan(); p.Action != "blocked" || p.Binding != "" {
		t.Fatal("未登记的快照误用了实时文件", p)
	}
	db := nodeEntryDB(t, f.b)
	if _, err := db.Exec(`INSERT INTO res_snapshot(id,workspace,reason,created_op,created_at,source_revision,size) VALUES('S-0001','ws_remote','manual','op_fixture',1,'r1',1024);
	INSERT INTO res_snapshot_location(workspace,snapshot,location,state,native_id,verified_at,updated_at) VALUES('ws_remote','S-0001','private-repository','verified','native-secret',1,1)`); err != nil {
		t.Fatal(err)
	}
	if p = plan(); p.Action != "restore_required" || p.Binding != "sample" || p.Tool != "" || p.Candidates[0].Bytes == nil || *p.Candidates[0].Bytes != 1024 {
		t.Fatal("未正确定位快照", p)
	}
	in.Snapshot = ""
	f.allow(t)
	if p = plan(); p.Action != "blocked" || p.Candidates[0].Reason != "access_denied" {
		t.Fatal(p)
	}
}
