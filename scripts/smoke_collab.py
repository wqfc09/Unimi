#!/usr/bin/env python3
"""使用真实 CLI、Core Session 和持久 Work 验证 Plan/Note，不调用模型。"""
import json
from pathlib import Path
import platform
import subprocess
import sys
import tempfile
import time

binary = str(Path(sys.argv[1]).resolve())
with tempfile.TemporaryDirectory(prefix="unimi-collab-", dir="/tmp") as temporary:
    root = Path(temporary)
    home, workspace = root / "home", root / "workspace"
    home.mkdir()
    workspace.mkdir()
    (workspace / "project").mkdir()
    (home / "config.toml").write_text('[node]\nid="node_test"\nprofile="minimal"\nlisten="unix"\n[plugins]\nenabled=["files","exec","collab"]\n')
    server = None

    def invoke(name, args=None, key=None, expected=None):
        command = [binary, "--home", str(home), "invoke", name, json.dumps({} if args is None else args)]
        if key is not None:
            command.extend(["--key", key])
        result = subprocess.run(command, capture_output=True, text=True, timeout=20)
        payload = json.loads(result.stdout)
        if expected is None:
            assert result.returncode == 0 and "error" not in payload, (name, payload)
        else:
            assert result.returncode != 0 and payload["error"]["code"] == expected, (name, payload)
        return payload

    def start():
        global server
        server = subprocess.Popen([binary, "--home", str(home), "serve", "--workspace", str(workspace)], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        for _ in range(100):
            if server.poll() is not None:
                raise RuntimeError(server.stderr.read())
            try:
                invoke("hub.overview")
                return
            except (json.JSONDecodeError, AssertionError):
                time.sleep(0.05)
        raise RuntimeError("service not ready")

    def stop():
        server.terminate()
        _, error = server.communicate(timeout=15)
        assert server.returncode == 0, error

    try:
        start()
        invoke("workspace.register", {"workspace": "ws_demo", "label": "demo", "kind": "plain", "node": "node_test", "path": "project"}, key="register")
        session_args = {"workspace": "ws_demo", "external_ref": "smoke-conversation"}
        session = invoke("session.start", session_args)["data"]["session"]
        assert invoke("session.start", session_args)["data"]["session"]["id"] == session["id"]
        plan_args = {"workspace": "ws_demo", "session": session["id"], "goal": "运行示例验证", "state": "active", "expected_version": 0, "steps": [{"ordinal": 1, "title": "命令成功退出", "state": "todo"}]}
        plan = invoke("plan.update", plan_args, key="plan-create")["data"]["plan"]
        assert plan["version"] == 1
        invalid = dict(plan_args, plan=plan["id"], expected_version=1, state="done", steps=[{"ordinal": 1, "title": "命令成功退出", "state": "done"}])
        invoke("plan.update", invalid, key="plan-no-evidence", expected="precondition")
        task = invoke("exec.run", {"workspace": "ws_demo", "argv": ["/usr/bin/true"]}, key="proof")["data"]["work"]
        assert invoke("work.wait", {"work": task, "timeout": 5})["data"]["state"] == "succeeded"
        complete = dict(invalid, steps=[{"ordinal": 1, "title": "命令成功退出", "state": "done", "evidence": task}])
        completed = invoke("plan.update", complete, key="plan-complete")["data"]["plan"]
        assert completed["version"] == 2 and completed["state"] == "done"
        invoke("plan.update", complete, key="stale-version", expected="conflict")
        note = invoke("note.add", {"kind": "handoff", "scope": "session", "scope_ref": session["id"], "body": "示例验证已完成", "machine": True}, key="note")["data"]["note"]
        assert note["machine"] is False
        listed = invoke("note.list", {"scope": "session", "scope_ref": session["id"]})["data"]["notes"]
        assert [item["id"] for item in listed] == [note["id"]]
        ended = invoke("session.end", {"session": session["id"]})["data"]
        assert ended["ended_at"] is not None
        invoke("plan.update", dict(complete, expected_version=2), key="after-end", expected="precondition")
        assert invoke("plan.get", {"plan": plan["id"]})["data"]["plan"] == completed
        stop()
        start()
        assert invoke("plan.get", {"plan": plan["id"]})["data"]["plan"] == completed
        assert invoke("note.list", {"scope": "session", "scope_ref": session["id"]})["data"]["notes"][0]["id"] == note["id"]
        assert invoke("session.start", session_args)["data"]["session"]["id"] != session["id"]
        stop()
        print(json.dumps({"platform": platform.system(), "real_session_owner_binding": True,
                          "plan_version_conflict": True, "successful_work_evidence_required": True,
                          "notes_append_and_machine_flag_not_forgeable": True,
                          "ended_session_history_and_restart": True}))
    finally:
        if server is not None and server.poll() is None:
            server.terminate()
            try:
                server.wait(timeout=15)
            except subprocess.TimeoutExpired:
                server.kill()
                server.wait()
