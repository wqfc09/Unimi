package app

import (
	"context"
	"crypto/sha256"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wqfc09/unimi/core/contract/manifest"
)

const skillsExtension = "io.modelcontextprotocol/skills"

// 只发布随程序审阅和打包的 Markdown，工作区内容不进入技能目录。
//
//go:embed skills/unimi-inspect/SKILL.md skills/unimi-work/SKILL.md skills/unimi-workspace/SKILL.md
var skillFiles embed.FS

type skillMetadata struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type skillFile struct {
	URI    string `json:"uri"`
	Size   int    `json:"size"`
	Digest string `json:"digest"`
}

type skillManifest struct {
	URI         string        `json:"uri"`
	Frontmatter skillMetadata `json:"frontmatter"`
	Resources   []skillFile   `json:"resources"`
	text        string
}

type skillListResult struct {
	mcp.ResultBase
	mcp.Cacheable
	ResultType string          `json:"resultType"`
	Skills     []skillManifest `json:"skills"`
}

type skillGetResult struct {
	mcp.ResultBase
	mcp.Cacheable
	ResultType string        `json:"resultType"`
	Skill      skillManifest `json:"skill"`
}

// 内置技能约定只含两行纯文本元数据。添加字段时明确扩展解析，避免清单漏字段。
func loadSkills() ([]skillManifest, error) {
	paths, err := fs.Glob(skillFiles, "skills/*/SKILL.md")
	if err != nil {
		return nil, err
	}
	var skills []skillManifest
	for _, path := range paths {
		data, err := skillFiles.ReadFile(path)
		if err != nil {
			return nil, err
		}
		text := string(data)
		name := strings.TrimSuffix(strings.TrimPrefix(path, "skills/"), "/SKILL.md")
		desc, _, ok := strings.Cut(text, "\n---\n")
		desc, prefix := strings.CutPrefix(desc, "---\nname: "+name+"\ndescription: ")
		if !ok || !prefix || strings.TrimSpace(desc) == "" || strings.ContainsAny(desc, "\r\n") {
			return nil, fmt.Errorf("技能 %s 的名称或元数据格式无效", path)
		}
		uri := "skill://" + name + "/SKILL.md"
		skills = append(skills, skillManifest{
			URI:         uri,
			Frontmatter: skillMetadata{Name: name, Description: desc},
			Resources:   []skillFile{{URI: uri, Size: len(data), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(data))}},
			text:        text,
		})
	}
	return skills, nil
}

func registerSkills(server *mcp.Server, skills []skillManifest) error {
	// 区分仅同步工具的客户端与真正拉取技能的客户端。只记录固定方法名和结果。
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			switch method {
			case "skills/list", "skills/get", "resources/list", "resources/read", "tools/list":
				slog.InfoContext(ctx, "MCP discovery", "method", method, "success", err == nil)
			}
			return result, err
		}
	})
	cache := mcp.Cacheable{CacheScope: "private", TTLMs: 0}
	for _, s := range skills {
		server.AddResource(&mcp.Resource{URI: s.URI, Name: s.Frontmatter.Name, Description: s.Frontmatter.Description, MIMEType: "text/markdown", Size: int64(len(s.text))},
			func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
				return &mcp.ReadResourceResult{Cacheable: cache, Contents: []*mcp.ResourceContents{{URI: s.URI, MIMEType: "text/markdown", Text: s.text}}}, nil
			})
	}
	if err := mcp.AddReceivingCustomMethod(server, "skills/list", func(_ context.Context, _ *mcp.ServerSession, p *mcp.ListResourcesParams) (*skillListResult, error) {
		if p != nil && p.Cursor != "" {
			return nil, mcp.ResourceNotFoundError("unknown cursor")
		}
		return &skillListResult{Cacheable: cache, ResultType: "complete", Skills: skills}, nil
	}); err != nil {
		return err
	}
	return mcp.AddReceivingCustomMethod(server, "skills/get", func(_ context.Context, _ *mcp.ServerSession, p *mcp.ReadResourceParams) (*skillGetResult, error) {
		if p == nil {
			return nil, mcp.ResourceNotFoundError("")
		}
		for _, s := range skills {
			if s.URI == p.URI {
				return &skillGetResult{Cacheable: cache, ResultType: "complete", Skill: s}, nil
			}
		}
		return nil, mcp.ResourceNotFoundError(p.URI)
	})
}

// 与 env_skill 共用已注册的受信技能声明。
func agentSkillManifest(s manifest.AgentSkill) skillManifest {
	text := "---\nname: " + s.ID + "\ndescription: " + s.Summary + "\n---\n\n" + s.Instructions + "\n"
	uri := "skill://" + s.ID + "/SKILL.md"
	return skillManifest{URI: uri, Frontmatter: skillMetadata{Name: s.ID, Description: s.Summary}, Resources: []skillFile{{URI: uri, Size: len(text), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(text)))}}, text: text}
}
