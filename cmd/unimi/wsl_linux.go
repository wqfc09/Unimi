//go:build linux

package main

import (
	"encoding/json"

	"github.com/spf13/cobra"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/internal/app"
	"github.com/wqfc09/unimi/internal/wslhelper"
)

func registerWSLCommand(root *cobra.Command, home *string) {
	wsl := &cobra.Command{Use: "wsl", Short: "接收和运行 Windows Helper 导入的工作副本"}
	wsl.AddCommand(&cobra.Command{Use: "receive", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		receipt, err := wslhelper.Receive(cmd.Context(), *home, cmd.InOrStdin())
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(receipt)
	}})
	wsl.AddCommand(&cobra.Command{Use: "status", Short: "查询当前 Home 的本机工作区与节点状态", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if err := wslhelper.CheckHome(*home); err != nil {
			return err
		}
		return execute(cmd, *home, op.Request{Name: "local.status", Args: json.RawMessage(`{}`)})
	}})
	var imported string
	serve := &cobra.Command{Use: "serve", Short: "从已导入的副本前台启动当前节点", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		workspace, err := wslhelper.Workspace(*home, imported)
		if err != nil {
			return err
		}
		return app.ServeWithOptions(cmd.Context(), *home, "", workspace, false, app.ServeOptions{})
	}}
	serve.Flags().StringVar(&imported, "import", "", "本 Home 中已完成的 import_id")
	_ = serve.MarkFlagRequired("import")
	wsl.AddCommand(serve)
	root.AddCommand(wsl)
}
