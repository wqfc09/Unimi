package main

import (
	"os"
	"path/filepath"
	"testing"
)

const (
	testCorePath    = "example.test/unimi/core"
	testPluginsPath = "example.test/unimi/plugins"
)

func TestImportDirectionRules(t *testing.T) {
	tests := []struct {
		name       string
		sourcePath string
		imports    []string
		wantPass   bool
	}{
		{name: "plugin cannot import core implementation", sourcePath: "plugins/filesystem-files/file.go", imports: []string{testCorePath + "/internal/log"}},
		{name: "core cannot import plugin", sourcePath: "core/internal/worker/worker.go", imports: []string{testPluginsPath + "/files"}},
		{name: "plugins cannot import each other", sourcePath: "plugins/filesystem-files/file.go", imports: []string{testPluginsPath + "/git"}},
		{name: "plugin test may use contract runtime fixture", sourcePath: "plugins/agent/lifecycle_test.go", imports: []string{testPluginsPath + "/testing-runtime-fake"}, wantPass: true},
		{name: "production cannot import runtime fixture", sourcePath: "plugins/agent/lifecycle.go", imports: []string{testPluginsPath + "/runtime-fake"}},
		{name: "test cannot import another real plugin", sourcePath: "plugins/agent/lifecycle_test.go", imports: []string{testPluginsPath + "/files"}},
		{name: "contract may import contract", sourcePath: "core/contract/ids/ids.go", imports: []string{testCorePath + "/contract/errs"}, wantPass: true},
		{name: "entry may assemble core and plugin", sourcePath: "core/cmd/unimi/main.go", imports: []string{testCorePath + "/contract/ids", testPluginsPath + "/files"}, wantPass: true},
		{name: "plugin may import contract", sourcePath: "plugins/filesystem-files/file.go", imports: []string{testCorePath + "/contract/ids"}, wantPass: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := makeImportFixture(t, test.sourcePath, test.imports)
			violations, err := check(root)
			if err != nil {
				t.Fatal(err)
			}
			if gotPass := len(violations) == 0; gotPass != test.wantPass {
				t.Fatalf("want pass=%v, got violations: %+v", test.wantPass, violations)
			}
		})
	}
}

func makeImportFixture(t *testing.T, sourcePath string, imports []string) string {
	t.Helper()
	root := t.TempDir()
	writeFixtureFile(t, filepath.Join(root, "core", "go.mod"), "module "+testCorePath+"\n")
	writeFixtureFile(t, filepath.Join(root, "plugins", "go.mod"), "module "+testPluginsPath+"\n")
	source := "package fixture\nimport (\n"
	for _, path := range imports {
		source += "\t_ \"" + path + "\"\n"
	}
	source += ")\n"
	writeFixtureFile(t, filepath.Join(root, filepath.FromSlash(sourcePath)), source)
	return root
}

func writeFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestNetworkFaceRules(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("internal/app/a.go", "package app\nimport (\n\tstdnet \"net\"\n\t_ \"github.com/coder/websocket\"\n)\nvar _ = \"text/event-stream\"\nvar _, _ = stdnet.Listen(\"tcp\", \"\")\n")
	write("core/core/face/b.go", "package face\nimport \"net\"\nvar _, _ = net.Listen(\"tcp\", \"\")\n")
	write("core/core/framing/sse/c.go", "package sse\nconst kind = \"text/event-stream\"\n")
	write("internal/app/a_test.go", "package app\nimport \"net\"\nvar _, _ = net.Listen(\"tcp\", \"\")\n")
	violations, err := checkNetwork(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(violations) != 3 {
		t.Fatalf("violations = %+v", violations)
	}
	for _, item := range violations {
		if item.file != "internal/app/a.go" {
			t.Fatalf("unexpected violation %+v", item)
		}
	}
}
