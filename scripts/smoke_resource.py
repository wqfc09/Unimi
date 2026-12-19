#!/usr/bin/env python3
"""验证独立 Home 的持久节点身份、本机工作区与路径转换。"""
import json
import os
from pathlib import Path
import platform
import subprocess
import sys
import tempfile
import time

binary = str(Path(sys.argv[1]).resolve())
with tempfile.TemporaryDirectory(prefix="unimi-resource-", dir="/tmp") as temporary:
    root = Path(temporary)
    home = root / "home"
    allowed = root / "allowed"
    project = allowed / "project"
    project.mkdir(parents=True)
    nested = project / "nested"
    nested.mkdir()
    document = project / "hello 文本.txt"
    document.write_text("workspace-content")
    backslash_document = project / "a\\b.txt"
    backslash_document.write_text("literal-backslash")
    outside = root / "outside"
    outside.mkdir()
    (project / "escape").symlink_to(outside, target_is_directory=True)
    server = None
    command = [binary, "--home", str(home), "serve", "--node", "node_test", "--workspace", str(allowed)]

    def call(args, expected=None):
        result = subprocess.run([binary, "--home", str(home)] + args, capture_output=True, text=True, timeout=15)
        payload = json.loads(result.stdout)
        if expected is None:
            assert result.returncode == 0 and "error" not in payload, (args, payload)
        else:
            assert result.returncode != 0 and payload["error"]["code"] == expected, (args, payload)
        return payload

    def invoke(name, arguments=None, key=None, expected=None):
        args = ["invoke", name, json.dumps({} if arguments is None else arguments)]
        if key is not None:
            args.extend(["--key", key])
        return call(args, expected)

    def start():
        global server
        server = subprocess.Popen(command, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        for _ in range(100):
            if server.poll() is not None:
                raise RuntimeError(server.stderr.read())
            try:
                return invoke("node.list")["data"]
            except (json.JSONDecodeError, AssertionError):
                time.sleep(0.05)
        raise RuntimeError("service did not become ready")

    def stop():
        server.terminate()
        _, error = server.communicate(timeout=15)
        assert server.returncode == 0, error

    try:
        first_nodes = start()
        assert len(first_nodes) == 1 and first_nodes[0]["id"] == "node_test"
        assert first_nodes[0]["can_act_for"] == [] and first_nodes[0]["pubkey"].startswith("ed25519:")
        key_path = home / "state/node-key.pem"
        assert key_path.stat().st_mode & 0o077 == 0
        registration = {"workspace": "ws_demo", "label": "本机示例", "kind": "plain", "node": "node_test", "path": str(project)}
        created = invoke("workspace.register", registration, key="register-once")
        assert created["data"]["id"] == "ws_demo" and created["data"]["path_name"] == "demo"
        assert invoke("workspace.register", registration, key="register-once")["op"] == created["op"]
        status = call(["workspace", "status", "--workspace", "ws_demo"])["data"]
        assert status["source_available"] and status["external_changes"] is None and status["observation"] == "not_monitored"
        logical = call(["path", "logical", "--path", str(document)])["data"]["path"]
        assert logical.startswith("unimi://test/demo/") and "%20" in logical
        native = call(["path", "native", "--path", logical])["data"]["path"]
        assert Path(native).resolve() == document.resolve()
        relative = invoke("path.native", {"path": document.name, "workspace": "ws_demo"})["data"]["path"]
        assert Path(relative).resolve() == document.resolve()
        assert invoke("fs.read", {"path": native})["data"]["content"] == "workspace-content"
        assert invoke("fs.read", {"path": logical})["data"]["content"] == "workspace-content"
        principal = invoke("hub.overview")["data"]["principal"]
        target = {"delegate_node": "node_test", "principal": principal}
        default = invoke("authz.delegation.set", dict(target, allow=["read"]))["data"]
        override = invoke("authz.delegation.set", dict(target, workspace="ws_demo", allow=[]))["data"]
        assert default["scope"] == "default" and override["scope"] == "project" and override["allow"] == []
        rules = invoke("authz.delegation.list", target)["data"]
        assert len(rules) == 2
        started = invoke("exec.run", {"workspace": "ws_demo", "argv": ["/bin/pwd"]}, key="workspace-exec")
        task = invoke("work.wait", {"work": started["data"]["work"], "timeout": 5})["data"]
        assert task["workspace"] == "ws_demo" and task["state"] == "succeeded", task
        backslash_logical = invoke("path.logical", {"path": str(backslash_document)})["data"]["path"]
        assert "%5C" in backslash_logical
        assert Path(invoke("path.native", {"path": backslash_logical})["data"]["path"]).resolve() == backslash_document.resolve()
        invoke("path.native", {"path": "unimi://test/demo/escape/secret"}, expected="permission_denied")
        invoke("path.native", {"path": "unimi://test/demo/../outside"}, expected="permission_denied")
        invoke("path.native", {"path": "unimi://other/demo/file"}, expected="unavailable")
        overlap = dict(registration, workspace="ws_nested", path=str(nested))
        invoke("workspace.register", overlap, key="nested", expected="conflict")
        alias = allowed / "PROJECT"
        if alias.exists() and os.path.samefile(alias, project):
            invoke("workspace.register", dict(registration, workspace="ws_alias", path=str(alias)), key="alias", expected="conflict")
        first_nodes = invoke("node.list")["data"]
        stop()
        assert start() == first_nodes
        assert invoke("authz.delegation.list", target)["data"] == rules
        invoke("authz.delegation.reset", dict(target, workspace="ws_demo"))
        assert len(invoke("authz.delegation.list", target)["data"]) == 1
        invoke("authz.delegation.reset", target)
        assert invoke("authz.delegation.list", target)["data"] == []
        first_nodes = invoke("node.list")["data"]
        assert invoke("workspace.status", {"workspace": "ws_demo"})["data"]["workspace"]["id"] == "ws_demo"
        assert invoke("path.native", {"path": logical})["data"]["path"] == native
        stop()
        saved = key_path.read_bytes()
        key_path.unlink()
        rejected = subprocess.run(command, capture_output=True, text=True, timeout=15)
        assert rejected.returncode != 0 and not key_path.exists(), rejected.stderr
        key_path.write_bytes(saved)
        key_path.chmod(0o600)
        assert start() == first_nodes
        stop()
        print(json.dumps({"platform": platform.system(), "persistent_node_identity": True,
                          "missing_key_does_not_change_identity": True,
                          "workspace_registration_and_replay": True,
                          "native_relative_logical_roundtrip": True,
                          "scope_overlap_and_symlink_checks": True,
                          "delegation_rules_cli_and_restart": True,
                          "logical_file_reads_and_work_scope": True,
                          "unknown_change_monitoring_reported_honestly": True}))
    finally:
        if server is not None and server.poll() is None:
            server.terminate()
            try:
                server.wait(timeout=15)
            except subprocess.TimeoutExpired:
                server.kill()
                server.wait()
