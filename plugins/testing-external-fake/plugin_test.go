package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestJSONRPCInvokeCancelAndRestartReconcile(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("运行外部假插件需要 python3：%v", err)
	}
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位外部假插件脚本")
	}
	script := filepath.Join(filepath.Dir(source), "plugin.py")
	stateFile := filepath.Join(t.TempDir(), "state.json")
	first := runPlugin(t, python, script, []map[string]any{
		handshakeRequest(stateFile, 1),
		{"jsonrpc": "2.0", "id": 2, "method": "invoke", "params": map[string]any{"op": "op_alpha", "name": "fake.echo", "args": map[string]any{"message": "hello"}}},
		{"jsonrpc": "2.0", "id": 6, "method": "invoke", "params": map[string]any{"op": "op_alpha", "name": "fake.echo", "args": map[string]any{"message": "changed"}}},
		{"jsonrpc": "2.0", "id": 3, "method": "status", "params": map[string]any{"op": "op_alpha"}},
		{"jsonrpc": "2.0", "id": 4, "method": "cancel", "params": map[string]any{"op": "op_cancel"}},
		{"jsonrpc": "2.0", "id": 5, "method": "status", "params": map[string]any{"op": "op_cancel"}},
	})
	if len(first) != 9 {
		t.Fatalf("首进程应输出 9 行 JSON-RPC 消息，得到 %d：%+v", len(first), first)
	}
	manifest := result(t, first[0])["manifest"].(map[string]any)
	if manifest["id"] != "external-fake" {
		t.Fatalf("握手 Manifest 错误：%+v", manifest)
	}
	if result(t, first[1])["accepted"] != true || first[2]["method"] != "host.result" {
		t.Fatalf("invoke 未先接受再回传结果：%+v", first[1:3])
	}
	data := first[2]["params"].(map[string]any)["data"].(map[string]any)
	if data["echo"].(map[string]any)["message"] != "hello" {
		t.Fatalf("host.result 没有回显 args：%+v", data)
	}
	duplicateData := first[4]["params"].(map[string]any)["data"].(map[string]any)
	if duplicateData["echo"].(map[string]any)["message"] != "hello" {
		t.Fatalf("重复 invoke 应复用首次结果：%+v", duplicateData)
	}
	if result(t, first[5])["state"] != "succeeded" || result(t, first[6])["accepted"] != true || result(t, first[8])["state"] != "cancelled" {
		t.Fatalf("status/cancel 状态错误：%+v", first)
	}
	if _, err := os.Stat(stateFile); err != nil {
		t.Fatalf("插件没有保存临时 statefile：%v", err)
	}

	second := runPlugin(t, python, script, []map[string]any{
		handshakeRequest(stateFile, 11),
		{"jsonrpc": "2.0", "id": 12, "method": "reconcile", "params": map[string]any{"open": []any{
			map[string]any{"id": "w_alpha", "op": "op_alpha"}, map[string]any{"id": "w_cancel", "op": "op_cancel"}, map[string]any{"id": "w_unknown", "op": "op_unknown"},
		}}},
	})
	if len(second) != 2 {
		t.Fatalf("重启后 reconcile 输出错误：%+v", second)
	}
	observations := result(t, second[1])["observations"].([]any)
	if len(observations) != 3 {
		t.Fatalf("reconcile 应逐 Work 返回三个观察：%+v", observations)
	}
	succeeded := observations[0].(map[string]any)
	if succeeded["work"] != "w_alpha" || succeeded["state"] != "succeeded" || succeeded["data"].(map[string]any)["echo"].(map[string]any)["message"] != "hello" {
		t.Fatalf("成功观察未保留持久结果：%+v", succeeded)
	}
	assertEvidence(t, succeeded, stateFile+"#op_alpha")
	cancelled := observations[1].(map[string]any)
	if cancelled["work"] != "w_cancel" || cancelled["state"] != "cancelled" || cancelled["error"].(map[string]any)["code"] != "cancelled" {
		t.Fatalf("取消观察未保留终态：%+v", cancelled)
	}
	assertEvidence(t, cancelled, stateFile+"#op_cancel")
	unknown := observations[2].(map[string]any)
	if unknown["work"] != "w_unknown" || unknown["state"] != "unknown" {
		t.Fatalf("未知操作必须返回 unknown：%+v", unknown)
	}
	for _, field := range []string{"data", "error", "evidence"} {
		if _, ok := unknown[field]; ok {
			t.Fatalf("未知操作不能附带 %s：%+v", field, unknown)
		}
	}
}

func assertEvidence(t *testing.T, observation map[string]any, reference string) {
	t.Helper()
	evidence, ok := observation["evidence"].(map[string]any)
	if !ok || evidence["kind"] != "result_record" || evidence["reference"] != reference {
		t.Fatalf("观察缺少 result_record evidence：%+v", observation)
	}
	observedAt, ok := evidence["observed_at"].(string)
	if !ok {
		t.Fatalf("evidence.observed_at 不是字符串：%+v", evidence)
	}
	if _, err := time.Parse(time.RFC3339Nano, observedAt); err != nil {
		t.Fatalf("evidence.observed_at 不是 RFC3339 时间：%q：%v", observedAt, err)
	}
}

func handshakeRequest(stateFile string, id int) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "method": "handshake", "params": map[string]any{
		"contract": "1", "host_version": "0.1.0", "config": map[string]any{"state_file": stateFile},
	}}
}

func runPlugin(t *testing.T, python, script string, requests []map[string]any) []map[string]any {
	t.Helper()
	var input bytes.Buffer
	encoder := json.NewEncoder(&input)
	for _, request := range requests {
		if err := encoder.Encode(request); err != nil {
			t.Fatal(err)
		}
	}
	command := exec.Command(python, script)
	command.Dir = filepath.Dir(script)
	command.Stdin = &input
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("外部假插件退出失败：%v；stderr=%s", err, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	responses := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var response map[string]any
		if err := json.Unmarshal([]byte(line), &response); err != nil {
			t.Fatalf("插件输出不是 JSON：%q：%v", line, err)
		}
		responses = append(responses, response)
	}
	return responses
}

func result(t *testing.T, response map[string]any) map[string]any {
	t.Helper()
	if rpcError, ok := response["error"]; ok {
		t.Fatalf("JSON-RPC 返回错误：%+v", rpcError)
	}
	value, ok := response["result"].(map[string]any)
	if !ok {
		t.Fatalf("JSON-RPC 缺少 result 对象：%+v", response)
	}
	return value
}
