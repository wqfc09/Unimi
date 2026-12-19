#!/usr/bin/env python3
"""在独立 Home 验证插件选择、生成式 CLI 与决策请求；不调用模型。"""
import json
from pathlib import Path
import platform
import sqlite3
import subprocess
import sys
import tempfile
import time

binary = str(Path(sys.argv[1]).resolve())
with tempfile.TemporaryDirectory(prefix="unimi-inbox-", dir="/tmp") as temporary:
    home = Path(temporary) / "home"
    home.mkdir()
    workspace = Path(temporary) / "workspace"
    workspace.mkdir()
    config_path = home / "config.toml"
    node_config = '[node]\nid="node_local"\nprofile="minimal"\nlisten="unix"\n'
    server = None

    def configure(enabled):
        config_path.write_text(node_config + "[plugins]\nenabled=" + json.dumps(enabled) + "\n")

    def call(arguments, expected=None):
        result = subprocess.run([binary, "--home", str(home)] + arguments,
                                capture_output=True, text=True, timeout=15)
        payload = json.loads(result.stdout)
        if expected is None:
            assert result.returncode == 0 and "error" not in payload, (arguments, payload)
        else:
            assert result.returncode != 0 and payload["error"]["code"] == expected, (arguments, payload)
        return payload

    def invoke(name, arguments=None, key=None, expected=None):
        args = ["invoke", name, json.dumps({} if arguments is None else arguments)]
        if key is not None:
            args.extend(["--key", key])
        return call(args, expected)

    def start(with_workspace=True):
        global server
        args = [binary, "--home", str(home), "serve"]
        if with_workspace:
            args.extend(["--workspace", str(workspace)])
        server = subprocess.Popen(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        for _ in range(100):
            if server.poll() is not None:
                raise RuntimeError(server.stderr.read())
            try:
                return invoke("hub.overview")
            except (json.JSONDecodeError, AssertionError):
                time.sleep(0.05)
        raise RuntimeError("service did not become ready")

    def stop():
        server.terminate()
        _, error = server.communicate(timeout=15)
        assert server.returncode == 0, error

    try:
        configure(["files", "collab"])
        start()
        names = {item["name"] for item in invoke("tools.search")["data"]}
        assert "fs.read" in names and "inbox.send" in names and "exec.run" not in names
        invoke("exec.run", {"argv": ["/usr/bin/true"]}, key="disabled", expected="not_found")
        call(["fs", "write", "--path", "example.txt", "--content", "catalog-ok", "--if_revision", ""])
        assert call(["fs", "read", "--path", "example.txt"])["data"] == invoke("fs.read", {"path": "example.txt"})["data"]
        help_result = subprocess.run([binary, "--home", str(home), "fs", "read", "--help"], capture_output=True, text=True, timeout=15)
        assert help_result.returncode == 0 and "--path" in help_result.stdout

        request = {"body": {"summary": "选择处理方式", "reference_number": 9007199254740993}, "from_ref": "forged-sender"}
        sent = invoke("inbox.send", request, key="request-once")
        replay = invoke("inbox.send", request, key="request-once")
        assert replay["op"] == sent["op"] and replay["data"] == sent["data"]
        message = sent["data"]["message"]
        assert message["body"]["reference_number"] == 9007199254740993
        assert message["from_ref"] != "forged-sender" and message["from_ref"] == message["to_ref"]
        assert call(["inbox", "list"])["data"]["messages"][0]["id"] == message["id"]
        ack = call(["inbox", "ack", "--message", message["id"]])["data"]
        assert invoke("inbox.ack", {"message": message["id"]})["data"] == ack
        assert invoke("inbox.list")["data"]["messages"] == []

        configure([])
        report = invoke("config.test")["data"]
        assert "plugins.enabled" in report["needs_restart"], report
        before = invoke("hub.overview")["data"]["config_version"]
        invoke("config.reload", expected="precondition")
        assert invoke("hub.overview")["data"]["config_version"] == before
        assert "fs.read" in {item["name"] for item in invoke("tools.search")["data"]}
        stop()

        start(with_workspace=False)
        names = {item["name"] for item in invoke("tools.search")["data"]}
        assert "fs.read" not in names and "inbox.list" not in names
        assert invoke("hub.overview")["data"]["config_version"] == before + 1
        stop()
        configure(["files"])
        rejected = subprocess.run([binary, "--home", str(home), "serve"], capture_output=True, text=True, timeout=15)
        assert rejected.returncode != 0 and "--workspace" in rejected.stderr, rejected.stderr
        with sqlite3.connect(home / "state/unimi.db") as database:
            assert database.execute("SELECT max(version) FROM store_config_revision").fetchone()[0] == before + 1
        configure(["collab"])
        start(with_workspace=False)
        stored = invoke("inbox.list", {"include_processed": True})["data"]["messages"]
        assert len(stored) == 1 and stored[0]["id"] == message["id"] and stored[0]["processed_at"] == ack["processed_at"]
        assert stored[0]["body"]["reference_number"] == 9007199254740993
        stop()
        print(json.dumps({"platform": platform.system(), "generated_cli_matches_invoke": True,
                          "online_parameter_help": True, "selected_plugins_only": True,
                          "restart_required_without_partial_apply": True,
                          "invalid_startup_preserves_version": True,
                          "inbox_identity_idempotency_ack_and_restart": True}))
    finally:
        if server is not None and server.poll() is None:
            server.terminate()
            try:
                server.wait(timeout=15)
            except subprocess.TimeoutExpired:
                server.kill()
                server.wait()
