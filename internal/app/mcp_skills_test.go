package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 用正式 OAuth 会话模拟支持技能发现的宿主，核对目录、清单与实际下载内容。
func checkSkillDiscovery(t *testing.T, ctx context.Context, session *mcp.ClientSession) {
	t.Helper()
	caps := session.InitializeResult().Capabilities
	if caps.Resources == nil || caps.Extensions[skillsExtension] == nil {
		t.Fatal("未声明 MCP 技能与资源能力")
	}
	list, err := mcp.CallCustomMethod[*mcp.ListResourcesParams, *skillListResult](ctx, session, "skills/list", &mcp.ListResourcesParams{})
	if err != nil {
		t.Fatal(err)
	}
	if list.ResultType != "complete" || list.CacheScope != "private" || len(list.Skills) != 3 {
		t.Fatal("技能目录不完整")
	}
	resources, err := session.ListResources(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	registered := map[string]bool{}
	for _, entry := range list.Skills {
		name := entry.Frontmatter.Name
		if registered[name] || entry.URI != "skill://"+name+"/SKILL.md" || len(entry.Resources) != 1 || entry.Resources[0].URI != entry.URI {
			t.Fatal("技能身份或文件清单无效")
		}
		file := entry.Resources[0]
		p := &mcp.ReadResourceParams{URI: entry.URI}
		get, err := mcp.CallCustomMethod[*mcp.ReadResourceParams, *skillGetResult](ctx, session, "skills/get", p)
		if err != nil || get.ResultType != "complete" || !reflect.DeepEqual(entry, get.Skill) {
			t.Fatalf("%s 单项清单不匹配: %v", name, err)
		}
		data, err := session.ReadResource(ctx, p)
		if err != nil || len(data.Contents) != 1 {
			t.Fatalf("%s 读取失败: %v", name, err)
		}
		c := data.Contents[0]
		if c.URI != entry.URI || c.MIMEType != "text/markdown" || len(c.Text) != file.Size || fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(c.Text))) != file.Digest || !strings.HasPrefix(c.Text, "---\nname: "+name+"\ndescription: "+entry.Frontmatter.Description+"\n---\n") {
			t.Fatalf("%s 文件内容与清单不符", name)
		}
		for _, r := range resources.Resources {
			if r.URI == entry.URI && r.Name == name && r.Description == entry.Frontmatter.Description {
				registered[name] = true
			}
		}
	}
	for _, name := range []string{"unimi-inspect", "unimi-work", "unimi-workspace"} {
		if !registered[name] {
			t.Fatalf("资源目录缺少 %s", name)
		}
	}
	_, err = mcp.CallCustomMethod[*mcp.ReadResourceParams, *skillGetResult](ctx, session, "skills/get", &mcp.ReadResourceParams{URI: "skill://missing/SKILL.md"})
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams {
		t.Fatalf("未找到技能时的错误码异常: %v", err)
	}
}
