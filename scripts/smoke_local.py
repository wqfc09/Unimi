#!/usr/bin/env python3
"""用独立 Home 和目录验证真实 CLI；不读取用户配置或调用模型。"""
import json
from pathlib import Path
import platform
import signal
import sqlite3
import subprocess
import sys
import tempfile
import time

binary = Path(sys.argv[1]).resolve()
with tempfile.TemporaryDirectory(prefix="unimi-chain-", dir="/tmp") as temporary:
    root = Path(temporary)
    home = root / "home"
    workspace = root / "workspace"
    workspace.mkdir()
    server = subprocess.Popen(
        [str(binary), "--home", str(home), "serve", "--workspace", str(workspace)],
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
    )

    def invoke(name, arguments=None, key=None, expected=None):
        args = [str(binary), "--home", str(home), "invoke", name, json.dumps(arguments or {})]
        if key is not None:
            args.extend(["--key", key])
        result = subprocess.run(args, capture_output=True, text=True, timeout=15)
        payload = json.loads(result.stdout)
        if expected is None:
            assert result.returncode == 0 and "error" not in payload, (name, payload)
        else:
            assert result.returncode != 0 and payload["error"]["code"] == expected, (name, payload)
        return payload

    try:
        for _ in range(100):
            if server.poll() is not None:
                raise RuntimeError(server.stderr.read())
            try:
                invoke("hub.overview")
                break
            except (json.JSONDecodeError, AssertionError):
                time.sleep(0.05)
        else:
            raise RuntimeError("service did not become ready")
        written = invoke("fs.write", {"path": "hello.txt", "content": "hello中文", "if_revision": ""})
        assert written["data"]["revision"]
        read = invoke("fs.read", {"path": "hello.txt", "range": {"start": 0, "end": 5}})
        assert read["data"]["content"] == "hello"
        read = invoke("fs.read", {"path": "hello.txt", "range": {"start": 0, "end": None}})
        assert read["data"]["content"] == "hello中文"
        invoke("fs.write", {"path": "hello.txt", "content": "must-not-write", "if_revision": "stale"}, expected="conflict")
        assert (workspace / "hello.txt").read_text() == "hello中文"
        invoke("fs.read", {"path": "../outside"}, expected="invalid_input")

        fake_secret = "UNIMI_ONLY_TEST_SECRET_9374"
        command = {"argv": ["/bin/sh", "-c", "printf 'process-ok\\n'"], "env": {"TEST_SECRET": fake_secret}}
        work = invoke("exec.run", command, key="once")
        duplicate = invoke("exec.run", command, key="once")
        assert work["op"] == duplicate["op"]
        work_id = work["data"]["work"]
        finished = invoke("work.wait", {"work": work_id, "timeout": 5})
        assert finished["data"]["state"] == "succeeded", finished
        output = invoke("exec.attach", {"work": work_id})
        assert output["data"]["data"] == "process-ok\n" and output["data"]["done"]

        running = invoke("exec.run", {"argv": ["/bin/sh", "-c", "echo ready; exec /bin/sleep 30"]}, key="cancel-once")
        running_id = running["data"]["work"]
        for _ in range(100):
            output = invoke("exec.attach", {"work": running_id})
            if "ready" in output["data"]["data"]:
                break
            time.sleep(0.02)
        else:
            raise RuntimeError("command did not start")
        before_reload = invoke("work.status", {"work": running_id})
        assert before_reload["data"]["config_version"] == 1
        config_path = home / "config.toml"
        configuration = '[node]\nid = "node_local"\nprofile = "minimal"\nlisten = "unix"\n[retention]\nlog_info = "7d"\nlog_warn = "30d"\nlog_error = "90d"\n'
        config_path.write_text(configuration)
        tested = invoke("config.test")
        assert tested["data"]["needs_restart"] == []
        reloaded = invoke("config.reload")
        assert reloaded["data"]["config_version"] == 2
        assert reloaded["data"]["retention"]["log_info"] == "7d"
        assert invoke("work.status", {"work": running_id})["data"]["config_version"] == 1
        new_work = invoke("exec.run", {"argv": ["/usr/bin/true"]}, key="new-configuration")
        new_status = invoke("work.wait", {"work": new_work["data"]["work"], "timeout": 5})
        assert new_status["data"]["config_version"] == 2
        config_path.write_text(configuration + '[unsupported]\nvalue = true\n')
        invoke("config.reload", expected="invalid_input")
        assert invoke("hub.overview")["data"]["config_version"] == 2
        config_path.write_text(configuration.replace('profile = "minimal"', 'profile = "storage"'))
        assert invoke("config.test")["data"]["needs_restart"] == ["node.profile"]
        invoke("config.reload", expected="precondition")
        assert invoke("hub.overview")["data"]["config_version"] == 2
        invoke("work.cancel", {"work": running_id})
        stopped = invoke("work.wait", {"work": running_id, "timeout": 5})
        assert stopped["data"]["state"] == "cancelled", stopped

        # 模拟进程已完成并保存尝试回执，但Core最终Work状态写入失败。
        with sqlite3.connect(home / "state/unimi.db") as database:
            database.execute("CREATE TRIGGER fail_finish BEFORE UPDATE OF state ON work WHEN NEW.name='exec.run' AND NEW.state='succeeded' BEGIN SELECT RAISE(ABORT,'injected_completion_gap'); END")
        recovery_command = {"argv": ["/bin/sh", "-c", "printf x >> recovery-count; printf recovered-ok"]}
        recovery = invoke("exec.run", recovery_command, key="recover-once")
        recovery_id = recovery["data"]["work"]
        for _ in range(200):
            with sqlite3.connect(home / "state/unimi.db") as database:
                row = database.execute("SELECT code FROM op_log WHERE id=? AND ended_at IS NOT NULL", (recovery["op"],)).fetchone()
            if row and row[0] == "unknown_outcome":
                break
            time.sleep(0.02)
        else:
            raise RuntimeError("completion fault was not reached")
        with sqlite3.connect(home / "state/unimi.db") as database:
            database.execute("DROP TRIGGER fail_finish")
        server.send_signal(signal.SIGTERM)
        _, error = server.communicate(timeout=15)
        assert server.returncode == 0 or "injected_completion_gap" in error, error
        server = subprocess.Popen(
            [str(binary), "--home", str(home), "serve", "--workspace", str(workspace)],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
        )
        for _ in range(100):
            if server.poll() is not None:
                raise RuntimeError(server.stderr.read())
            try:
                overview = invoke("hub.overview")
                break
            except (json.JSONDecodeError, AssertionError):
                time.sleep(0.05)
        else:
            raise RuntimeError("service did not restart")
        assert overview["data"]["config_version"] == 3 and overview["data"]["profile"] == "storage"
        assert invoke("work.status", {"work": running_id})["data"]["config_version"] == 1
        history = invoke("exec.attach", {"work": work_id})
        assert history["data"]["historical"] and history["data"]["data"] == "process-ok\n"
        recovered = invoke("work.status", {"work": recovery_id})
        assert recovered["data"]["state"] == "succeeded", recovered
        recovered_output = invoke("exec.attach", {"work": recovery_id})
        assert recovered_output["data"]["historical"] and recovered_output["data"]["data"] == "recovered-ok"
        replay = invoke("exec.run", recovery_command, key="recover-once")
        assert replay["op"] == recovery["op"] and (workspace / "recovery-count").read_text() == "x"
        server.send_signal(signal.SIGTERM)
        _, error = server.communicate(timeout=15)
        assert server.returncode == 0, error
        with sqlite3.connect(home / "state/unimi.db") as database:
            tables = [row[0] for row in database.execute("SELECT name FROM sqlite_master WHERE type='table'")]
            for table in tables:
                quoted = '"' + table.replace('"', '""') + '"'
                for row in database.execute("SELECT * FROM " + quoted):
                    assert all(fake_secret not in value for value in row if isinstance(value, str)), table
        for log in (home / "logs").glob("*.jsonl"):
            assert fake_secret not in log.read_text(), log.name
        print(json.dumps({"platform": platform.system(), "file_read_write_range": True,
                          "revision_conflict": True, "root_boundary": True, "exec_output": True,
                          "idempotent_replay": True, "actual_running_cancelled": True,
                          "test_secret_absent_from_database_and_logs": True, "clean_shutdown": True, "config_reload_version_pinning": True, "invalid_config_unchanged": True, "startup_configuration_applied": True, "historical_output_readable": True, "receipt_recovery_without_rerun": True}))
    finally:
        if server.poll() is None:
            server.terminate()
            try:
                server.wait(timeout=15)
            except subprocess.TimeoutExpired:
                server.kill()
                server.wait()
