package app

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"github.com/wqfc09/unimi/plugins/browser"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/internal/unimissh"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
)

//go:embed cloud_playwright.mjs
var browserScript string

// 执行节点只需已有的 Node、Playwright 和 Chrome。请求数据不参与 shell 或 JS 拼接。
func runPlaywright(ctx context.Context, client unimissh.ClientConfig, binding cloud.Binding, input browser.PlaywrightInput) (any, error) {
	u, err := url.Parse(input.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return nil, errs.New(errs.InvalidInput, "browser_url_invalid", "需要不含账号密码的 HTTP 或 HTTPS 地址")
	}
	// 通用调度器校验顶层参数。导航前先逐项校验步骤，避免前面的点击已生效才发现参数有误。
	for _, step := range input.Steps {
		if strings.TrimSpace(step.Selector) == "" || utf8.RuneCountInString(step.Selector) > 512 || utf8.RuneCountInString(step.Value) > 2048 {
			return nil, errs.New(errs.InvalidInput, "browser_step_invalid", "浏览器定位器须为 1 至 512 个字符，输入值最多 2048 个字符")
		}
		switch step.Action {
		case "fill", "press":
			if step.Value == "" {
				return nil, errs.New(errs.InvalidInput, "browser_step_invalid", "fill 和 press 需要提供非空输入值")
			}
		case "click", "wait":
			if step.Value != "" {
				return nil, errs.New(errs.InvalidInput, "browser_step_invalid", "click 与 wait 不接受输入值")
			}
		default:
			return nil, errs.New(errs.InvalidInput, "browser_step_invalid", "不支持的浏览器操作")
		}
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	if len(raw) > 32<<10 {
		return nil, errs.New(errs.InvalidInput, "browser_input_too_large", "单次浏览器指令上限为 32 KiB")
	}

	cmd := "exec " + shellQuote(binding.PlaywrightNode) + " --input-type=module - " + shellQuote(binding.PlaywrightModule) + " " + base64.StdEncoding.EncodeToString(raw) + " <<'UNIMI_PLAYWRIGHT'\n" + browserScript + "\nUNIMI_PLAYWRIGHT"
	ctx, cancel := context.WithTimeout(ctx, 55*time.Second)
	defer cancel()
	out, err := client.Run(ctx, cmd)
	var result struct {
		Stage     string  `json:"stage,omitempty"`
		Completed int     `json:"completed"`
		Text      *string `json:"text,omitempty"`
		Count     *int    `json:"count,omitempty"`
		Truncated bool    `json:"truncated"`
	}
	if err != nil || out.Truncated || json.Unmarshal([]byte(out.Stdout), &result) != nil || out.ExitCode != 0 || result.Stage != "" || (result.Text == nil && result.Count == nil) {
		failure := errs.New(errs.Unavailable, "browser_action_failed", "浏览器未返回预期结果，请检查执行节点的 Chrome、Playwright 和目标元素").With("stage", result.Stage).With("completed", result.Completed)
		if len(input.Steps) != 0 {
			failure.SideEffect = errs.SideEffectPossible
		}
		return nil, failure
	}
	return result, nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
