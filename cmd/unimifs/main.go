// unimifs 通过 UnimiSSH 取送文件，也可显式选择 rclone 只读取件。
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/wqfc09/unimi/internal/unimifs/rclonedir"
	"github.com/wqfc09/unimi/internal/unimifs/sftpdir"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		if err == flag.ErrHelp {
			return
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) > 0 && args[0] == "project" {
		return runProject(ctx, args[1:], os.Stdin, out)
	}
	var dir sftpdir.Directory
	flags := flag.NewFlagSet("unimifs", flag.ContinueOnError)
	var node nodeSource
	flags.StringVar(&node.Home, "home", "", "消费端运行中的 Unimi Home 绝对路径")
	flags.StringVar(&node.Node, "node", "", "已配对的目标节点 ID")
	flags.StringVar(&node.Workspace, "workspace", "", "目标节点授权的工作区 ID")
	flags.StringVar(&dir.Target.Address, "addr", "", "UnimiSSH 地址 host:port 或 unix:/绝对路径")
	flags.StringVar(&dir.Target.User, "user", "", "获准的 SSH 用户名")
	flags.StringVar(&dir.Target.IdentityFile, "identity", "", "客户端 SSH 私钥文件")
	flags.StringVar(&dir.Target.HostPublicKeyFile, "host-key", "", "预先核对的服务端公钥文件")
	binary := flags.String("rclone", "", "只读模式，指定 rclone 程序绝对路径")
	config := flags.String("config", "", "rclone 配置文件绝对路径")
	remote := flags.String("remote", "", "drive 或 local 类型的 remote:子目录，local 从配置文件所在目录起算")
	sshfs := flags.String("sshfs", "", "只读挂载所用的 sshfs 程序绝对路径")
	local := flags.String("root", "", "本机根目录绝对路径，get 与 put 必填")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "unimifs [选项] list 远端目录 | get 远端文件 本地文件 | put 本地文件 远端文件 | mount 空目录\n使用相对路径，. 表示服务端授权根目录。仅新增不覆盖，单文件最多 64 MiB。")
		fmt.Fprintln(flags.Output(), "本机私有版本库参见 unimifs project -help。")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	action := flags.Arg(0)
	var drive *rclonedir.Directory
	rcloneMode := *binary != "" || *config != "" || *remote != ""
	if node.Home != "" || node.Node != "" || node.Workspace != "" {
		if !filepath.IsAbs(node.Home) || node.Node == "" || node.Workspace == "" || rcloneMode || dir.Target.Address != "" || dir.Target.User != "" || dir.Target.IdentityFile != "" || dir.Target.HostPublicKeyFile != "" {
			return fmt.Errorf("工作区模式只需 -home、-node 和 -workspace，不能混用 SSH 凭据或 rclone")
		}
		return node.run(ctx, flags, *local, *sshfs, out)
	}
	if action == "mount" || *sshfs != "" {
		if action != "mount" || flags.NArg() != 2 || *local != "" || rcloneMode || *sshfs == "" {
			return fmt.Errorf("只读挂载需要 SSH 选项、-sshfs 和 mount 空目录，不能混用 -root 或 rclone")
		}
		return dir.StartMount(ctx, *sshfs, flags.Arg(1)).Wait()
	}
	if rcloneMode {
		if dir.Target.Address != "" || dir.Target.User != "" || dir.Target.IdentityFile != "" || dir.Target.HostPublicKeyFile != "" || (action != "get" && action != "list") {
			return fmt.Errorf("rclone 仅读取普通目录，不能与 SSH 选项混用，只支持 list 和 get")
		}
		var err error
		drive, err = rclonedir.Open(ctx, *binary, *config, *remote)
		if err != nil {
			return err
		}
	} else if dir.Target.Address == "" || dir.Target.User == "" || dir.Target.IdentityFile == "" || dir.Target.HostPublicKeyFile == "" {
		return fmt.Errorf("须明确指定 -addr、-user、-identity 与 -host-key，详见 unimifs -help")
	}
	if action == "list" && flags.NArg() == 2 {
		if drive != nil {
			entries, err := drive.List(ctx, flags.Arg(1))
			if err != nil {
				return err
			}
			for _, entry := range entries {
				kind := "file"
				if entry.IsDir {
					kind = "dir"
				}
				if _, err := fmt.Fprintf(out, "%s\t%d\t%q\n", kind, entry.Size, entry.Name); err != nil {
					return err
				}
			}
			return nil
		}
		entries, err := dir.List(ctx, flags.Arg(1))
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if _, err := fmt.Fprintf(out, "%s\t%d\t%q\n", entry.Mode(), entry.Size(), entry.Name()); err != nil {
				return err
			}
		}
		return nil
	}
	if (action != "get" && action != "put") || flags.NArg() != 3 || !filepath.IsAbs(*local) {
		return fmt.Errorf("请检查命令、路径和 -root 参数，详见 unimifs -help")
	}
	root, err := os.OpenRoot(*local)
	if err != nil {
		return err
	}
	defer root.Close()
	if drive != nil {
		return drive.Get(ctx, flags.Arg(1), root, flags.Arg(2))
	}
	if action == "get" {
		return dir.Get(ctx, flags.Arg(1), root, flags.Arg(2))
	}
	return dir.Put(ctx, root, flags.Arg(1), flags.Arg(2))
}
