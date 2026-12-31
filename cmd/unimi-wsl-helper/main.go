package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"

	"github.com/spf13/cobra"
	"github.com/wqfc09/unimi/internal/wslhelper"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := command(systemWSL).ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func command(run wslhelper.Runner) *cobra.Command {
	root := &cobra.Command{Use: "unimi-wsl-helper", Short: "在 WSL 启动 Unimi 并导入 Windows 工作目录", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(&cobra.Command{Use: "list", Short: "列出 WSL 发行版及运行状态", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		result, err := wslhelper.List(cmd.Context(), run)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}})
	var from wslhelper.Target
	var source string
	importCmd := &cobra.Command{Use: "import", Short: "将 Windows 目录导入一个新的私有 WSL 副本", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		files, err := wslhelper.OpenSource(source)
		if err != nil {
			return err
		}
		defer files.Close()
		result, err := wslhelper.Import(cmd.Context(), run, from, files, cmd.ErrOrStderr())
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}}
	bindTarget(importCmd, &from)
	importCmd.Flags().StringVar(&source, "source", "", "Windows 源目录的绝对路径")
	_ = importCmd.MarkFlagRequired("source")

	var start wslhelper.Target
	var imported string
	serveCmd := &cobra.Command{Use: "serve", Short: "用已导入的工作副本在 WSL 前台启动 Unimi", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return wslhelper.Serve(cmd.Context(), run, start, imported, cmd.OutOrStdout(), cmd.ErrOrStderr())
	}}
	bindTarget(serveCmd, &start)
	serveCmd.Flags().StringVar(&imported, "import", "", "目标发行版中的 import_id")
	_ = serveCmd.MarkFlagRequired("import")
	var status wslhelper.Target
	statusCmd := &cobra.Command{Use: "status", Short: "查询指定 WSL Home 的 local.status", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return wslhelper.Status(cmd.Context(), run, status, cmd.OutOrStdout(), cmd.ErrOrStderr())
	}}
	bindTarget(statusCmd, &status)
	statusCmd.Flags().Bool("json", true, "输出 Linux unimi 的完整 JSON 结果")
	root.AddCommand(importCmd, serveCmd, statusCmd)
	return root
}

func bindTarget(cmd *cobra.Command, target *wslhelper.Target) {
	cmd.Flags().StringVar(&target.Distribution, "distro", "", "已安装的 WSL 发行版名")
	cmd.Flags().StringVar(&target.User, "user", "", "WSL 普通 Linux 用户名，省略时使用发行版默认用户")
	cmd.Flags().StringVar(&target.Home, "home", "", "WSL 内已存在的私有 Unimi Home 绝对路径")
	cmd.Flags().StringVar(&target.Unimi, "unimi", wslhelper.DefaultUnimiPath, "WSL 内 Linux 版 unimi 可执行文件的绝对路径")
	_ = cmd.MarkFlagRequired("distro")
	_ = cmd.MarkFlagRequired("home")
}
