#!/usr/bin/env python3
"""用隔离的 Home 配对 Mac 与 WSL，限定在合成的只读测试目录内。"""
import argparse
import getpass
import ipaddress
import json
import os
from pathlib import Path
import platform
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import time

ROOT = Path.home() / ".unimi-lan"
HOME = ROOT / "Home"
PROJECT = ROOT / "sample"
ROLE = "mac" if sys.platform == "darwin" else "wsl"
OTHER = "wsl" if ROLE == "mac" else "mac"
PORT = 17426


def address(value):
    try:
        ip = ipaddress.IPv4Address(value)
    except ValueError as exc:
        raise argparse.ArgumentTypeError("请输入 IPv4 地址") from exc
    if not any(ip in ipaddress.ip_network(cidr) for cidr in ("192.168.0.0/16", "172.16.0.0/12", "10.0.0.0/8")):
        raise argparse.ArgumentTypeError("请使用两台机器的实际局域网 IPv4 地址")
    return str(ip)


def configuration(mac, wsl):
    local, remote = (mac, wsl) if ROLE == "mac" else (wsl, mac)
    if mac == wsl:
        raise ValueError("两台设备的地址不能相同")
    if local:
        with socket.socket() as test:
            test.bind((local, PORT))
    listener = f"{local}:{PORT}" if local else ""
    route = "lan" if wsl else ("reverse" if ROLE == "mac" else "direct")
    traffic = '["control", "fetch", "bulk"]' if wsl else '["control"]'
    text = f"""[node]
id = "node_{ROLE}"
profile = "minimal"
listen = "unix"
[plugins]
enabled = ["files"]
[listen]
peer = "{listener}"
client = ""
[topology]
[[topology.devices]]
node = "node_mac"
role = "worker"
home_site = "LAN"
[[topology.devices]]
node = "node_wsl"
role = "worker"
home_site = "LAN"
[[peers]]
node = "node_{OTHER}"
route = "{route}"
traffic = {traffic}
"""
    if remote:
        text += f'url = "wss://{remote}:{PORT}/node"\nkeep_connected = true\n'
    if wsl:
        text += f'[[peers]]\nnode = "node_{OTHER}"\nroute = "reverse"\ntraffic = ["control"]\n'
    return text


def install(args):
    if ROOT.exists() or ROOT.is_symlink():
        raise ValueError(f"保留已有 {ROOT}。只换地址或模式请先停止实验服务，再用 configure。")
    config = configuration(args.mac, args.wsl)
    package = Path(__file__).resolve().parent
    arch = "arm64" if platform.machine() in ("arm64", "aarch64") else "amd64"
    if (package / "platform.txt").read_text().strip() != f"{sys.platform}-{arch}":
        raise ValueError("系统或架构不匹配，请选用对应安装包")
    if ROLE == "wsl" and os.path.realpath(ROOT).startswith("/mnt/"):
        raise ValueError("请将用户主目录放在 WSL 的 Linux 文件系统中")
    with tempfile.TemporaryDirectory(dir=ROOT.parent) as tmp:
        stage = Path(tmp) / "new"
        for name in ("Home", "Imports", "bin", "sample"):
            (stage / name).mkdir(parents=True, mode=0o700)
        for name in ("unimi", "unimifs", "unimissh"):
            target = stage / "bin" / name
            shutil.copyfile(package / "bin" / name, target)
            target.chmod(0o700)
        shutil.copyfile(__file__, stage / "lan")
        (stage / "lan").chmod(0o700)
        (stage / "Home/config.toml").write_text(config)
        (stage / "sample/probe.txt").write_text(f"Unimi LAN / {ROLE}\n" * 1024)
        subprocess.run([stage / "bin/unimi", "--help"], stdout=subprocess.DEVNULL, check=True)
        stage.rename(ROOT)
    print(f"已安装 {ROOT}。{'先 join，再 serve' if ROLE == 'wsl' else '运行 ~/.unimi-lan/lan serve'}。")


def invoke(name, payload=None, *flags):
    cmd = [ROOT / "bin/unimi", "--home", HOME, "--json", "invoke", name, json.dumps(payload or {}), *flags]
    p = subprocess.run(cmd, stdout=subprocess.PIPE, timeout=70)
    if not p.stdout:
        raise ValueError("节点未运行或本机套接字不可用")
    response = json.loads(p.stdout)
    if p.returncode or response.get("error"):
        e = response.get("error") or {}
        raise ValueError(f"{name}: {e.get('code')} {e.get('reason')} {e.get('message')}")
    return response["data"]


