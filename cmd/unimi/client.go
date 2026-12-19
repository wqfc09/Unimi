package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/internal/app"
)

func clientCommand(home *string) *cobra.Command {
	group := &cobra.Command{Use: "client", Short: "经私有本机主人入口管理独立API key客户端"}
	var label, principal, profile, scope string
	var ttl time.Duration
	issue := &cobra.Command{Use: "issue", Short: "为一个新客户端签发API key，仅秘密输出一次", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		var scopes []authz.TokenScope
		if err := json.Unmarshal([]byte(scope), &scopes); err != nil {
			return printResult(cmd, op.Result{Err: errs.New(errs.InvalidInput, "invalid_client_scopes", "--scopes必须是JSON范围数组")})
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
		defer cancel()
		issued, err := app.IssueClientKey(ctx, *home, authz.TokenIssueOptions{Label: label, Principal: principal, RunProfile: profile, Scopes: scopes, ExpiresAt: time.Now().Add(ttl)})
		if err != nil {
			return printResult(cmd, op.Result{Err: errs.Normalize(err)})
		}
		structured, _ := cmd.Root().PersistentFlags().GetBool("json")
		if structured {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(issued)
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), issued.Key)
		return err
	}}
	issue.Flags().StringVar(&label, "label", "", "客户端名称")
	issue.Flags().StringVar(&principal, "principal", "", "已有用户Principal；省略时使用本机主人")
	issue.Flags().StringVar(&profile, "profile", "read_only", "default或read_only")
	issue.Flags().StringVar(&scope, "scopes", "", "JSON范围数组，每项workspace或node与risk")
	issue.Flags().DurationVar(&ttl, "ttl", 24*time.Hour, "本次key有效期，必须大于零")
	_ = issue.MarkFlagRequired("label")
	_ = issue.MarkFlagRequired("scopes")
	list := &cobra.Command{Use: "list", Short: "只列独立API key客户端元数据，不返回key或哈希", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
		defer cancel()
		result, err := app.ListClientKeys(ctx, *home)
		if err != nil {
			return err
		}
		return printResult(cmd, result)
	}}
	revoke := &cobra.Command{Use: "revoke <client_id>", Short: "撤销指定API key客户端，不影响其他客户端", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
		defer cancel()
		result, err := app.RevokeClientKey(ctx, *home, args[0])
		if err != nil {
			return err
		}
		return printResult(cmd, result)
	}}
	loginLink := &cobra.Command{Use: "login-link", Short: "生成一次性浏览器登录链接（10分钟内有效，只能用一次）", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
		defer cancel()
		result, err := app.RequestLoginLink(ctx, *home)
		if err != nil {
			return err
		}
		structured, _ := cmd.Root().PersistentFlags().GetBool("json")
		if structured || result.Err != nil {
			return printResult(cmd, result)
		}
		var link app.LoginLink
		encoded, _ := json.Marshal(result.Data)
		if err := json.Unmarshal(encoded, &link); err != nil || link.URL == "" {
			return printResult(cmd, result)
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), link.URL)
		return err
	}}
	group.AddCommand(issue, list, revoke, loginLink)
	return group
}
