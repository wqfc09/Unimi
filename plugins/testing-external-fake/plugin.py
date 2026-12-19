#!/usr/bin/env python3
import json, os, sys, tempfile
from datetime import datetime, timezone
STATE_PATH, STATE = None, {}
def send(value): print(json.dumps(value, ensure_ascii=False, separators=(",", ":")), flush=True)

def reply(request, result=None, error=None):
    if "id" in request:
        send({"jsonrpc": "2.0", "id": request["id"], "error" if error else "result": error or result})
def save():
    folder = os.path.dirname(STATE_PATH)
    os.makedirs(folder, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix="external-fake-", dir=folder)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as output:
            json.dump(STATE, output, ensure_ascii=False, sort_keys=True)
            output.write("\n")
        os.replace(tmp, STATE_PATH)
    finally:
        if os.path.exists(tmp): os.unlink(tmp)
def publish(op, record):
    params = {"op": op, "ok": record["state"] == "succeeded"}
    params.update({key: record[key] for key in ("data", "error") if key in record})
    send({"jsonrpc": "2.0", "method": "host.result", "params": params})

def observe(work):
    op = work["op"]
    record = STATE.get(op)
    observation = {"work": work["id"], "state": "unknown"}
    if not isinstance(record, dict) or record.get("state") not in ("succeeded", "cancelled"):
        return observation
    observation["state"] = record["state"]
    observation.update({key: record[key] for key in ("data", "error") if key in record})
    observed_at = datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")
    observation["evidence"] = {"kind": "result_record", "reference": STATE_PATH + "#" + op, "observed_at": observed_at}
    return observation

def valid_work(work):
    if not isinstance(work, dict):
        return False
    return (isinstance(work.get("id"), str) and bool(work["id"])
            and isinstance(work.get("op"), str) and bool(work["op"]))

def handshake(request, params):
    global STATE_PATH, STATE
    config = params.get("config") or {}
    path = config.get("state_file") if isinstance(config, dict) else None
    if params.get("contract") != "1" or not isinstance(path, str) or not os.path.isabs(path):
        reply(request, error={"code": -32602, "message": "需要 contract=1 和绝对 state_file 路径"}); return
    try:
        with open(path, encoding="utf-8") as source: state = json.load(source)
    except FileNotFoundError: state = {}
    except (OSError, json.JSONDecodeError) as error:
        reply(request, error={"code": -32602, "message": "state_file 不可读取：" + str(error)}); return
    if not isinstance(state, dict):
        reply(request, error={"code": -32602, "message": "state_file 必须包含对象"}); return
    STATE_PATH, STATE = path, state
    schema = {"type": "object", "properties": {"message": {"type": "string"}}, "required": ["message"]}
    manifest = {"id": "external-fake", "version": "0.1.0", "contract": "1", "kind": "external",
                "operations": ["fake.echo"], "external": {"command": ["python3", "plugin.py"], "transport": "stdio"}}
    operation = {"name": "fake.echo", "summary": "测试用回显操作", "risk": "read", "mode": "work",
                 "idempotency": "natural", "visibility": "searchable", "input_schema": schema}
    reply(request, result={"manifest": manifest, "operations": [operation]})
def handle(request, params):
    global STATE
    method = request["method"]
    if method == "handshake": handshake(request, params); return False
    if STATE_PATH is None: reply(request, error={"code": -32000, "message": "必须先握手"}); return False
    if method == "invoke":
        op = params.get("op"); args = params.get("args")
        if not isinstance(op, str) or not op or params.get("name") != "fake.echo" or not isinstance(args, dict) or not isinstance(args.get("message"), str): reply(request, error={"code": -32602, "message": "invoke 需要 op、fake.echo 和 message 字符串"}); return False
        record = STATE.get(op)
        if record is None:
            record = {"state": "succeeded", "data": {"echo": args}}
            STATE[op] = record
            try: save()
            except OSError as error:
                del STATE[op]; reply(request, error={"code": -32603, "message": "无法保存操作结果：" + str(error)}); return False
        reply(request, result={"accepted": True}); publish(op, record)
    elif method == "status":
        op = params.get("op", ""); record = STATE.get(op)
        if not isinstance(op, str) or not op: reply(request, error={"code": -32602, "message": "status 需要 op"}); return False
        result = {"op": op, "state": record["state"] if record else "not_found"}
        if record: result.update({key: record[key] for key in ("data", "error") if key in record})
        reply(request, result=result)
    elif method == "cancel":
        op = params.get("op", ""); record = STATE.get(op)
        if not isinstance(op, str) or not op: reply(request, error={"code": -32602, "message": "cancel 需要 op"}); return False
        if record is None:
            record = {"state": "cancelled", "error": {"code": "cancelled", "reason": "fake_cancelled", "message": "测试操作已取消", "op": op, "target": "", "retryable": False, "side_effect": "none", "details": {}, "next_actions": []}}
            STATE[op] = record
            try: save()
            except OSError as error:
                del STATE[op]; reply(request, error={"code": -32603, "message": "无法保存取消结果：" + str(error)}); return False
            accepted = True
        else: accepted = False
        reply(request, result={"accepted": accepted})
        if accepted: publish(op, record)
    elif method == "reconcile":
        open_work = params.get("open")
        if not isinstance(open_work, list) or not all(valid_work(work) for work in open_work):
            reply(request, error={"code": -32602, "message": "reconcile.open 需要包含 id 和 op 的 WorkRecord 数组"})
            return False
        reply(request, result={"observations": [observe(work) for work in open_work]})
    elif method == "shutdown": reply(request, result={"accepted": True}); return True
    else: reply(request, error={"code": -32601, "message": "未知方法"})
    return False
for line in sys.stdin:
    try: request = json.loads(line)
    except json.JSONDecodeError:
        send({"jsonrpc": "2.0", "id": None, "error": {"code": -32700, "message": "JSON 解析失败"}}); continue
    if not isinstance(request, dict) or request.get("jsonrpc") != "2.0" or not isinstance(request.get("method"), str):
        send({"jsonrpc": "2.0", "id": request.get("id") if isinstance(request, dict) else None, "error": {"code": -32600, "message": "无效请求"}}); continue
    params = request.get("params") or {}
    if not isinstance(params, dict): reply(request, error={"code": -32602, "message": "params 必须是对象"}); continue
    try:
        if handle(request, params): break
    except (KeyError, TypeError, OSError) as error:
        reply(request, error={"code": -32603, "message": "插件处理失败：" + str(error)})
