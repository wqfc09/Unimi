package cloud

import "github.com/wqfc09/unimi/core/contract/errs"

// 适配策略来自已验证客户端的绑定，客户端声明的模型和 User-Agent 不参与选取。
type Adapter string

const (
	Generic   Adapter = "generic"
	GeminiApp Adapter = "gemini-app"
	OpenAI    Adapter = "openai"
)

func (b Binding) Profile() Adapter {
	if b.Adapter == "" {
		return Generic
	}
	return b.Adapter
}

func (b Binding) ImageMode(requested string) (string, error) {
	if requested == "link" && !b.AllowLinks {
		return "", errs.New(errs.PermissionDenied, "image_link_denied", "此绑定未启用图片链接")
	}
	if requested != "" && requested != "auto" {
		return requested, nil
	}
	if b.Profile() == GeminiApp && b.AllowLinks {
		return "link", nil
	}
	if b.Profile() == OpenAI {
		return "jpeg", nil
	}
	return "original", nil
}

func (m *Module) Instructions(client string) string {
	// 初始化时尚未选择绑定，同一客户端有不同策略时仅给通用指引。
	var profile Adapter
	for _, b := range m.Config.Bindings {
		if b.Client != client {
			continue
		}
		if profile != "" && profile != b.Profile() {
			return instructions
		}
		profile = b.Profile()
	}
	switch profile {
	case GeminiApp:
		return instructions + " 仅当结果提供短期图片链接时，可用自己的远程浏览器查看它。链接仅供本次任务，不要转发。"
	case OpenAI:
		return instructions + " 优先读取 structuredContent，保留绑定 id、work 和输出游标。接手已有任务时先用 work_list 或 work_status 核实状态。暂停宿主任务后，Unimi 后台任务可能仍在运行。截图默认随工具结果返回 JPEG，无法查看时请说明，不要推测画面。"
	}
	return ""
}
