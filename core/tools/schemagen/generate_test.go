package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONObjectBodySupportsDynamicValues(t *testing.T) {
	root := makeSchemaFixture(t, "package sample\ntype SendInput struct { Body map[string]any `json:\"body\"` }\n")
	outputs, err := generate(root)
	if err != nil {
		t.Fatal(err)
	}
	checkedSchema, checkedTypes := false, false
	for _, output := range outputs {
		if strings.HasSuffix(output.path, "SendInput.json") {
			var schema struct {
				Properties map[string]struct {
					Type   string         `json:"type"`
					Values map[string]any `json:"additionalProperties"`
				} `json:"properties"`
			}
			if err := json.Unmarshal(output.content, &schema); err != nil {
				t.Fatal(err)
			}
			if body := schema.Properties["body"]; body.Type != "object" || body.Values == nil || len(body.Values) != 0 {
				t.Fatalf("dynamic JSON object schema: %s", output.content)
			}
			checkedSchema = true
		}
		if output.path == "types.ts" {
			checkedTypes = strings.Contains(string(output.content), "Record<string, unknown>")
		}
	}
	if !checkedSchema || !checkedTypes {
		t.Fatal("missing JSON object schema or TypeScript definition")
	}
}

func TestGenerateAndCheckDetectsStructDrift(t *testing.T) {
	source := "package sample\n\ntype CheckoutInput struct {\n" +
		"Workspace string `json:\"workspace\" doc:\"Workspace ID\" pattern:\"^ws_[a-z]+$\" min:\"3\"`\n" +
		"Method string `json:\"method,omitempty\" doc:\"Checkout method\" enum:\"auto,git\" default:\"auto\"`\n}\n"
	root := makeSchemaFixture(t, source)
	outputs, err := generate(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(outputs) != 3 {
		t.Fatalf("应生成 Core 输入、插件输入和 types.ts，共 3 个文件；得到 %d 个", len(outputs))
	}
	schemaDir := filepath.Join(root, "schema")
	if err := writeOutputs(schemaDir, outputs); err != nil {
		t.Fatal(err)
	}
	if err := checkOutputs(schemaDir, outputs); err != nil {
		t.Fatalf("生成后检查应通过：%v", err)
	}

	schemaPath := filepath.Join(schemaDir, "core", "core", "dispatch", "CheckoutInput.json")
	data, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"pattern": "^ws_[a-z]+$"`) || !strings.Contains(string(data), `"enum": [`) {
		t.Fatalf("JSON Schema 缺少 pattern 或 enum：%s", data)
	}
	types, err := os.ReadFile(filepath.Join(schemaDir, "types.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(types), "TurnInput") {
		t.Fatalf("内部 contract 类型不应写入生成物：%s", types)
	}

	sourcePath := filepath.Join(root, "core", "core", "dispatch", "input.go")
	sourceData, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(sourceData), `json:"workspace"`, `json:"workspace_id"`, 1)
	if err := os.WriteFile(sourcePath, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
	changedOutputs, err := generate(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkOutputs(schemaDir, changedOutputs); err == nil || !strings.Contains(err.Error(), "漂移") {
		t.Fatalf("修改字段后 check 应报告漂移，得到：%v", err)
	}
}

func TestUnsupportedInputTypeReturnsClearError(t *testing.T) {
	t.Run("any 类型", func(t *testing.T) {
		root := makeSchemaFixture(t, "package sample\n\ntype UnsupportedInput struct {\nValue any `json:\"value\"`\n}\n")
		if _, err := generate(root); err == nil || !strings.Contains(err.Error(), "不支持 Go 类型 any") {
			t.Fatalf("应明确拒绝 any 类型，得到：%v", err)
		}
	})
	t.Run("输入类型放错目录", func(t *testing.T) {
		root := makeSchemaFixture(t, "package sample\ntype CheckoutInput struct{}\n")
		path := filepath.Join(root, "core", "internal", "hidden.go")
		writeSchemaFile(t, path, "package internal\ntype HiddenInput struct{}\n")
		if _, err := generate(root); err == nil || !strings.Contains(err.Error(), "必须放在 core/** 或插件目录下") {
			t.Fatalf("应报告操作 Input 目录不符合约定，得到：%v", err)
		}
	})
	t.Run("自定义 JSON 方法", func(t *testing.T) {
		source := "package sample\ntype CustomInput struct { Value string `json:\"value\"` }\n" +
			"func (CustomInput) MarshalJSON() ([]byte, error) { return nil, nil }\n"
		root := makeSchemaFixture(t, source)
		if _, err := generate(root); err == nil || !strings.Contains(err.Error(), "不支持自定义 JSON 方法 MarshalJSON") {
			t.Fatalf("应明确拒绝自定义 JSON 方法，得到：%v", err)
		}
	})
}

func makeSchemaFixture(t *testing.T, source string) string {
	t.Helper()
	root := t.TempDir()
	for _, module := range []string{"core", "plugins"} {
		modulePath := "example.test/unimi/" + module
		path := filepath.Join(root, module, "go.mod")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("module "+modulePath+"\ngo 1.26.2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sourcePath := filepath.Join(root, "core", "core", "dispatch", "input.go")
	if err := os.MkdirAll(filepath.Dir(sourcePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sourcePath, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	contractPath := filepath.Join(root, "core", "contract", "runtime", "turn.go")
	if err := os.MkdirAll(filepath.Dir(contractPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(contractPath, []byte("package runtime\n\ntype TurnInput struct { Payload string }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pluginPath := filepath.Join(root, "plugins", "echo", "input.go")
	writeSchemaFile(t, pluginPath, "package echo\ntype EchoInput struct { Text string `json:\"text\"` }\n")
	return root
}

func writeSchemaFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
