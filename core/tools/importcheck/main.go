package main

import (
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

type module struct {
	dir        string
	importPath string
	core       bool
}

type packageKind int

const (
	packageOther packageKind = iota
	packageCore
	packageContract
	packagePlugin
	packageEntry
	packageTool
)

type sourcePackage struct {
	kind       packageKind
	pluginPath string
}

type violation struct {
	file string
	line int
	text string
}

func main() {
	rootArg := flag.String("root", "", "新仓库根目录（默认从当前目录或工具源码定位）")
	flag.Parse()

	root := *rootArg
	if root == "" {
		var err error
		root, err = findRoot()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	violations, err := check(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	network, err := checkNetwork(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	violations = append(violations, network...)
	if len(violations) != 0 {
		for _, item := range violations {
			fmt.Fprintf(os.Stderr, "%s:%d: %s\n", item.file, item.line, item.text)
		}
		os.Exit(1)
	}
	fmt.Println("依赖方向与网络入口检查通过")
}

func findRoot() (string, error) {
	if cwd, err := os.Getwd(); err == nil {
		for dir := cwd; ; dir = filepath.Dir(dir) {
			if validRoot(dir) {
				return dir, nil
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
		}
	}
	_, source, _, ok := runtime.Caller(0)
	if ok {
		root := filepath.Clean(filepath.Join(filepath.Dir(source), "..", "..", ".."))
		if validRoot(root) {
			return root, nil
		}
	}
	return "", fmt.Errorf("找不到仓库根目录；请从含 core 与 plugins 的目录运行，或传入 -root")
}

func validRoot(root string) bool {
	for _, name := range []string{"core", "plugins"} {
		if info, err := os.Stat(filepath.Join(root, name, "go.mod")); err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

func check(root string) ([]violation, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("解析仓库根目录失败：%w", err)
	}
	if !validRoot(root) {
		return nil, fmt.Errorf("%s 缺少 core/go.mod 或 plugins/go.mod", root)
	}
	modules, err := readModules(root)
	if err != nil {
		return nil, err
	}
	var violations []violation
	for _, mod := range modules {
		modRoot := filepath.Join(root, mod.dir)
		fset := token.NewFileSet()
		err = filepath.WalkDir(modRoot, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				if path != modRoot && skippedDirectory(entry.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.Type()&fs.ModeSymlink != 0 || !strings.HasSuffix(entry.Name(), ".go") {
				return nil
			}
			file, parseErr := parser.ParseFile(fset, path, nil, parser.ImportsOnly|parser.AllErrors)
			if parseErr != nil {
				return fmt.Errorf("解析 %s 失败：%w", filepath.ToSlash(path), parseErr)
			}
			rel, relErr := filepath.Rel(modRoot, filepath.Dir(path))
			if relErr != nil {
				return relErr
			}
			pkg := classify(mod, rel)
			for _, spec := range file.Imports {
				importPath, unquoteErr := strconv.Unquote(spec.Path.Value)
				if unquoteErr != nil {
					return fmt.Errorf("解析 %s 的 import 失败：%w", filepath.ToSlash(path), unquoteErr)
				}
				// testing-runtime-fake 是契约测试替身，只允许测试文件直接构造它。
				if pkg.kind == packagePlugin && strings.HasSuffix(entry.Name(), "_test.go") && importPath == mod.importPath+"/testing-runtime-fake" {
					continue
				}
				if message := checkImport(pkg, modules, importPath); message != "" {
					position := fset.Position(spec.Pos())
					fileRel, _ := filepath.Rel(root, path)
					violations = append(violations, violation{
						file: filepath.ToSlash(fileRel), line: position.Line,
						text: fmt.Sprintf("导入 %q：%s", importPath, message),
					})
				}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("扫描模块 %s 失败：%w", mod.dir, err)
		}
	}
	sort.Slice(violations, func(i, j int) bool {
		if violations[i].file == violations[j].file {
			return violations[i].line < violations[j].line
		}
		return violations[i].file < violations[j].file
	})
	return violations, nil
}

func readModules(root string) ([]module, error) {
	modules := make([]module, 0, 2)
	for _, item := range []struct {
		dir  string
		core bool
	}{{"core", true}, {"plugins", false}} {
		data, err := os.ReadFile(filepath.Join(root, item.dir, "go.mod"))
		if err != nil {
			return nil, fmt.Errorf("读取 %s/go.mod 失败：%w", item.dir, err)
		}
		var importPath string
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[0] == "module" {
				importPath = fields[1]
				break
			}
		}
		if importPath == "" {
			return nil, fmt.Errorf("%s/go.mod 缺少 module 声明", item.dir)
		}
		modules = append(modules, module{dir: item.dir, importPath: strings.TrimSuffix(importPath, "/"), core: item.core})
	}
	return modules, nil
}

func classify(mod module, rel string) sourcePackage {
	rel = filepath.ToSlash(rel)
	if rel == "cmd" || strings.HasPrefix(rel, "cmd/") {
		return sourcePackage{kind: packageEntry}
	}
	if mod.core {
		if rel == "contract" || strings.HasPrefix(rel, "contract/") {
			return sourcePackage{kind: packageContract}
		}
		if rel == "tools" || strings.HasPrefix(rel, "tools/") {
			return sourcePackage{kind: packageTool}
		}
		return sourcePackage{kind: packageCore}
	}
	parts := strings.Split(rel, "/")
	if len(parts) > 0 && parts[0] != "." && parts[0] != "" && !nonPluginDirectory(parts[0]) {
		pluginPath := mod.importPath + "/" + parts[0]
		return sourcePackage{kind: packagePlugin, pluginPath: pluginPath}
	}
	return sourcePackage{kind: packageOther}
}

func checkImport(pkg sourcePackage, modules []module, imported string) string {
	if pkg.kind == packageEntry {
		return ""
	}
	for _, mod := range modules {
		if !hasImportPrefix(imported, mod.importPath) {
			continue
		}
		if mod.core {
			contractPath := mod.importPath + "/contract"
			switch pkg.kind {
			case packageContract:
				if !hasImportPrefix(imported, contractPath) {
					return "contract 只能依赖 contract 内的包"
				}
			case packagePlugin:
				if !hasImportPrefix(imported, contractPath) {
					return "插件只能依赖 core/contract"
				}
			case packageOther:
				return "插件模块中的非插件包不能依赖 core 实现"
			}
			continue
		}
		switch pkg.kind {
		case packageCore, packageContract, packageTool:
			return "core 与 contract 不能依赖插件模块"
		case packagePlugin:
			if !hasImportPrefix(imported, pkg.pluginPath) {
				return "不同插件不能互相依赖"
			}
		case packageOther:
			return "插件模块中的非插件包不能依赖其他插件"
		}
	}
	return ""
}

func hasImportPrefix(importPath, prefix string) bool {
	return importPath == prefix || strings.HasPrefix(importPath, prefix+"/")
}

func skippedDirectory(name string) bool {
	switch name {
	case ".dependencies", ".git", ".work", "archive", "deprecated_plugin_reference", "node_modules", "runtimes", "vendor":
		return true
	default:
		return false
	}
}

func nonPluginDirectory(name string) bool {
	switch name {
	case "cmd", "runtimes", "tools", "vendor", "node_modules":
		return true
	default:
		return false
	}
}
