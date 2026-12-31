// Package development 将受限的远端文件读写分成 Agent 提案和本人审阅两步。
package development

import (
	"context"
	"encoding/json"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

const ID = "development"
const maxText = 128 << 10

type Config struct {
	Node      string   `json:"node"`
	Workspace string   `json:"workspace"`
	Client    string   `json:"client"`
	Paths     []string `json:"paths"`
}

func (c Config) Validate() error {
	node, _, e1 := ids.Parse(c.Node)
	workspace, _, e2 := ids.Parse(c.Workspace)
	client, _, e3 := ids.Parse(c.Client)
	oauth := strings.HasPrefix(c.Client, "oauth:") && len(c.Client) > 6
	if e1 != nil || node != ids.KindNode || e2 != nil || workspace != ids.KindWorkspace || (!oauth && (e3 != nil || client != ids.KindClient)) || len(c.Paths) < 1 || len(c.Paths) > 32 {
		return errs.New(errs.InvalidInput, "development_config_invalid", "需要指定目标节点、工作区、客户端和 1 至 32 个文本文件")
	}
	for i, p := range c.Paths {
		if !fs.ValidPath(p) || p == "." || strings.ContainsAny(p, "\\:\x00\n\r") || slices.Contains(c.Paths[:i], p) {
			return errs.New(errs.InvalidInput, "development_path_invalid", "授权文件须为不重复的相对路径")
		}
	}
	return nil
}

type ContextInput struct{}
type ReadInput struct {
	Path string `json:"path" doc:"dev_context 返回的文件相对路径"`
}
type ProposeInput struct {
	Path     string `json:"path"`
	Revision string `json:"revision" doc:"dev_read 返回的当前版本"`
	Content  string `json:"content" doc:"修改后的完整 UTF-8 文本，最多 128 KiB"`
	Summary  string `json:"summary" doc:"说明修改目的，供项目主人审阅"`
}
type DecisionInput struct {
	ID       string `json:"id"`
	Decision string `json:"decision"`
}
type File struct {
	Content  string `json:"content"`
	Revision string `json:"revision"`
}

// 每个文件仅保留最近一次处理回执，供外部对话下次取件。回执不保存正文。
type receipt struct {
	ID    string   `json:"id"`
	Path  string   `json:"path"`
	State string   `json:"state"`
	Op    ids.OpID `json:"op,omitempty"`
	owner string
}

type Proposal struct {
	ID       string   `json:"id"`
	Path     string   `json:"path"`
	Client   string   `json:"client"`
	Before   string   `json:"before"`
	After    string   `json:"after"`
	Revision string   `json:"revision"`
	Summary  string   `json:"summary"`
	Check    string   `json:"check"`
	State    string   `json:"state"`
	Op       ids.OpID `json:"op,omitempty"`
	owner    string
}

// 组装层绑定唯一的节点、工作区和文件服务，插件没有任意操作转发能力。
type Module struct {
	Config  Config
	Read    func(context.Context, string) (File, error)
	Apply   func(context.Context, Proposal) op.Result
	mu      sync.Mutex
	pending map[string]Proposal
	last    map[string]receipt
}

func (*Module) Manifest() manifest.Manifest {
	return manifest.Manifest{ID: ID, Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: manifest.CategoryCollaboration, Tier: manifest.TierL3,
		Operations: []string{"dev.context", "dev.read", "dev.propose", "dev.review", "dev.decide"},
		UI:         &manifest.UIManifest{Contributions: []manifest.UIContribution{{ID: "development.review", Extension: "ui.panel", Owner: ID, Provider: ID, Entry: "Review.tsx"}}}}
}
func (*Module) Capabilities() []host.Capability {
	return []host.Capability{{Name: "development.review", Ready: true}}
}
func (*Module) Close(context.Context) error { return nil }

func (m *Module) Provision(_ context.Context, h host.Host) error {
	if err := m.Config.Validate(); err != nil {
		return err
	}
	m.pending = make(map[string]Proposal)
	m.last = make(map[string]receipt)
	for _, def := range []op.Def{
		{Name: "dev.context", Summary: "查看获准的开发节点、工作区、文件、待审进度和每个文件最近一次处理回执。修改前先调用 dev_read", Input: ContextInput{}, Risk: op.RiskRead, Visibility: op.VisAlways},
		{Name: "dev.read", Summary: "读取获准的本地项目文件及版本，供 dev_propose 使用", Input: ReadInput{}, Risk: op.RiskRead, Visibility: op.VisAlways},
		{Name: "dev.propose", Summary: "提交单文件修改供本人审阅。原件保持不变，重启会清除待审内容", Input: ProposeInput{}, Risk: op.RiskWrite, Visibility: op.VisAlways},
		{Name: "dev.review", Summary: "本人查看待审改动", Input: ContextInput{}, Risk: op.RiskRead, Visibility: op.VisSearch},
		{Name: "dev.decide", Summary: "本人应用或拒绝指定提案", Input: DecisionInput{}, Risk: op.RiskWrite, Visibility: op.VisSearch},
	} {
		def.Mode = op.ModeSync
		def.Idempotency = op.IdemNatural
		if def.Risk == op.RiskWrite {
			def.Idempotency = op.IdemNone
		}
		def.Handler = func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			owner, err := h.Principal(ctx)
			if err != nil {
				return nil, err
			}
			switch in := args.(type) {
			case ContextInput:
				return m.overview(owner, def.Name == "dev.review"), nil
			case ReadInput:
				return m.read(ctx, in.Path)
			case ProposeInput:
				return m.propose(ctx, owner, in)
			case DecisionInput:
				return m.decide(ctx, owner, in)
			}
			return nil, errs.New(errs.Internal, "development_input", "开发操作参数无效")
		}
		if err := h.RegisterOp(def); err != nil {
			return err
		}
	}
	return nil
}

