package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
)

// 0097 决定 3：帧格式各归其面。下面三条规则只检查非测试代码，范围是整个仓库
// （含根模块的 internal、cmd、web）。允许清单按仓库相对目录前缀匹配。
var netRules = []struct {
	name    string
	allowed []string
	why     string
}{
	{
		name: "websocket",
		// 节点通道仍在 peer 包内，0097 实施第 4 步迁入 transport 插件；Magpie 是模型端点透传。
		allowed: []string{"core/core/framing/ws", "plugins/model-magpie"},
		why:     "github.com/coder/websocket 只允许 framing/ws、transport 实现与 Magpie 透传使用",
	},
	{
		name:    "event-stream",
		allowed: []string{"core/core/framing/sse", "plugins/model-magpie", "core/tools/importcheck"},
		why:     "text/event-stream 只允许出现在 framing/sse 与 Magpie 透传",
	},
	{
		name: "listen",
		// 沙箱控制 socket 与 Magpie 运行端点尚未改为经 face 注册表登记（0097 实施第 6、7 步）。
		// integration 是验收探针，不是产品入口。
		allowed: []string{"core/core/face", "plugins/sandbox", "plugins/model-magpie", "integration"},
		why:     "监听只能经 core/face 注册表打开（net.Listen 只出现在 face 包）",
	},
}

var listenCalls = map[string]map[string]bool{
	"net":  {"Listen": true, "ListenTCP": true, "ListenUnix": true, "ListenPacket": true, "ListenUDP": true, "ListenIP": true, "ListenConfig": true, "ListenUnixgram": true, "ListenMulticastUDP": true},
	"tls":  {"Listen": true},
	"http": {"ListenAndServe": true, "ListenAndServeTLS": true},
}

func allowedFor(rule string, rel string) bool {
	for _, item := range netRules {
		if item.name != rule {
			continue
		}
		for _, prefix := range item.allowed {
			if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
				return true
			}
		}
	}
	return false
}

func ruleWhy(rule string) string {
	for _, item := range netRules {
		if item.name == rule {
			return item.why
		}
	}
	return rule
}

func checkNetwork(root string) ([]violation, error) {
	var out []violation
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path != root && (skippedDirectory(entry.Name()) || strings.HasPrefix(entry.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("解析 %s 失败：%w", filepath.ToSlash(path), err)
		}
		fileRel, _ := filepath.Rel(root, path)
		fileRel = filepath.ToSlash(fileRel)
		dir := filepath.ToSlash(filepath.Dir(fileRel))
		report := func(pos token.Pos, rule, detail string) {
			if allowedFor(rule, dir) {
				return
			}
			out = append(out, violation{file: fileRel, line: fset.Position(pos).Line, text: detail + "：" + ruleWhy(rule)})
		}
		aliases := map[string]string{}
		for _, spec := range file.Imports {
			imported, _ := strconv.Unquote(spec.Path.Value)
			if imported == "github.com/coder/websocket" || strings.HasPrefix(imported, "github.com/coder/websocket/") {
				report(spec.Pos(), "websocket", fmt.Sprintf("导入 %q", imported))
			}
			name := imported[strings.LastIndex(imported, "/")+1:]
			if spec.Name != nil {
				name = spec.Name.Name
			}
			switch imported {
			case "net", "crypto/tls", "net/http":
				aliases[name] = map[string]string{"net": "net", "crypto/tls": "tls", "net/http": "http"}[imported]
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.BasicLit:
				if n.Kind == token.STRING && strings.Contains(n.Value, "text/event-stream") {
					report(n.Pos(), "event-stream", "字符串 text/event-stream")
				}
			case *ast.SelectorExpr:
				if ident, ok := n.X.(*ast.Ident); ok {
					if pkg, ok := aliases[ident.Name]; ok && listenCalls[pkg][n.Sel.Name] {
						report(n.Pos(), "listen", pkg+"."+n.Sel.Name)
					}
				}
			}
			return true
		})
		return nil
	})
	return out, err
}
