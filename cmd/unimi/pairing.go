package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/internal/app"
)

func pairingCommands(entry *cobra.Command, home *string) {
	var key, advertise, node string
	var ttl time.Duration
	invite := &cobra.Command{Use: "invite", Short: "经私有入口生成一次性邀请码（秘密输出）", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
		defer cancel()
		code, err := app.Invite(ctx, *home, key, advertise, ttl)
		if err != nil {
			return printResult(cmd, op.Result{Err: errs.Normalize(err)})
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), code)
		return err
	}}
	invite.Flags().StringVar(&key, "key", "", "本进程内有效的邀约请求键；重启后使用新键")
	invite.Flags().StringVar(&advertise, "advertise", "", "加入端实际连接的HTTPS地址；SSH转发地址由操作者明确填写")
	invite.Flags().DurationVar(&ttl, "ttl", 10*time.Minute, "有效期，最多10分钟")
	_ = invite.MarkFlagRequired("key")
	_ = invite.MarkFlagRequired("advertise")
	join := &cobra.Command{Use: "join", Short: "从stdin读取邀请码，验证回执后登记同一身份", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 8194))
		if err != nil {
			return err
		}
		if len(data) > 8193 {
			return printResult(cmd, op.Result{Err: errs.New(errs.InvalidInput, "invitation_invalid", "邀请码输入超过大小限制")})
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		receipt, err := app.Join(ctx, *home, node, strings.TrimSpace(string(data)))
		if err != nil {
			return printResult(cmd, op.Result{Err: errs.Normalize(err)})
		}
		encoder := json.NewEncoder(cmd.OutOrStdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(receipt)
	}}
	join.Flags().StringVar(&node, "node", "", "新Home的本机node_标识；已有身份必须一致")
	entry.AddCommand(invite, join)
}
