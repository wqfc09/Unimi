// 独立运行的个人 SSH 入口。不会随 Unimi 主进程启动。
package main

import (
	"context"
	"flag"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/wqfc09/unimi/core/core/face"
	"github.com/wqfc09/unimi/internal/unimissh"
)

func main() {
	var cfg unimissh.ServerConfig
	addr := flag.String("listen", "", "监听地址，支持 127.0.0.1:2222 或 unix:/绝对路径")
	flag.StringVar(&cfg.User, "user", "", "唯一允许登录的 SSH 用户名")
	flag.StringVar(&cfg.HostKeyFile, "host-key", "", "服务端主机私钥文件")
	flag.StringVar(&cfg.AuthorizedKeyFile, "authorized-key", "", "本人单个 SSH 公钥文件")
	flag.StringVar(&cfg.Root, "root", "", "SFTP 根目录与命令、终端起始目录，使用绝对路径")
	flag.StringVar(&cfg.CUAProgram, "cua-program", "", "允许桌面控制，指定无参数 CUA 程序的绝对路径，默认关闭")
	flag.BoolVar(&cfg.Exec, "exec", false, "允许以服务进程账号执行任意非交互 Bash 命令，可访问工作区以外的文件")
	flag.DurationVar(&cfg.WorkTimeout, "work-timeout", unimissh.DefaultWorkTimeout, "后台命令运行时限，0 使用默认值，最长 24h")
	flag.BoolVar(&cfg.Shell, "shell", false, "允许以服务进程账号打开交互 shell，可访问工作区以外的文件")
	flag.BoolVar(&cfg.SFTPRead, "sftp-read", false, "允许列目录、读取普通文件")
	flag.BoolVar(&cfg.SFTPCreate, "sftp-create", false, "允许新增文件，禁止覆盖")
	flag.Parse()
	if *addr == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var listener net.Listener
	var err error
	if path, ok := strings.CutPrefix(*addr, "unix:"); ok {
		if !filepath.IsAbs(path) {
			log.Fatal("本机套接字需要绝对路径")
		}
		listener, err = face.NewRegistry().ListenUnix(ctx, face.SSH, path, "unimissh")
	} else {
		listener, err = face.NewRegistry().ListenTCP(ctx, face.SSH, *addr, "unimissh")
	}
	if err != nil {
		log.Fatal(err)
	}
	if err := cfg.Serve(ctx, listener); err != nil {
		log.Fatal(err)
	}
}
