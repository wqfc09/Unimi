package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/internal/app"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := command().ExecuteContext(ctx); err != nil {
		if _, printed := err.(printedError); !printed {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
}

func command() *cobra.Command {
	var home, node, key, workspace, peerListen, clientListen, mcpListen, target string
	var peerRoutes, sshFrom, sshTo []string
	var terminalConfig, restoreConfig string
	var demo bool
	root := &cobra.Command{Use: "unimi", Short: "Unimi 本机开发运行入口", Version: "0.1.0-alpha-dev", SilenceUsage: true, SilenceErrors: true, TraverseChildren: true}
	root.PersistentFlags().StringVar(&home, "home", "", "明确指定本次运行的Home")
	root.PersistentFlags().BoolP("verbose", "v", false, "错误中显示reason与next_actions")
	root.PersistentFlags().Bool("json", false, "仅输出完整JSON结果，省略标准错误中的重复摘要")
	_ = root.MarkPersistentFlagRequired("home")
	serve := &cobra.Command{Use: "serve", Short: "启动本机Unix socket服务", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		routes := make(map[string]string)
		for _, route := range peerRoutes {
			peer, address, ok := strings.Cut(route, "=")
			if !ok || peer == "" || address == "" {
				return fmt.Errorf("--peer需要node=wss://host:port/node格式")
			}
			if _, exists := routes[peer]; exists {
				return fmt.Errorf("--peer重复指定节点%s", peer)
			}
			routes[peer] = address
		}
		return app.ServeWithOptions(cmd.Context(), home, node, workspace, demo, app.ServeOptions{SSHFrom: sshFrom, SSHTo: sshTo, RestoreConfig: restoreConfig, TerminalConfig: terminalConfig, PeerListen: peerListen, PeerRoutes: routes, ClientListen: clientListen, MCPListen: mcpListen})
	}}
	serve.Flags().StringVar(&node, "node", "", "本节点标识；省略时读取配置，新Home默认node_local")
	serve.Flags().StringVar(&workspace, "workspace", "", "为本机文件与命令插件显式指定根目录（无Agent沙箱）")
	serve.Flags().StringVar(&restoreConfig, "restore-config", "", "允许其他节点请求恢复的 TOML 授权配置，默认关闭")
	serve.Flags().StringVar(&terminalConfig, "terminal-config", "", "显式启用个人终端的 TOML 配置文件，默认关闭")
	serve.Flags().StringArrayVar(&sshFrom, "ssh-from", nil, "允许指定节点经节点通道连接本机 run/unimissh.sock，可重复")
	serve.Flags().StringArrayVar(&sshTo, "ssh-to", nil, "为指定节点开放本机同用户 run/ssh-node_名称.sock，可重复")
	serve.Flags().StringVar(&peerListen, "peer-listen", "", "临时覆盖[listen].peer（节点面，TLS配对与节点通道），例如127.0.0.1:17420")
	serve.Flags().StringArrayVar(&peerRoutes, "peer", nil, "临时覆盖[[peers]]：node=wss://host:port/node；可重复，不持久化")
	serve.Flags().StringVar(&clientListen, "client-listen", "", "临时覆盖[listen].client（客户端面：前端、/api、/mcp、OAuth），仅回环，例如127.0.0.1:17430")
	serve.Flags().StringVar(&mcpListen, "mcp-listen", "", "--client-listen的旧名")
	_ = serve.Flags().MarkDeprecated("mcp-listen", "请改用--client-listen")
	serve.Flags().BoolVar(&demo, "demo", false, "加载echo测试插件，用于阶段A/B链路验证")
	invoke := &cobra.Command{Use: "invoke <operation> [json]", Short: "按统一操作契约调用服务", Args: cobra.RangeArgs(1, 2), RunE: func(cmd *cobra.Command, args []string) error {
		raw := json.RawMessage(`{}`)
		if len(args) == 2 {
			raw = json.RawMessage(args[1])
		}
		request := op.Request{Name: args[0], Args: raw, IdempotencyKey: key}
		if target == "" {
			return execute(cmd, home, request)
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 65*time.Second)
		defer cancel()
		result, err := app.CallNode(ctx, home, target, request)
		if err != nil {
			return err
		}
		return printResult(cmd, result)
	}}
	invoke.Flags().StringVar(&key, "key", "", "幂等键（keyed操作必填）")
	invoke.Flags().StringVar(&target, "target", "", "调用本次serve显式路由中的目标node_；省略时调用本机")
	trace := &cobra.Command{Use: "trace <op_id>", Short: "读取持久化调用树", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		raw, _ := json.Marshal(map[string]string{"op": args[0]})
		return execute(cmd, home, op.Request{Name: "op.trace", Args: raw})
	}}
	cancel := &cobra.Command{Use: "cancel <work_id>", Short: "请求取消长任务", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		raw, _ := json.Marshal(map[string]string{"work": args[0]})
		return execute(cmd, home, op.Request{Name: "work.cancel", Args: raw})
	}}

	reload := &cobra.Command{Use: "reload", Short: "验证并应用本节点config.toml", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return execute(cmd, home, op.Request{Name: "config.reload"})
	}}
	root.AddCommand(serve, invoke, trace, cancel, reload, clientCommand(&home), keynodeCommand(&home), secretCommand(&home))
	registerWSLCommand(root, &home)
	for _, namespace := range []string{"fs", "exec", "plugin", "hub", "tools", "op", "work", "config", "inbox", "node", "workspace", "snapshot", "path", "authz", "session", "plan", "note"} {
		entry := catalogCommand(namespace, root, &home)
		if namespace == "node" {
			pairingCommands(entry, &home)
		}
		root.AddCommand(entry)
	}
	return root
}

func execute(cmd *cobra.Command, home string, request op.Request) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), 65*time.Second)
	defer cancel()
	result, err := app.Call(ctx, home, request)
	if err != nil {
		return err
	}
	return printResult(cmd, result)
}

func printResult(cmd *cobra.Command, result op.Result) error {
	structured, _ := cmd.Root().PersistentFlags().GetBool("json")
	encoder := json.NewEncoder(cmd.OutOrStdout())
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(result); err != nil {
		return err
	}
	if result.Err != nil {
		if structured {
			return printedError{result.Err}
		}
		verbose, _ := cmd.Root().PersistentFlags().GetBool("verbose")
		return operationError(result.Err, verbose)
	}
	return nil
}
