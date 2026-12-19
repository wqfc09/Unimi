package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

func main() {
	checkOnly := flag.Bool("check", false, "只检查生成物目录与 Go 输入结构是否一致")
	rootArg := flag.String("root", "", "新仓库根目录（默认从当前目录或工具源码定位）")
	outArg := flag.String("out", "", "生成物目录（默认 <仓库根>/schema）")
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
	outputs, err := generate(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	schemaDir := *outArg
	if schemaDir == "" {
		schemaDir = filepath.Join(root, "schema")
	} else if !filepath.IsAbs(schemaDir) {
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		schemaDir = filepath.Join(cwd, schemaDir)
	}
	if *checkOnly {
		if err := checkOutputs(schemaDir, outputs); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("schema 生成物与 Go Input 结构一致")
		return
	}
	if err := writeOutputs(schemaDir, outputs); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Printf("已生成 %d 个文件到 %s\n", len(outputs), schemaDir)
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
