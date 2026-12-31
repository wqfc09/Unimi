package fileagent

import (
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

type ListInput struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

type ReadInput struct {
	Offset int64  `json:"offset,omitempty" min:"0" doc:"从第几行开始，起点为 0，翻页使用 next_offset"`
	Limit  int64  `json:"limit,omitempty" min:"1" max:"200" doc:"最多返回多少行，默认 80 行，合计最多 16 KiB"`
	Query  string `json:"query,omitempty" max:"4096" doc:"只返回包含这个字面子串的行及行号"`
	ID     string `json:"id"`
	Path   string `json:"path"`
}

type WriteInput struct {
	ID       string `json:"id"`
	Path     string `json:"path"`
	Content  string `json:"content"`
	Revision string `json:"revision" doc:"新建文件传空字符串，覆盖时传 读取文件时返回的版本"`
}

type EditInput struct {
	ID       string `json:"id"`
	Path     string `json:"path"`
	Old      string `json:"old"`
	New      string `json:"new"`
	Revision string `json:"revision" doc:"读取文件时返回的版本"`
}

type GitInput struct {
	ID string `json:"id"`
}

func (input ListInput) BindingID() string  { return input.ID }
func (input ReadInput) BindingID() string  { return input.ID }
func (input WriteInput) BindingID() string { return input.ID }
func (input EditInput) BindingID() string  { return input.ID }
func (input GitInput) BindingID() string   { return input.ID }

func Provider() host.AgentProvider {
	return host.AgentProvider{
		ID: "agent-files", Category: manifest.CategoryStorage,
		Skills: []manifest.AgentSkill{{
			ID: "agent-files", Summary: "按需读取工作区、按版本修改文件或查看 Git 状态。",
			Instructions: `使用相对路径。env_ls 列举一层目录，根为 .。env_read 用 query 搜索单行子串，或用 offset 和 limit 读取片段。offset 从 0 开始，命中行号从 1 开始。truncated 时按 next_offset 继续。line_truncated 表示该行只显示一部分，下一页会跳过此行。
原文件和结果均不超过 1 MiB 时，用 env_edit 传刚读取的 revision、唯一原文 old 和替换文本 new。old 不含命中行号。env_write 要求父目录已存在，新建传空字符串 revision，覆盖传当前 revision 和完整新内容。禁止用局部读取结果覆盖全文。冲突时重读并保留他人修改。env_git 查看已登记的 Git 状态。`,
		}},
		Tools: []host.AgentOperation{
			{
				Def:  op.Def{Name: "env.ls", Input: ListInput{}, Summary: "列出工作区相对路径下的目录项", Risk: op.RiskRead, Visibility: op.VisAlways, Mode: op.ModeSync, Idempotency: op.IdemNatural},
				Tool: manifest.AgentTool{Operation: "env.ls", Category: "files", Skill: "agent-files", Tags: []string{"目录", "ls"}, Exposure: "basic", Batch: true},
			},
			{
				Def:  op.Def{Name: "env.read", Input: ReadInput{}, Summary: "在工作区按行读取或搜索文本，只取命中片段和版本。truncated 时可用 next_offset 继续", Risk: op.RiskRead, Visibility: op.VisAlways, Mode: op.ModeSync, Idempotency: op.IdemNatural},
				Tool: manifest.AgentTool{Operation: "env.read", Category: "files", Skill: "agent-files", Tags: []string{"读取", "搜索", "query"}, Exposure: "basic", Batch: true},
			},
			{
				Def:  op.Def{Name: "env.write", Input: WriteInput{}, Summary: "新建或按版本覆盖工作区文本文件", Risk: op.RiskWrite, Visibility: op.VisAlways, Mode: op.ModeSync, Idempotency: op.IdemNone},
				Tool: manifest.AgentTool{Operation: "env.write", Category: "files", Skill: "agent-files", Tags: []string{"写入", "新建", "覆盖"}, Exposure: "basic", Batch: true},
			},
			{
				Def:  op.Def{Name: "env.edit", Input: EditInput{}, Summary: "在文件所在节点按版本替换唯一匹配的原文，原文件和结果均限 1 MiB，仅返回文件信息", Risk: op.RiskWrite, Visibility: op.VisAlways, Mode: op.ModeSync, Idempotency: op.IdemNone},
				Tool: manifest.AgentTool{Operation: "env.edit", Category: "files", Skill: "agent-files", Tags: []string{"编辑", "替换", "revision"}, Exposure: "basic", Batch: true},
			},
			{
				Def:  op.Def{Name: "env.git", Input: GitInput{}, Summary: "查看工作区 Git 状态", Risk: op.RiskRead, Visibility: op.VisAlways, Mode: op.ModeSync, Idempotency: op.IdemNatural},
				Tool: manifest.AgentTool{Operation: "env.git", Category: "files", Skill: "agent-files", Tags: []string{"git", "状态"}, Exposure: "basic", Batch: true},
			},
		},
	}
}