def main():
    os.umask(0o077)
    if os.geteuid() == 0 or sys.platform not in ("darwin", "linux"):
        raise ValueError("使用 Mac 或 WSL2 中的普通用户运行")
    parser = argparse.ArgumentParser(description=__doc__)
    actions = parser.add_subparsers(dest="action", required=True)
    for action in ("install", "configure"):
        command = actions.add_parser(action, help="只填 Mac IP 时仅允许控制，同时填两端 IP 启用 LAN 文件模式")
        command.add_argument("mac", type=address)
        command.add_argument("wsl", type=address, nargs="?")
    for action in ("serve", "invite", "join", "status", "grant", "revoke", "check"):
        actions.add_parser(action)
    args = parser.parse_args()
    action = args.action
    if action == "install":
        install(args)
        return
    if (Path(__file__).resolve() != ROOT / "lan" or not HOME.is_dir()
            or ROOT.is_symlink() or HOME.is_symlink()):
        raise ValueError("先在解压目录运行 python3 lan.py install，随后使用 ~/.unimi-lan/lan")
    cmd = [ROOT / "bin/unimi", "--home", HOME]
    config = HOME / "config.toml"
    if action == "configure":
        if (HOME / "run/unimi.sock").exists():
            raise ValueError("请先停止实验节点")
        text = configuration(args.mac, args.wsl)
        with tempfile.NamedTemporaryFile(dir=HOME, mode="w", delete=False) as out:
            out.write(text)
        backup = HOME / ("config-" + time.strftime("%Y%m%d-%H%M%S") + ".toml")
        os.link(config, backup)
        os.replace(out.name, config)
        print("实验配置已更新，旧配置保存于", backup)
    elif action == "invite":
        if ROLE != "mac":
            raise ValueError("请在 Mac 端生成邀请")
        listen = next(line for line in config.read_text().splitlines() if line.startswith("peer = "))
        host = json.loads(listen.split("=", 1)[1])
        subprocess.run(cmd + ["node", "invite", "--advertise", "https://" + host + "/pair",
                              "--ttl", "5m", "--key", secrets.token_hex(10)], check=True)
    elif action == "join":
        if ROLE != "wsl":
            raise ValueError("请在 WSL 端接受邀请")
        code = getpass.getpass("粘贴 Mac 邀请码（不回显）: ") if sys.stdin.isatty() else sys.stdin.readline()
        subprocess.run(cmd + ["node", "join", "--node", "node_wsl"], input=code.strip().encode(),
                       stdout=subprocess.DEVNULL, check=True)
        (HOME / "joined").touch()
        print("已确认配对，运行 ~/.unimi-lan/lan serve")
    elif action == "serve":
        if ROLE == "wsl" and not (HOME / "joined").is_file():
            raise ValueError("先 join，避免创建独立主体")
        os.execv(cmd[0], cmd + ["serve", "--workspace", PROJECT])
    elif action == "status":
        print(json.dumps(invoke("local.status"), indent=2, ensure_ascii=False))
    elif action in ("grant", "revoke"):
        ws = "ws_" + ROLE
        if action == "grant":
            if not any(w["workspace"] == ws for w in invoke("local.status").get("workspaces") or []):
                invoke("workspace.register", dict(workspace=ws, node="node_"+ROLE, label="LAN "+ROLE,
                       kind="plain", path=".", path_name="probe"), "--key", "sample-"+ROLE)
        invoke("authz.delegation.set", dict(principal=invoke("hub.overview")["principal"],
               delegate_node="node_"+OTHER, workspace=ws, allow=["read"] if action=="grant" else []))
        print(action, ws)
    elif action == "check":
        if 'route = "lan"' not in config.read_text():
            peer = next(p for p in invoke("local.status")["peers"] if p["node"]=="node_"+OTHER)
            if not peer["online"] or not peer.get("workspaces"):
                raise ValueError("对端尚未在线或未授权，请双方运行 grant 后重试")
            print("控制通道和授权目录可用。当前模式不传输文件正文。")
            return
        data = invoke("fs.read", {"path": f"unimi://{OTHER}/probe/probe.txt"}, "--target", "node_"+OTHER)
        expected = f"Unimi LAN / {OTHER}\n" * 1024
        if data["content"] != expected:
            raise ValueError("对端样本内容不符")
        peer = next(p for p in invoke("local.status")["peers"] if p["node"]=="node_"+OTHER)
        if peer.get("route") != "lan":
            raise ValueError("未观测到 LAN 直连，不能判定通过")
        print(json.dumps(dict(source=OTHER, bytes=len(expected), route=peer["route"],
                              network=peer.get("network")), ensure_ascii=False))


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, subprocess.SubprocessError, KeyError, StopIteration) as exc:
        sys.exit(f"Unimi LAN: {exc or '缺少所需节点或线路'}")
