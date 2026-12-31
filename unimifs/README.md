# UnimiFS

Go 1.26.1。宿主决定用户能打开哪个项目，向调用方交付一个 `unimifs.Directory`。在本机使用目录只需 Go 标准库。可选的 `sshfs` 子包使用 x/sys 和消费端的外部 SSHFS，要求宿主提供已授权的 SFTP 流。整个模块不导入 Unimi 的 internal、Core、插件或账号代码。

## 在另一个项目使用

保留本目录的 go.mod、go.sum 和 LICENSE。开发期在消费方 go.mod 指向此模块的本地副本，路径相对于消费方 go.mod。

~~~go
require github.com/wqfc09/unimi/unimifs v0.0.0

replace github.com/wqfc09/unimi/unimifs => ../unimifs
~~~

下面的函数由宿主调用。项目根必须来自宿主已批准的绑定，文件名可以来自 UI 或工具。跨项目时重新打开对应根。若授权只覆盖几个文件，宿主还须在列举和访问时限制文件范围。

~~~go
package workspace

import (
    "context"
    "os"

    "github.com/wqfc09/unimi/unimifs"
)

func preview(ctx context.Context, project string) ([]byte, bool, error) {
    root, err := os.OpenRoot(project)
    if err != nil {
        return nil, false, err
    }
    defer root.Close()
    var d unimifs.Directory = unimifs.Local{Root: root}
    return d.ReadRange(ctx, "资料/研究 B.md", 0, 4096)
}
~~~

| 调用 | 约定 |
| --- | --- |
| List(ctx, name) | 单层，按名称排序，返回 Name、IsDir、Size、ModTime。本地跳过链接、特殊文件和交付暂存名，不读文件正文 |
| Stat(ctx, name) | 目录大小统一为 0。路径用 / 分隔，根为 .，拒绝绝对路径、.. 和末级符号链接。os.Root 限制路径解析范围 |
| ReadRange(ctx, name, offset, length) | 返回原始字节、是否到达文件末尾、错误。负参数报错，偏移达到或超过末尾时返回空和 true，零长度按当前位置判断。单文件及单次读取最多 64 MiB |
| OpenSource(root, name) | 本地普通文件，调用方关闭句柄 |
| ReceiveNew(ctx, root, name, size, receive) | 独立的本机仅新增操作。宿主显式授权后才应调用。接收完成、核对长度并同步后以硬链接发布，不覆盖同名文件 |

文本预览由调用方按编码切分，下一次偏移按实际消费的字节数前进。跨次读取没有快照保证。取消检查在本地批次之间进行，不能中断已进入内核的阻塞 I/O。Directory 不持有凭据，也不授予创建文件的能力。

## 独立项目操作

`view` 可单独冻结、派生、封存和验证目录。`ledger` 还需要宿主提供私有目录与专用 SQLite 连接。备份与恢复使用注册名为 `sqlite` 的驱动。Unimi 仓库中的 `cmd/unimifs` 已装配现有驱动，可直接运行，不需要启动节点服务。支持 macOS 和 Linux，Windows 走 WSL2。

### 从原件派生并合入

在 Unimi 仓库根执行以下示例。需要 Go 1.26、Python 3、已锁定的 Go 依赖和本机 `cmp`。只操作新建的临时目录，保留该目录供核对。所有目标使用独立的绝对路径。使用 Bash 或 zsh。

~~~sh
set -eu
demo=$(mktemp -d)
demo=$(cd "$demo" && pwd -P)
go build -o "$demo/unimifs" ./cmd/unimifs
mkdir "$demo/source"
printf seed > "$demo/source/data"
printf result > "$demo/expected"
unimifs_demo_project() { "$demo/unimifs" project "$@"; }
unimifs_demo_field() { python3 -c 'import json,sys; print(json.load(sys.stdin)[sys.argv[1]])' "$1"; }
db="$demo/store"
unimifs_demo_project init -root "$db" -kind plain -source "$demo/source"
unimifs_demo_project fork -root "$db" -session session1 -executor worker1 > "$demo/task.json"
branch=$(unimifs_demo_field ID < "$demo/task.json")
workdir=$(unimifs_demo_field Directory < "$demo/task.json")
printf result > "$workdir/data"
unimifs_demo_task() { unimifs_demo_project "$1" -root "$db" -branch "$branch" -session session1 -executor worker1; }
unimifs_demo_task checkpoint
pr=$(unimifs_demo_task propose | unimifs_demo_field ID)
version=$(unimifs_demo_project integrate -root "$db" -proposal "$pr" -test /usr/bin/cmp -- data "$demo/expected" | unimifs_demo_field Version)
unimifs_demo_project restore -root "$db" -version "$version" -dest "$demo/export"
test "$(cat "$demo/source/data")" = seed
cmp "$demo/export/data" "$demo/expected"
unimifs_demo_project backup -root "$db" -dest "$demo/point"
unimifs_demo_project recover -root "$demo/point" -dest "$demo/standby"
unimifs_demo_project head -root "$demo/standby"
printf '%s\n' "$demo"
~~~

