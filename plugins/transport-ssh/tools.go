package sshagent

import (
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

type SSHInput struct {
	ID      string `json:"id"`
	Command string `json:"command"`
}

type SFTPInput struct {
	Offset int64  `json:"offset,omitempty" min:"0" doc:"文本字节偏移，从 0 开始，翻页用 next_offset"`
	ID     string `json:"id"`
	Path   string `json:"path"`
}

func (input SSHInput) BindingID() string  { return input.ID }
func (input SFTPInput) BindingID() string { return input.ID }

func Provider() host.AgentProvider {
	return host.AgentProvider{
		ID: "agent-ssh", Category: manifest.CategoryTransport,
		Skills: []manifest.AgentSkill{{
			ID: "agent-ssh", Summary: "在目标节点运行 Bash 或通过 SFTP 读取文件。",
			Instructions: `ssh 为真时可用 env_ssh 执行 10 秒以内的 Bash 命令。长命令使用目录中的 env_run 提交后台任务。初始目录可能与绑定根目录不同，先用 pwd 确认。优先在节点完成检索、统计、测试和转码，只返回必要行、退出信息或产物路径。检查 exit_code、stderr 和 truncated。命令可能产生真实副作用，断线后先核实结果，避免重复执行。env_sftp 列目录或读取 UTF-8 文本，offset 以字节为单位，按 next_offset 继续。`,
		}},
		Tools: []host.AgentOperation{
			{
				Def:  op.Def{Name: "env.ssh", Input: SSHInput{}, Summary: "以绑定的独立 SSH 账号同步执行 Bash，限时 10 秒。长命令请用后台任务", Risk: op.RiskExec, Visibility: op.VisAlways, Mode: op.ModeSync, Idempotency: op.IdemNone},
				Tool: manifest.AgentTool{Operation: "env.ssh", Category: "ssh", Skill: "agent-ssh", Tags: []string{"ssh", "Bash", "命令"}, Requires: "ssh", Exposure: "basic", Batch: true},
			},
			{
				Def:  op.Def{Name: "env.sftp", Input: SFTPInput{}, Summary: "列出 SFTP 目录或按字节偏移读取最多 16 KiB 的 UTF-8 文本", Risk: op.RiskRead, Visibility: op.VisAlways, Mode: op.ModeSync, Idempotency: op.IdemNatural},
				Tool: manifest.AgentTool{Operation: "env.sftp", Category: "ssh", Skill: "agent-ssh", Tags: []string{"sftp", "目录", "文本"}, Requires: "ssh", Exposure: "basic", Batch: true},
			},
		},
	}
}
