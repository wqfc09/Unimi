package desktopagent

import (
	"time"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

type CUAReferenceInput struct {
	ID string `json:"id"`
}

type CUARunInput struct {
	ImageMode   string `json:"image_mode,omitempty" enum:"auto,original,jpeg,base64,link" doc:"auto 按绑定选择，link 提供仅限获准绑定的短期图片地址，original 返回原图块，jpeg 返回 JPEG 图像块，base64 在 JSON 中返回 JPEG 的 Base64 编码"`
	ID          string `json:"id"`
	Session     string `json:"session" min:"1" doc:"获取 API 参考时返回的桌面会话"`
	Code        string `json:"code" min:"1" max:"32768" doc:"DSH CUA TypeScript，使用 inspect 输出结果，仅操作用户指定的应用"`
	Description string `json:"description" min:"1" max:"256" doc:"简述本次桌面操作和目标应用"`
}

type CUAResetInput struct {
	ID      string `json:"id"`
	Session string `json:"session" min:"1"`
}

func (input CUAReferenceInput) BindingID() string { return input.ID }
func (input CUARunInput) BindingID() string       { return input.ID }
func (input CUAResetInput) BindingID() string     { return input.ID }

func Provider() host.AgentProvider {
	return host.AgentProvider{
		ID: "agent-desktop", Category: manifest.CategoryUtility,
		Skills: []manifest.AgentSkill{{
			ID: "agent-desktop", Summary: "通过 DSH 操作指定应用并核对窗口。",
			Instructions: `cua 为真时用 env_cua_get_api_reference 获取 session 和 API 参考。每节点同时只允许一个会话，五分钟后自动结束。env_cua_run_code 传 id、session、description 和 code，用 inspect 输出必要结果。按目标窗口身份和标题选择，勿默认取首个窗口。优先后台读取辅助功能树、按最新元素标识 invoke、截指定窗口并核对结果。禁止为探测、截图或重试反复调用 activate、show、AXRaise 或系统输入。确需前台时先说明影响并取得用户同意，切换后重新观察目标。Mac 授权交给本机用户，权限拒绝时停止，禁止改用命令行绕过。
仅截指定窗口，每次至多两图，每图至多 2 MiB。image_mode 省略或 auto 由绑定决定。仅 allow_links 为真时默认 link，在文本结果的 links 中获取五分钟有效的 JPEG 地址，可用自己的浏览器打开，不要转发。original 返回原图块。jpeg 返回 JPEG 图像块，base64 在 JSON 的 images[].data 中返回 JPEG 的 Base64 编码。模型能否读取像素和用户能否看到图像需分别核实。断线或超时后先核实窗口状态，禁止自动重放点击。结束时用同一 id 和 session 调用 env_cua_reset。`,
		}},
		Tools: []host.AgentOperation{
			{
				Def:  op.Def{Name: "env.cua_get_api_reference", Input: CUAReferenceInput{}, Summary: "开始一次 DSH 桌面会话并获取 API 参考和 session。桌面独占，有效期 5 分钟。完成后释放会话", Risk: op.RiskExec, Visibility: op.VisAlways, Timeout: 45 * time.Second, Mode: op.ModeSync, Idempotency: op.IdemNone},
				Tool: manifest.AgentTool{Operation: "env.cua_get_api_reference", Category: "desktop", Skill: "agent-desktop", Tags: []string{"桌面", "cua", "会话"}, Requires: "cua", Exposure: "basic"},
			},
			{
				Def:  op.Def{Name: "env.cua_run_code", Input: CUARunInput{}, Summary: "通过 DSH 在已授权桌面执行一段 TypeScript，返回文本和可选窗口图像。每段最多 35 秒，结果未知时先检查实际状态", Risk: op.RiskExec, Visibility: op.VisAlways, Timeout: 50 * time.Second, Mode: op.ModeSync, Idempotency: op.IdemNone},
				Tool: manifest.AgentTool{Operation: "env.cua_run_code", Category: "desktop", Skill: "agent-desktop", Tags: []string{"桌面", "cua", "截图", "TypeScript"}, Requires: "cua", Exposure: "basic"},
			},
			{
				Def:  op.Def{Name: "env.cua_reset", Input: CUAResetInput{}, Summary: "释放当前桌面会话、程序变量和授权，必要时中断在途操作。不会撤销已完成的操作", Risk: op.RiskExec, Visibility: op.VisAlways, Mode: op.ModeSync, Idempotency: op.IdemNone},
				Tool: manifest.AgentTool{Operation: "env.cua_reset", Category: "desktop", Skill: "agent-desktop", Tags: []string{"桌面", "cua", "释放"}, Requires: "cua", Exposure: "basic"},
			},
		},
	}
}