把 `Directory` 交给运行者。`watch` 需要和 `checkpoint` 相同的绑定，默认每两秒完整核对一次，前台运行，错误即停。保存前暂停写入，可带 `-expect` 限定原分支头。协调者可以重复传 `-proposal`，测试程序必须可信且不能改动候选。测试在隔离的候选副本中运行，沿用本机用户的权限和环境。合入推进账本主线，保留原件。主线变化后从新基线重新派生，重新检查原草稿的改动。

### 选用 Git 或混合项目

- `-kind git` 要求本机 Git 和可信、具有完整历史的仓库。只取已提交的 HEAD，任务使用独立 Git 仓库。`unimifs_demo_project relay -root "$db" -version "$version" -dest "$demo/transfer.bundle"` 只将指定提交及可达历史发布到获准的新文件。先核准整段历史可交付。包上限 64 MiB，目标卷须支持硬链接。不能复现的空目录会导致验证失败。接收方独立克隆并核对返回的 `Commit`。正式上游推送由宿主另行处理。
- `-kind hybrid -data datasets -data assets` 将未被 Git 跟踪的数据子目录和固定提交一起保存。两个目录均需存在且不重叠。混合版本必须整体恢复，不能用纯 Git 中转。普通文件上限 64 MiB，超限数据应保留在受信执行机。
- 不向任务暴露私有库、原件或其他工作目录。CLI 信任本机系统用户，`-session` 和 `-executor` 用于匹配任务，无法防止同一系统用户冒充。宿主接入时从已验证的请求构造 `ledger.Binding`，在操作系统层单独限制进程与网络。

### 同步和接续

`project sync -source /私有库甲 -target /私有库乙` 只同步活动，依接收游标补传。跨机时由可信宿主通过已认证通道传递 `project events -root /私有库甲 -after 0` 的输出，接收端执行 `project receive -root /私有库乙 -origin 已授权来源ID`。每批最多 128 条，下一批使用接收方确认的 `Cursor`。同步不授予写权，也不传送文件或替代备份。

`backup` 导出所有已保存版本与协作记录。恢复点含明文，需在可信主机私密保管，用 restic 备份整个目录并记录准确快照。`recover` 只接收可信且已验证的完整恢复点，另建来源，旧授权失效。未保存目录和上次备份之后的修改不在其中。未合入的草稿按版本号取回，人工核对后从新主线派生。

## 可选前台挂载

~~~go
h := sshfs.Start(ctx, sshfs.Config{
    Binary: binary, Mountpoint: emptyDir,
    Open: openAuthorizedSFTP, Check: checkGrant,
})
if err := h.WaitReady(ctx); err != nil {
    return err
}
// 在此使用挂载目录。停止前先关闭文件和占用目录的程序。
return h.Unmount(ctx)
~~~

- Open 的签名是 `func(context.Context) (io.ReadWriteCloser, error)`，Check 是可选的 `func(context.Context) error`。Open 与 Check 必须响应取消，流的 Close 负责中断读写。挂载目录须为独立的空目录，与同机导出根互不包含。
- Status 返回当前状态、来源名称、后端、挂载点和错误。WaitReady 仅在挂载身份和根元数据检查通过后返回成功。等待者超时只结束此次等待，宿主仍须取消挂载上下文或调用 Unmount。Wait 等到整个前台任务结束。
- 释放占用后可在 busy 状态再次调用 Unmount。失联后须重新启动、重新打开文件。已读入的内容和操作系统缓存无法收回。管理器不自动重挂、不强制卸载。
- Linux 使用 FUSE 与 fusermount3 或 fusermount。macOS 请求 macFUSE FSKit，实际兼容性仍待验证。Windows 挂载在 WSL2 内运行 Linux 构建。

在模块目录执行 `GOWORK=off go test -race ./...` 可独立验证。真实挂载需要操作系统环境和外部工具，单元测试不会自行安装它们。
