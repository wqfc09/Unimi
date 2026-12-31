//go:build darwin || linux

package app

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/internal/unimissh"
)

// 仅由隔离验收驱动启动。两个进程各自生成密钥，配对材料只通过专用管道传递。
func TestWorkPairAcceptance(t *testing.T) {
	side := os.Getenv("UNIMI_WORK_PAIR_SIDE")
	if side == "" {
		t.Skip("仅独立双节点实验")
	}
	if side != "hk" && side != "rn" {
		t.Fatal("未知实验角色")
	}
	pipe := os.NewFile(3, "control")
	if pipe == nil {
		t.Fatal("缺少验收控制管道")
	}
	defer pipe.Close()
	enc, dec := json.NewEncoder(pipe), json.NewDecoder(os.Stdin)
	send := func(v any) {
		t.Helper()
		if enc.Encode(v) != nil {
			t.Fatal("发送阶段失败")
		}
	}
	receive := func() string {
		t.Helper()
		var v string
		if dec.Decode(&v) != nil {
			t.Fatal("对方中断")
		}
		return v
	}
	root, err := os.MkdirTemp("/tmp", "uni-work-pair-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	home, project := filepath.Join(root, "home"), filepath.Join(root, "project")
	for _, dir := range []string{home, project} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path string, body []byte) {
		t.Helper()
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	writeTerminalKeys(t, root)
	const addr = "127.0.0.1:28471"
	ctx := t.Context()
	if side == "rn" {
		send(read(filepath.Join(root, "host.pub")))
		write(filepath.Join(root, "owner.pub"), []byte(receive()))
		if _, err := Join(ctx, home, "node_rn", receive()); err != nil {
			t.Fatal("配对失败")
		}
		write(filepath.Join(home, "config.toml"), []byte("[node]\nid='node_rn'\nprofile='minimal'\nlisten='unix'\n[plugins]\nenabled=['files']\n[[peers]]\nnode='node_hk'\nroute='direct'\nurl='wss://"+addr+"/node'\nkeep_connected=true\n"))
		nodeEntryService(t, home, "node_rn", project, ServeOptions{SSHFrom: []string{"node_hk"}})
		payload := make([]byte, 1<<20)
		if _, err := rand.Read(payload); err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(project, "sample"), payload)
		req := nodeEntryRequest("workspace.register", map[string]any{"workspace": "ws_traffic", "label": "Traffic", "kind": "plain", "node": "node_rn", "path": ".", "path_name": "traffic"})
		req.IdempotencyKey = "register"
		nodeEntryLocal(t, home, req)
		nodeEntryLocal(t, home, nodeEntryRequest("authz.delegation.set", map[string]any{"delegate_node": "node_hk", "principal": receive(), "workspace": "ws_traffic", "allow": []string{"read"}}))
		ln, err := net.Listen("unix", filepath.Join(home, "run", "unimissh.sock"))
		if err != nil {
			t.Fatal(err)
		}
		live, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		cfg := unimissh.ServerConfig{Root: project, HostKeyFile: root + "/host", AuthorizedKeyFile: root + "/owner.pub", User: "owner", Exec: true, WorkTimeout: 60 * time.Second}
		go func() { done <- cfg.Serve(live, ln) }()
		defer func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		send("ready")
		if receive() != "release" {
			t.Fatal("未确认入口停止")
		}
		write(filepath.Join(project, "release"), nil)
		for deadline := time.Now().Add(6 * time.Second); ; {
			if _, err := os.Stat(filepath.Join(project, "completed")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("源节点未完成")
			}
			time.Sleep(50 * time.Millisecond)
		}
		send("completed")
		if receive() != "verify" || read(filepath.Join(project, "marker")) != "once\n" {
			t.Fatal("命令执行次数不符")
		}
		send("once")
		return
	}
	send(read(filepath.Join(root, "owner.pub")))
	write(filepath.Join(root, "host.pub"), []byte(receive()))
	initial := nodeEntryService(t, home, "node_hk", project, ServeOptions{})
	principal := nodeEntryLocal(t, home, op.Request{Name: "hub.overview"}).Data.(map[string]any)["principal"]
	key, err := IssueClientKey(ctx, home, authz.TokenIssueOptions{Label: "lab", RunProfile: "default", ExpiresAt: time.Now().Add(5 * time.Minute), Scopes: []authz.TokenScope{{Node: "node_hk", Risk: []op.Risk{op.RiskRead, op.RiskWrite, op.RiskExec}}}})
	if err != nil {
		t.Fatal("测试客户端未创建")
	}
	initial()
	config := fmt.Sprintf(`[node]
id="node_hk"
profile="minimal"
listen="unix"
[plugins]
enabled=["files","cloud-env"]
[[peers]]
node="node_rn"
route="reverse"
[[plugin.cloud-env.bindings]]
id="traffic"
node="node_rn"
client=%q
workspace="ws_traffic"
ssh_user="owner"
identity_file=%q
host_public_key_file=%q
`, key.Client.ID, root+"/owner", root+"/host.pub")
	write(home+"/config.toml", []byte(config))
	face := &clientFaceFixture{home: home, address: pairingAddress(t)}
	var session *mcp.ClientSession
	start := func() func() {
		stop := nodeEntryService(t, home, "node_hk", project, ServeOptions{PeerListen: addr, ClientListen: face.address, SSHTo: []string{"node_rn"}})
		cookie := face.login(t)
		body, _ := json.Marshal(nodeEntryRequest("env.set", map[string]any{"id": "traffic", "enabled": true}))
		if _, res, _ := face.do(t, http.MethodPost, "/api/invoke", body, cookie, nil); res.Err != nil {
			t.Fatal("测试绑定不可用")
		}
		session = (&mcpFixture{address: face.address}).connect(t, key.Key, "2026-07-28")
		return stop
	}
	stop := start()
	invite, err := Invite(ctx, home, "pair", "https://"+addr+"/pair", time.Minute)
	if err != nil {
		t.Fatal("无法生成测试邀请")
	}
	send(invite)
	send(principal)
	if receive() != "ready" {
		t.Fatal("执行节点未就绪")
	}
	choose := func() {
		t.Helper()
		in := ExecutionTargetInput{Client: key.Client.ID, Bindings: []string{"traffic"}, Path: "sample"}
		for deadline := time.Now().Add(12 * time.Second); ; {
			res := nodeEntryLocal(t, home, nodeEntryRequest("local.execution_target", in))
			var p executionPlan
			if decodeWorkspaceData(res.Data, &p) && p.Action == "result_only" && p.Binding == "traffic" && len(p.Candidates) == 1 && p.Candidates[0].Bytes != nil && *p.Candidates[0].Bytes == 1<<20 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("流量节点建议未就绪", p.Action, p.Candidates)
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	choose()
	call := func(tool string, args any) map[string]any {
		t.Helper()
		return requireMCPResult(t, mcpCall(t, session, tool, args)).Data.(map[string]any)
	}
	step := func(command string) any {
		return map[string]any{"tool": "ssh_exec", "args": map[string]string{"command": command}}
	}
	id := call("work_batchrun", map[string]any{"id": "traffic", "idempotency_key": "work-pair", "steps": []any{
		step("printf start-"),
		step("echo once >> marker; printf wait-; until test -e release; do sleep .1; done; wc -c < sample | tr -d '[:space:]'; touch completed"),
		step("printf -- -done"),
	}})["work"].(string)
	claim := map[string]any{"id": "traffic", "work": id}
	syncView := func() workView {
		t.Helper()
		res := nodeEntryLocal(t, home, nodeEntryRequest("local.work_sync", workSyncInput{Client: key.Client.ID, Work: id, Binding: "traffic"}))
		var view workView
		if !decodeWorkspaceData(res.Data, &view) || view.Observation == nil || view.Observation.Mirror == nil {
			t.Fatal("缺少执行端镜像")
		}
		return view
	}
	for deadline := time.Now().Add(25 * time.Second); call("work_attach", claim)["text"] != "start-wait-"; {
		if time.Now().After(deadline) {
			t.Fatal("未启动第二步")
		}
		time.Sleep(250 * time.Millisecond)
	}
	view := syncView()
	if view.Step != 2 || view.Remote != "running" || len(view.Observation.Mirror.Receipts) != 1 || !view.Observation.Mirror.Uncertain {
		t.Fatal("活动检查点不符")
	}
	stop()
	send("release")
	if receive() != "completed" {
		t.Fatal("未收到完成信号")
	}
	start()
	choose()
	detached := syncView()
	if detached.State != "unknown" || detached.Remote != "exited" || len(detached.Observation.Mirror.Receipts) != 1 {
		t.Fatal("重启对账不符", detached.State, detached.Remote)
	}
	if call("work_resume", claim)["id"] != id || call("work_wait", claim)["state"] != "succeeded" {
		t.Fatal("原任务未完成")
	}
	output := call("work_attach", claim)["text"]
	if output != "start-wait-1048576-done" {
		t.Fatal("输出游标错误")
	}
	final := syncView()
	if final.State != "succeeded" || len(final.Observation.Mirror.Receipts) != 3 || final.Observation.Mirror.Uncertain {
		t.Fatal("终态检查点不符")
	}
	send("verify")
}
