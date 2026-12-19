package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/wqfc09/unimi/internal/app"
)

func keynodeCommand(home *string) *cobra.Command {
	group := &cobra.Command{Use: "keynode", Short: "按Home配置初始化或恢复本机密钥库"}
	initialize := &cobra.Command{Use: "initialize", Short: "创建新的密钥库并输出一次性恢复材料；使用前须妥善保存", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return app.KeynodeInitialize(cmd.Context(), *home, func(result app.KeynodeInitialization) error { return json.NewEncoder(cmd.OutOrStdout()).Encode(result) })
	}}
	var backupPath string
	recover := &cobra.Command{Use: "recover", Short: "从密文备份恢复新目录；恢复密钥从标准输入读取", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		f, err := os.Open(backupPath)
		if err != nil {
			return err
		}
		defer f.Close()
		backup, err := io.ReadAll(io.LimitReader(f, (16<<20)+1))
		if err != nil {
			return err
		}
		recovery, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1025))
		if err != nil {
			return err
		}
		defer clear(recovery)
		if len(recovery) > 1024 {
			return fmt.Errorf("恢复密钥过长")
		}
		if err := app.KeynodeRecover(cmd.Context(), *home, backup, strings.TrimSpace(string(recovery))); err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]bool{"recovered": true})
	}}
	recover.Flags().StringVar(&backupPath, "backup", "", "密文备份文件路径")
	_ = recover.MarkFlagRequired("backup")
	group.AddCommand(initialize, recover)
	return group
}

func secretCommand(home *string) *cobra.Command {
	group := &cobra.Command{Use: "secret", Short: "经私有本机主人入口管理秘密；值不放命令行参数"}
	for _, action := range []string{"set", "delete", "list", "backup"} {
		var ref string
		command := &cobra.Command{Use: action, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			input := app.SecretAdminRequest{Ref: ref}
			if action == "set" {
				value, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), (1<<20)+1))
				if err != nil {
					return err
				}
				defer clear(value)
				if len(value) > 1<<20 {
					return fmt.Errorf("秘密值超过1MiB")
				}
				input.Value = value
			}
			result, err := app.ManageSecrets(cmd.Context(), *home, action, input)
			if err != nil {
				return err
			}
			if action == "backup" {
				if len(result.Backup) == 0 {
					return fmt.Errorf("密钥库备份为空")
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), string(result.Backup))
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		}}
		if action == "set" || action == "delete" {
			command.Flags().StringVar(&ref, "ref", "", "精确secret://引用")
			_ = command.MarkFlagRequired("ref")
		}
		group.AddCommand(command)
	}
	var ref string
	var fd int
	sshPassword := &cobra.Command{Use: "ssh-password", Short: "把已授权的 SSH 密码交付给继承的匿名管道写端", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return app.DeliverSSHPassword(cmd.Context(), *home, ref, fd)
	}}
	sshPassword.Flags().StringVar(&ref, "ref", "", "精确的 secret://ssh/ 引用")
	sshPassword.Flags().IntVar(&fd, "fd", -1, "继承的匿名管道写端文件描述符（至少为 3）")
	_ = sshPassword.MarkFlagRequired("ref")
	_ = sshPassword.MarkFlagRequired("fd")
	group.AddCommand(sshPassword)
	return group
}
