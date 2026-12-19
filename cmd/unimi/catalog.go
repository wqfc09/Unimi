package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/internal/app"
)

// catalogCommand 在执行时读取节点目录，离线帮助只展示通用入口。
func catalogCommand(namespace string, root *cobra.Command, home *string) *cobra.Command {
	entry := &cobra.Command{Use: namespace + " [operation]", Short: "从运行中的节点发现 " + namespace + " 操作", DisableFlagParsing: true}
	entry.RunE = func(cmd *cobra.Command, args []string) error {
		bootstrap := &cobra.Command{FParseErrWhitelist: cobra.FParseErrWhitelist{UnknownFlags: true}}
		bootstrap.Flags().AddFlagSet(root.PersistentFlags())
		bootstrap.Flags().BoolP("help", "h", false, "")
		if err := bootstrap.ParseFlags(args); err != nil {
			return err
		}
		help := false
		for _, arg := range args {
			help = help || arg == "--help" || arg == "-h"
		}
		if *home == "" {
			if help || len(args) == 0 {
				return offlineHelp(cmd, namespace)
			}
			return fmt.Errorf("required flag(s) \"home\" not set")
		}
		// 保留已有的 work <work_id> 入口。
		positional := bootstrap.Flags().Args()
		if namespace == "work" && len(positional) == 1 && strings.HasPrefix(positional[0], "w_") {
			raw, _ := json.Marshal(map[string]string{"work": positional[0]})
			return execute(cmd, *home, op.Request{Name: "work.status", Args: raw})
		}
		ctx, stop := context.WithTimeout(cmd.Context(), 10*time.Second)
		defer stop()
		result, err := app.Call(ctx, *home, op.Request{Name: "tools.search"})
		if err != nil {
			if help {
				return offlineHelp(cmd, namespace)
			}
			return err
		}
		if result.Err != nil {
			return printResult(cmd, result)
		}
		data, err := json.Marshal(result.Data)
		if err != nil {
			return err
		}
		var descriptions []op.Description
		if err := json.Unmarshal(data, &descriptions); err != nil {
			return err
		}
		generatedRoot := &cobra.Command{Use: "unimi", SilenceUsage: true, SilenceErrors: true}
		generatedRoot.PersistentFlags().AddFlagSet(root.PersistentFlags())
		generatedRoot.SetOut(cmd.OutOrStdout())
		generatedRoot.SetErr(cmd.ErrOrStderr())
		generated := &cobra.Command{Use: namespace, Short: "当前节点可发现的 " + namespace + " 操作", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
		generatedRoot.AddCommand(generated)
		for _, description := range descriptions {
			if !strings.HasPrefix(description.Name, namespace+".") {
				continue
			}
			parts := strings.Split(strings.TrimPrefix(description.Name, namespace+"."), ".")
			parent := generated
			for _, name := range parts[:len(parts)-1] {
				var child *cobra.Command
				for _, candidate := range parent.Commands() {
					if candidate.Name() == name {
						child = candidate
						break
					}
				}
				if child == nil {
					child = &cobra.Command{Use: name}
					parent.AddCommand(child)
				}
				parent = child
			}
			parent.AddCommand(operationCommand(parts[len(parts)-1], description, home))
		}
		generatedRoot.SetArgs(append([]string{namespace}, args...))
		return generatedRoot.ExecuteContext(cmd.Context())
	}
	return entry
}

func offlineHelp(cmd *cobra.Command, namespace string) error {
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "用法: unimi --home <Home> %s <operation> [参数]\n\n连接运行中的节点后，按当前已加载的操作生成子命令和参数帮助。\n原始调用: unimi --home <Home> invoke <operation> '[JSON]'\n", namespace)
	return err
}

func operationCommand(name string, description op.Description, home *string) *cobra.Command {
	command := &cobra.Command{Use: name, Short: description.Summary, Args: cobra.NoArgs}
	properties, _ := description.InputSchema["properties"].(map[string]any)
	names := make([]string, 0, len(properties))
	for field := range properties {
		names = append(names, field)
	}
	sort.Strings(names)
	required := map[string]bool{}
	if fields, ok := description.InputSchema["required"].([]any); ok {
		for _, field := range fields {
			required[field.(string)] = true
		}
	}
	for _, field := range names {
		property := properties[field].(map[string]any)
		doc, _ := property["description"].(string)
		if doc == "" {
			doc = field
		}
		doc += fmt.Sprintf(" (%v)", property["type"])
		if required[field] {
			doc += "；必填"
		}
		if values, ok := property["enum"]; ok {
			doc += fmt.Sprintf("；可选 %v", values)
		}
		if value, ok := property["default"]; ok {
			doc += fmt.Sprintf("；默认 %v", value)
		}
		command.Flags().String(field, "", doc)
		if parameterType(property) == "boolean" {
			command.Flags().Lookup(field).NoOptDefVal = "true"
		}
	}
	var key string
	command.Flags().StringVar(&key, "key", "", "幂等键（keyed操作必填）")
	if description.Name == "config.test" {
		command.Use += " [path]"
		command.Args = cobra.MaximumNArgs(1)
	}
	command.RunE = func(cmd *cobra.Command, positional []string) error {
		values := map[string]any{}
		for _, name := range names {
			if !cmd.Flags().Changed(name) {
				continue
			}
			text, _ := cmd.Flags().GetString(name)
			property := properties[name].(map[string]any)
			var value any = text
			if parameterType(property) != "string" {
				// 复合参数使用 JSON；标签约束统一由服务端输入边界检查。
				decoder := json.NewDecoder(strings.NewReader(text))
				decoder.UseNumber()
				err := decoder.Decode(&value)
				var extra any
				if err != nil || decoder.Decode(&extra) != io.EOF {
					return printResult(cmd, op.Result{Err: errs.New(errs.InvalidInput, "invalid_arguments", "参数 --"+name+" 必须是有效 JSON")})
				}
			}
			values[name] = value
		}
		if len(positional) > 0 {
			if cmd.Flags().Changed("path") {
				return printResult(cmd, op.Result{Err: errs.New(errs.InvalidInput, "invalid_arguments", "path 只能用位置参数或 --path 指定一次")})
			}
			values["path"] = positional[0]
		}
		raw, err := json.Marshal(values)
		if err != nil {
			return err
		}
		return execute(cmd, *home, op.Request{Name: description.Name, Args: raw, IdempotencyKey: key})
	}
	return command
}

func parameterType(property map[string]any) string {
	if name, ok := property["type"].(string); ok {
		return name
	}
	if names, ok := property["type"].([]any); ok {
		for _, name := range names {
			if name != "null" {
				return name.(string)
			}
		}
	}
	return ""
}

// printedError 保留失败退出状态，避免 JSON 输出后再输出一遍人类错误。
type printedError struct{ error }

func operationError(failure *errs.Error, verbose bool) error {
	message := fmt.Sprintf("✗ %s: %s", failure.Code, failure.Message)
	if failure.Op != "" {
		message += "  (" + failure.Op.Short() + ")"
	}
	if verbose {
		message += "\nreason: " + failure.Reason
		for _, action := range failure.NextActions {
			args, _ := json.Marshal(action.Args)
			message += fmt.Sprintf("\nnext_actions: %s %s — %s", action.Op, args, action.Why)
		}
	}
	return fmt.Errorf("%s", message)
}