func (m *Module) overview(owner string, review bool) any {
	m.mu.Lock()
	defer m.mu.Unlock()
	proposals := []Proposal{}
	receipts := []receipt{}
	for _, p := range m.Config.Paths {
		if r, ok := m.last[p]; ok && r.owner == owner {
			receipts = append(receipts, r)
		}
		if v, ok := m.pending[p]; ok && v.owner == owner {
			if !review {
				v.Before = ""
				v.After = ""
			}
			proposals = append(proposals, v)
		}
	}
	return map[string]any{"node": m.Config.Node, "workspace": m.Config.Workspace, "paths": m.Config.Paths, "proposals": proposals, "receipts": receipts}
}

func (m *Module) read(ctx context.Context, p string) (File, error) {
	if !slices.Contains(m.Config.Paths, p) {
		return File{}, errs.New(errs.PermissionDenied, "development_path_denied", "文件未获授权")
	}
	file, err := m.Read(ctx, p)
	if err != nil {
		return File{}, err
	}
	if file.Revision == "" || len(file.Content) > maxText || strings.ContainsRune(file.Content, 0) {
		return File{}, errs.New(errs.Precondition, "development_file_invalid", "需要有版本的 UTF-8 文本文件，最大 128 KiB")
	}
	return file, nil
}

func (m *Module) propose(ctx context.Context, owner string, in ProposeInput) (any, error) {
	if len(in.Content) > maxText || !utf8.ValidString(in.Content) || strings.ContainsRune(in.Content, 0) || strings.TrimSpace(in.Summary) == "" || len(in.Summary) > 1024 {
		return nil, errs.New(errs.InvalidInput, "development_proposal_invalid", "请提供简短摘要和完整 UTF-8 文本")
	}
	file, err := m.read(ctx, in.Path)
	if err != nil {
		return nil, err
	}
	if file.Revision != in.Revision {
		return nil, errs.New(errs.Conflict, "revision_mismatch", "文件已变化，请重新读取后再提交")
	}
	if file.Content == in.Content {
		return nil, errs.New(errs.InvalidInput, "development_no_change", "内容没有变化")
	}
	check := "文本与版本已核对"
	switch path.Ext(in.Path) {
	case ".go":
		if _, err := parser.ParseFile(token.NewFileSet(), in.Path, in.Content, parser.SkipObjectResolution); err != nil {
			return nil, errs.New(errs.InvalidInput, "development_go_syntax", err.Error())
		}
		check = "Go 语法通过"
	case ".json":
		if !json.Valid([]byte(in.Content)) {
			return nil, errs.New(errs.InvalidInput, "development_json_syntax", "JSON 格式无效")
		}
		check = "JSON 格式通过"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.pending[in.Path]; ok {
		return nil, errs.New(errs.Conflict, "development_pending", "该文件已有待审改动，请先通过 dev_context 核对")
	}
	v := Proposal{ID: string(ids.NewOp()), Path: in.Path, Client: m.Config.Client, Before: file.Content, After: in.Content, Summary: in.Summary, Revision: file.Revision, Check: check, State: "pending", owner: owner}
	m.pending[in.Path] = v
	return map[string]any{"id": v.ID, "state": v.State, "check": check}, nil
}

func (m *Module) decide(ctx context.Context, owner string, in DecisionInput) (any, error) {
	if in.Decision != "apply" && in.Decision != "reject" {
		return nil, errs.New(errs.InvalidInput, "development_decision_invalid", "请指定应用或拒绝")
	}
	m.mu.Lock()
	var item Proposal
	for _, v := range m.pending {
		if v.ID == in.ID && v.owner == owner {
			item = v
			break
		}
	}
	if item.ID == "" || item.State != "pending" {
		m.mu.Unlock()
		return nil, errs.New(errs.Precondition, "development_not_pending", "该提案已处理或需要核对，请刷新")
	}
	if in.Decision == "reject" {
		delete(m.pending, item.Path)
		m.last[item.Path] = receipt{ID: item.ID, Path: item.Path, State: "rejected", owner: owner}
		m.mu.Unlock()
		return map[string]string{"state": "rejected"}, nil
	}
	item.State = "applying"
	m.pending[item.Path] = item
	m.mu.Unlock()
	result := m.Apply(ctx, item)
	m.mu.Lock()
	defer m.mu.Unlock()
	if result.Err != nil {
		item.State = "pending"
		if result.Err.Code == errs.UnknownOutcome || result.Err.SideEffect == errs.SideEffectPossible || result.Err.SideEffect == errs.SideEffectDone {
			item.State = "unknown"
			item.Op = result.Op
		}
		m.pending[item.Path] = item
		return nil, result.Err
	}
	delete(m.pending, item.Path)
	m.last[item.Path] = receipt{ID: item.ID, Path: item.Path, State: "applied", Op: result.Op, owner: owner}
	return map[string]any{"state": "applied", "op": result.Op}, nil
}
