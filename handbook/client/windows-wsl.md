# Windows 托盘、WSL2 工作机与 Mac 局域网联调

Windows 托盘查看状态，Helper 负责调用指定发行版和导入文件，Linux 版 Unimi 在 WSL2 中持有工作副本、执行计算并建立节点连接。首次部署先用独立目录和合成样本，不接入已有服务。

## 使用前提

- Windows 侧选与主机和发行版匹配的 x64 或 ARM64 包，解压到本地普通目录。Mac 侧使用 Apple Silicon 包。两端均需 Python 3.9 以上和普通用户。WSL2 内用 Linux 文件系统上的个人主目录，不用 root、网络盘或 /mnt/c 保存节点状态。
- 每个包包含本机工作节点、UnimiFS、UnimiSSH 和联调程序。Windows 包另有 Helper、托盘、PowerShell 启动脚本。无需安装驱动、FUSE、Git、restic 或修改登录项。Git、Hybrid 等额外功能另需本机 Git。
- 两机都在可信网络中。部署时只用明确的私网地址，端口为 TCP 17426。只在需要接收入站的机器上确认针对对端的防火墙范围。脚本不修改防火墙、WSL 配置或现有 Home。Mac 已安装菜单默认连接 AgentENV，联调实例单独运行。
- 首次验证建议使用 WSL2 默认 NAT。此时只验证配对、回连和获准的目录信息。文件正文要求两端均能确认同链路并访问对方端口，可在支持的环境评估 [WSL 镜像网络](https://learn.microsoft.com/en-us/windows/wsl/networking)。如果 WSL 只看到虚拟网关、跨子网路由或 /32 前缀，先保留控制模式。

## 操作步骤

### 准备

1. Mac 在解压后含 lan.py 的 Mac 包目录中打开终端。下例选用 en0，请核对是否确实连接目标局域网。记下输出的 IP，保持服务窗口打开。

   ```bash
   ipconfig getifaddr en0
   python3 lan.py install "$(ipconfig getifaddr en0)"
   ~/.unimi-lan/lan serve
   ```

2. Windows 在解压出的含 EXE 的目录中打开 PowerShell。确认目标发行版是版本 2。以下用 Ubuntu 举例，按实际发行版名调整。进入 WSL 后确认当前目录中有 lan.py。若未自动进入，示例路径为 `cd /mnt/c/Users/me/Downloads/Unimi-WSL-Windows-x64`。

   ```powershell
   wsl.exe --list --verbose
   .\unimi-wsl-helper.exe list
   wsl.exe -d Ubuntu
   ```

3. 在 WSL 内用普通账户执行。将示例 IP 换成 Mac 第一步的地址。先接受邀请再启动服务，避免创建另一份本机所有者。安装时只创建新的 ~/.unimi-lan，重复安装会拒绝覆盖。

   ```bash
   python3 lan.py install 192.168.50.10
   ~/.unimi-lan/lan join
   ```

4. 在 Mac 另开终端运行 `~/.unimi-lan/lan invite`。五分钟内将一次性邀请码直接粘贴进 WSL 的等待输入处。输入不回显。不要通过聊天、日志或命令行参数传递。WSL 显示配对确认后运行 `~/.unimi-lan/lan serve`，保持前台运行。后续重启同一实例只需 serve。

5. 两端各开另一个终端，分别运行下面的命令。先在两端完成 grant，再做 check。控制模式只核实在线状态和工作区可见性。每端只给对方授予本轮整个 sample 目录的读取权，请勿放入私人资料。无需授予写入、终端或系统管理权限。

   ```bash
   ~/.unimi-lan/lan grant
   ~/.unimi-lan/lan status
   ~/.unimi-lan/lan check
   ```

如需在 Mac 菜单单独查看实验 Home，服务启动后可用 `open -n -g /Applications/Unimi.app --args -base "$HOME/.unimi-lan"` 临时打开第二个 U 图标，退出时只关闭该实验菜单。原有常驻菜单仍连接自己的后端。

### Windows 托盘

WSL 服务启动后，在解压目录的 PowerShell 运行 `.\Start-Unimi.ps1 -Distro Ubuntu`。如需选择特定普通账户，追加 `-LinuxUser me` 并确保与安装者相同。启动器查询该发行版的用户主目录，检查服务，再打开同目录的 UnimiTray.exe。若系统限制脚本，使用以下直接调用方式，无需更改执行策略。示例中的 /home/me 替换为 WSL 中 `echo "$HOME"` 的实际输出。

```powershell
$base = "/home/me/.unimi-lan"
.\unimi-wsl-helper.exe status --distro Ubuntu --home "$base/Home" --unimi "$base/bin/unimi"
.\UnimiTray.exe -distro Ubuntu -home "$base/Home" -unimi "$base/bin/unimi"
```

托盘每 30 秒和手动刷新时调用 status，显示工作区、权限、线路和错误。退出托盘不会停止服务。调用 wsl.exe 可能唤醒已停止的发行版，结束实验时先退出托盘。Helper 的 status、import 和 serve 均支持 `--user me`，托盘对应 `-user me`。

### 开启双向文件验证

确认 WSL 已拥有可从 Mac 访问的同网地址。两端用 Ctrl+C 停止联调服务，按相同顺序填入 Mac 和 WSL 的实际 IPv4 地址。只使用本工具生成的实验配置。configure 会备份并重新生成该配置，保留节点身份和授权，不合并手写配置。

```bash
~/.unimi-lan/lan configure 192.168.50.10 192.168.50.20
~/.unimi-lan/lan serve
```

两端再次分别运行 `~/.unimi-lan/lan check`。应返回对端名称、16384 字节、lan、实际网卡和地址。撤权时，在来源端运行 `~/.unimi-lan/lan revoke`，对端再次读取应被拒绝。反向需单独撤权。关停后只传入 Mac IP 运行 configure 可恢复控制模式。禁止为绕过检查把跨网回连放宽为文件通道。

### 导入与启动

此步骤为可选操作。建议使用独立的 Imports 目录，保留原有配对和样本目录。选择本机普通目录，保存未提交的编辑，确认 Linux 端剩余空间。导入会复制整个目录，包括隐藏文件。不会执行 Git 忽略规则或自动隐藏凭据。不要导入包含凭据、未获授权数据或敏感配置的项目。

```powershell
$base = "/home/me/.unimi-lan"
.\unimi-wsl-helper.exe import --distro Ubuntu --source "C:\Users\me\Documents\My Project" --home "$base/Imports" --unimi "$base/bin/unimi"
.\unimi-wsl-helper.exe serve --distro Ubuntu --home "$base/Imports" --unimi "$base/bin/unimi" --import "<完整 import_id>"
```

导入返回 import_id 和 Linux 工作目录。上面的 serve 在当前终端前台运行独立服务，使用已导入的副本。它不自动向 Mac 发布该目录。Linux Home 须归当前用户所有、权限为 0700、路径不经过符号链接，文件系统应为 ext4、Btrfs、XFS 或 F2FS。网络路径、目录联接和不支持的重解析点拒绝导入。

## 验证与限制

### 文件和权限

归档经 wsl.exe 标准输入流式传入。核对回执路径、空目录、Unicode、带空格文件名及内容，失败时不替换已有导入。显式本机导入允许超过 64 MiB 的文件，不改变跨节点整取限制。没有卷影快照保证，私有副本不会自动同步或反向写回 Windows 原件。

### 构建包与限制

在 GitHub Actions 的 Platform packages 页面选择成功运行，下载对应平台的 ZIP。普通构建包保留一天，超出仓库临时存储限制时会跳过上传。正式版本在 GitHub Releases 下载，可用 SHA256SUMS 核对文件。ZIP 中的 REVISION 记录源码提交号。

一台标准 Linux 主机负责测试和交叉编译。Windows、Mac 测试程序只做交叉编译，平台交互、WSL2、NTFS 和 Hyper-V 防火墙需实机验证。Mac 包内有 Unimi.app，采用 Go 链接器生成的 arm64 可执行文件，未做 Apple 开发者签名或公证，系统可能限制打开。菜单默认使用 AgentENV 后端。

双机实验不连接生产协调节点。日后接入协调节点需统一初始主体与配对关系，禁止自动合并两个已有身份。
