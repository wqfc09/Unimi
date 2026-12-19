package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const schemaDraft = "https://json-schema.org/draft/2020-12/schema"

type outputFile struct {
	path    string
	content []byte
}

type packageTypes struct {
	moduleDir  string
	relDir     string
	packageID  string
	types      map[string]*ast.TypeSpec
	customJSON map[string]string
}

type fieldTags struct {
	jsonName string
	optional bool
	doc      string
	enum     []string
	defaultV string
	pattern  string
	min      string
	max      string
	set      map[string]bool
}

type typeInfo struct {
	schema  map[string]any
	ts      string
	kind    string
	pointer bool
}

func generate(root string) ([]outputFile, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("解析仓库根目录失败：%w", err)
	}
	if !validRoot(root) {
		return nil, fmt.Errorf("%s 缺少 core/go.mod 或 plugins/go.mod", root)
	}
	packages, err := scanPackages(root)
	if err != nil {
		return nil, err
	}
	var outputs []outputFile
	var tsTypes []string
	seenTS := make(map[string]string)
	for _, pkg := range packages {
		inputNames := make([]string, 0)
		for name := range pkg.types {
			if strings.HasSuffix(name, "Input") {
				inputNames = append(inputNames, name)
			}
		}
		sort.Strings(inputNames)
		if len(inputNames) == 0 || ignoredInputPackage(pkg) {
			continue
		}
		if !operationInputPackage(pkg) {
			return nil, fmt.Errorf("%s 中的 *Input 类型必须放在 core/** 或插件目录下；内部契约、工具与入口类型不生成 schema", filepath.ToSlash(filepath.Join(pkg.moduleDir, pkg.relDir)))
		}
		for _, name := range inputNames {
			typeSpec := pkg.types[name]
			if method, exists := pkg.customJSON[name]; exists {
				return nil, typeError(pkg, name, "不支持自定义 JSON 方法 "+method)
			}
			structType, ok := typeSpec.Type.(*ast.StructType)
			if !ok || typeSpec.Assign.IsValid() {
				return nil, typeError(pkg, name, "Input 必须是具名 struct，不能使用类型别名")
			}
			qualified := qualifiedTypeName(pkg, name)
			if previous, exists := seenTS[qualified]; exists {
				return nil, fmt.Errorf("TypeScript 名称 %s 冲突：%s 与 %s", qualified, previous, filepath.ToSlash(filepath.Join(pkg.moduleDir, pkg.relDir, name)))
			}
			seenTS[qualified] = filepath.ToSlash(filepath.Join(pkg.moduleDir, pkg.relDir, name))
			schema, ts, err := structSchema(structType, pkg, map[string]bool{pkg.packageID + "." + name: true}, qualified)
			if err != nil {
				return nil, typeError(pkg, name, err.Error())
			}
			schema["$schema"] = schemaDraft
			schema["title"] = qualified
			data, err := json.MarshalIndent(schema, "", "  ")
			if err != nil {
				return nil, fmt.Errorf("编码 %s 的 JSON Schema 失败：%w", qualified, err)
			}
			rel := filepath.Join(pkg.moduleDir, pkg.relDir, name+".json")
			outputs = append(outputs, outputFile{path: filepath.ToSlash(rel), content: append(data, '\n')})
			tsTypes = append(tsTypes, fmt.Sprintf("export interface %s %s", qualified, ts))
		}
	}
	sort.Slice(outputs, func(i, j int) bool { return outputs[i].path < outputs[j].path })
	sort.Strings(tsTypes)
	tsContent := "// 由 schemagen 生成，请勿手改。\n\n" + strings.Join(tsTypes, "\n\n")
	if len(tsTypes) != 0 {
		tsContent += "\n"
	}
	outputs = append(outputs, outputFile{path: "types.ts", content: []byte(tsContent)})
	return outputs, nil
}

func scanPackages(root string) ([]*packageTypes, error) {
	var packages []*packageTypes
	for _, moduleDir := range []string{"core", "plugins"} {
		moduleRoot := filepath.Join(root, moduleDir)
		err := filepath.WalkDir(moduleRoot, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				if path != moduleRoot && skippedDirectory(entry.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.Type()&fs.ModeSymlink != 0 || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				return nil
			}
			file, parseErr := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments|parser.AllErrors)
			if parseErr != nil {
				return fmt.Errorf("解析 %s 失败：%w", filepath.ToSlash(path), parseErr)
			}
			relDir, relErr := filepath.Rel(moduleRoot, filepath.Dir(path))
			if relErr != nil {
				return relErr
			}
			relDir = filepath.ToSlash(relDir)
			if relDir == "." {
				relDir = ""
			}
			pkg := findPackage(packages, moduleDir, relDir)
			if pkg == nil {
				pkg = &packageTypes{moduleDir: moduleDir, relDir: relDir, packageID: file.Name.Name, types: make(map[string]*ast.TypeSpec), customJSON: make(map[string]string)}
				packages = append(packages, pkg)
			} else if pkg.packageID != file.Name.Name {
				return fmt.Errorf("%s 目录含多个 Go package，schemagen 不支持", filepath.ToSlash(filepath.Join(moduleDir, relDir)))
			}
			for _, declaration := range file.Decls {
				if function, ok := declaration.(*ast.FuncDecl); ok && function.Recv != nil && (function.Name.Name == "MarshalJSON" || function.Name.Name == "UnmarshalJSON") {
					if receiver := receiverTypeName(function.Recv.List[0].Type); receiver != "" {
						pkg.customJSON[receiver] = function.Name.Name
					}
				}
				general, ok := declaration.(*ast.GenDecl)
				if !ok || general.Tok != token.TYPE {
					continue
				}
				for _, spec := range general.Specs {
					typeSpec := spec.(*ast.TypeSpec)
					if _, exists := pkg.types[typeSpec.Name.Name]; exists {
						return fmt.Errorf("%s 中类型 %s 重复声明", filepath.ToSlash(filepath.Join(moduleDir, relDir)), typeSpec.Name.Name)
					}
					pkg.types[typeSpec.Name.Name] = typeSpec
				}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("扫描模块 %s 失败：%w", moduleDir, err)
		}
	}
	sort.Slice(packages, func(i, j int) bool {
		left := filepath.ToSlash(filepath.Join(packages[i].moduleDir, packages[i].relDir))
		right := filepath.ToSlash(filepath.Join(packages[j].moduleDir, packages[j].relDir))
		return left < right
	})
	return packages, nil
}

func receiverTypeName(expression ast.Expr) string {
	if pointer, ok := expression.(*ast.StarExpr); ok {
		expression = pointer.X
	}
	if ident, ok := expression.(*ast.Ident); ok {
		return ident.Name
	}
	return ""
}

func operationInputPackage(pkg *packageTypes) bool {
	if pkg.moduleDir == "core" {
		return pkg.relDir == "core" || strings.HasPrefix(pkg.relDir, "core/")
	}
	return pkg.relDir != "" && !ignoredInputRoot(strings.Split(pkg.relDir, "/")[0])
}

func ignoredInputPackage(pkg *packageTypes) bool {
	if pkg.moduleDir == "core" {
		return pkg.relDir == "contract" || strings.HasPrefix(pkg.relDir, "contract/") ||
			pkg.relDir == "tools" || strings.HasPrefix(pkg.relDir, "tools/") ||
			pkg.relDir == "cmd" || strings.HasPrefix(pkg.relDir, "cmd/")
	}
	return pkg.relDir != "" && ignoredInputRoot(strings.Split(pkg.relDir, "/")[0])
}

func ignoredInputRoot(name string) bool {
	switch name {
	case ".dependencies", ".git", ".work", "archive", "cmd", "deprecated_plugin_reference", "node_modules", "runtimes", "tools", "vendor":
		return true
	default:
		return false
	}
}

func findPackage(packages []*packageTypes, moduleDir, relDir string) *packageTypes {
	for _, pkg := range packages {
		if pkg.moduleDir == moduleDir && pkg.relDir == relDir {
			return pkg
		}
	}
	return nil
}

func qualifiedTypeName(pkg *packageTypes, typeName string) string {
	parts := []string{pkg.moduleDir}
	if pkg.relDir != "" {
		parts = append(parts, strings.Split(pkg.relDir, "/")...)
	}
	parts = append(parts, typeName)
	return sanitizeIdentifier(strings.Join(parts, "_"))
}

func sanitizeIdentifier(value string) string {
	var b strings.Builder
	for i, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || (i > 0 && r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func structSchema(structure *ast.StructType, pkg *packageTypes, stack map[string]bool, at string) (map[string]any, string, error) {
	properties := make(map[string]any)
	required := make([]string, 0)
	tsFields := make([]string, 0)
	seen := make(map[string]bool)
	for _, field := range structure.Fields.List {
		if len(field.Names) == 0 {
			return nil, "", fmt.Errorf("%s：不支持匿名或嵌入字段", at)
		}
		for _, name := range field.Names {
			if !name.IsExported() {
				continue
			}
			tags, err := parseTags(field)
			if err != nil {
				return nil, "", fmt.Errorf("%s.%s：%w", at, name.Name, err)
			}
			if tags.jsonName == "-" {
				continue
			}
			if tags.jsonName == "" {
				return nil, "", fmt.Errorf("%s.%s：必须提供非空 json 字段名", at, name.Name)
			}
			if seen[tags.jsonName] {
				return nil, "", fmt.Errorf("%s：JSON 字段 %q 重复", at, tags.jsonName)
			}
			seen[tags.jsonName] = true
			info, err := describeType(field.Type, pkg, stack, at+"."+name.Name)
			if err != nil {
				return nil, "", err
			}
			propertySchema := info.schema
			if tags.doc != "" {
				propertySchema["description"] = tags.doc
			}
			if err := applyTags(propertySchema, &info, tags, at+"."+name.Name); err != nil {
				return nil, "", err
			}
			properties[tags.jsonName] = propertySchema
			if tags.optional {
				// omitempty 让 JSON 输入字段可以省略。
			} else {
				required = append(required, tags.jsonName)
			}
			tsType := info.ts
			if info.pointer {
				tsType += " | null"
			}
			if tags.enum != nil {
				quoted := make([]string, 0, len(tags.enum))
				for _, value := range tags.enum {
					quoted = append(quoted, strconv.Quote(value))
				}
				tsType = strings.Join(quoted, " | ")
				if info.pointer {
					tsType += " | null"
				}
			}
			if tags.optional {
				tsFields = append(tsFields, fmt.Sprintf("  %s?: %s;", strconv.Quote(tags.jsonName), tsType))
			} else {
				tsFields = append(tsFields, fmt.Sprintf("  %s: %s;", strconv.Quote(tags.jsonName), tsType))
			}
		}
	}
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": true}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema, "{\n" + strings.Join(tsFields, "\n") + "\n}", nil
}

func parseTags(field *ast.Field) (fieldTags, error) {
	if field.Tag == nil {
		return fieldTags{}, fmt.Errorf("缺少 struct tag")
	}
	raw, err := strconv.Unquote(field.Tag.Value)
	if err != nil {
		return fieldTags{}, fmt.Errorf("无法解析 struct tag：%w", err)
	}
	tag := reflect.StructTag(raw)
	jsonValue, hasJSON := tag.Lookup("json")
	if !hasJSON {
		return fieldTags{}, fmt.Errorf("缺少 json tag")
	}
	parts := strings.Split(jsonValue, ",")
	if len(parts) > 2 || (len(parts) == 2 && parts[1] != "omitempty" && parts[1] != "string") {
		return fieldTags{}, fmt.Errorf("json tag 仅支持字段名与 omitempty")
	}
	if len(parts) == 2 && parts[1] == "string" {
		return fieldTags{}, fmt.Errorf("json,string 选项不支持")
	}
	result := fieldTags{jsonName: parts[0], set: make(map[string]bool)}
	result.optional = len(parts) == 2 && parts[1] == "omitempty"
	for _, key := range []string{"doc", "enum", "default", "pattern", "min", "max"} {
		if value, ok := tag.Lookup(key); ok {
			result.set[key] = true
			switch key {
			case "doc":
				result.doc = value
			case "enum":
				for _, item := range strings.Split(value, ",") {
					item = strings.TrimSpace(item)
					if item == "" {
						return fieldTags{}, fmt.Errorf("enum 必须是非空的逗号分隔值")
					}
					result.enum = append(result.enum, item)
				}
			case "default":
				result.defaultV = value
			case "pattern":
				result.pattern = value
			case "min":
				result.min = value
			case "max":
				result.max = value
			}
		}
	}
	return result, nil
}

func describeType(expression ast.Expr, pkg *packageTypes, stack map[string]bool, at string) (typeInfo, error) {
	switch typed := expression.(type) {
	case *ast.Ident:
		switch typed.Name {
		case "string":
			return scalar("string", "string"), nil
		case "bool":
			return scalar("boolean", "boolean"), nil
		case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64", "uintptr", "byte", "rune":
			return scalar("integer", "number"), nil
		case "float32", "float64":
			return scalar("number", "number"), nil
		case "error", "any", "comparable", "complex64", "complex128":
			return typeInfo{}, fmt.Errorf("%s：不支持 Go 类型 %s", at, typed.Name)
		}
		if builtin, ok := pkg.types[typed.Name]; ok {
			if method, exists := pkg.customJSON[typed.Name]; exists {
				return typeInfo{}, fmt.Errorf("%s：不支持自定义 JSON 方法 %s", at, method)
			}
			key := pkg.packageID + "." + typed.Name
			if stack[key] {
				return typeInfo{}, fmt.Errorf("%s：不支持循环类型 %s", at, typed.Name)
			}
			stack[key] = true
			info, err := describeType(builtin.Type, pkg, stack, at)
			delete(stack, key)
			return info, err
		}
		return typeInfo{}, fmt.Errorf("%s：找不到本包类型 %s；不支持导入类型", at, typed.Name)
	case *ast.StarExpr:
		info, err := describeType(typed.X, pkg, stack, at)
		if err != nil {
			return typeInfo{}, err
		}
		info.pointer = true
		addNullable(info.schema)
		return info, nil
	case *ast.ArrayType:
		item, err := describeType(typed.Elt, pkg, stack, at+"[]")
		if err != nil {
			return typeInfo{}, err
		}
		if typed.Len == nil {
			if ident, ok := typed.Elt.(*ast.Ident); ok && (ident.Name == "byte" || ident.Name == "uint8") {
				return typeInfo{}, fmt.Errorf("%s：[]byte JSON 编码为 base64 字符串，当前不支持；请定义明确的字符串输入", at)
			}
		}
		return typeInfo{schema: map[string]any{"type": "array", "items": item.schema}, ts: item.ts + "[]", kind: "array"}, nil
	case *ast.MapType:
		key, ok := typed.Key.(*ast.Ident)
		if !ok || key.Name != "string" {
			return typeInfo{}, fmt.Errorf("%s：只支持 map[string]T", at)
		}
		// JSON 对象的动态值允许任意 JSON；外层仍限定为对象。
		if value, ok := typed.Value.(*ast.Ident); ok && value.Name == "any" {
			return typeInfo{schema: map[string]any{"type": "object", "additionalProperties": map[string]any{}}, ts: "Record<string, unknown>", kind: "map"}, nil
		}
		value, err := describeType(typed.Value, pkg, stack, at+"[value]")
		if err != nil {
			return typeInfo{}, err
		}
		return typeInfo{schema: map[string]any{"type": "object", "additionalProperties": value.schema}, ts: "Record<string, " + value.ts + ">", kind: "map"}, nil
	case *ast.StructType:
		schema, ts, err := structSchema(typed, pkg, stack, at)
		return typeInfo{schema: schema, ts: ts, kind: "object"}, err
	case *ast.ParenExpr:
		return describeType(typed.X, pkg, stack, at)
	case *ast.SelectorExpr:
		// ComputeMode is a string-backed contract type from the shared slots
		// package. Keep schema generation independent from importing Go packages.
		// The field's enum tag supplies the contract values at the boundary.
		if exprName(typed.X) == "slots" && typed.Sel.Name == "ComputeMode" {
			return scalar("string", "string"), nil
		}
		return typeInfo{}, fmt.Errorf("%s：不支持导入类型 %s.%s", at, exprName(typed.X), typed.Sel.Name)
	case *ast.InterfaceType:
		return typeInfo{}, fmt.Errorf("%s：不支持 interface/any 类型", at)
	default:
		return typeInfo{}, fmt.Errorf("%s：不支持 Go 类型语法 %T", at, expression)
	}
}

func scalar(schemaType, tsType string) typeInfo {
	return typeInfo{schema: map[string]any{"type": schemaType}, ts: tsType, kind: schemaType}
}

func exprName(expression ast.Expr) string {
	if ident, ok := expression.(*ast.Ident); ok {
		return ident.Name
	}
	return "<包>"
}

func addNullable(schema map[string]any) {
	value, ok := schema["type"].(string)
	if ok {
		schema["type"] = []string{value, "null"}
	}
}

func applyTags(schema map[string]any, info *typeInfo, tags fieldTags, at string) error {
	if tags.set["enum"] {
		if info.kind != "string" {
			return fmt.Errorf("%s：enum 只支持 string 字段", at)
		}
		if len(tags.enum) == 0 {
			return fmt.Errorf("%s：enum 不能为空", at)
		}
		schema["enum"] = tags.enum
	}
	if tags.set["default"] {
		value, err := parseDefault(tags.defaultV, info.kind)
		if err != nil {
			return fmt.Errorf("%s：default 无效：%w", at, err)
		}
		schema["default"] = value
	}
	if tags.set["pattern"] {
		if info.kind != "string" {
			return fmt.Errorf("%s：pattern 只支持 string 字段", at)
		}
		if tags.pattern == "" {
			return fmt.Errorf("%s：pattern 不能为空", at)
		}
		if _, err := regexp.Compile(tags.pattern); err != nil {
			return fmt.Errorf("%s：pattern 必须是 RE2 兼容表达式：%w", at, err)
		}
		schema["pattern"] = tags.pattern
	}
	for _, bound := range []struct{ key, value string }{{"min", tags.min}, {"max", tags.max}} {
		if !tags.set[bound.key] {
			continue
		}
		value, err := parseBound(bound.value, info.kind)
		if err != nil {
			return fmt.Errorf("%s：%s 无效：%w", at, bound.key, err)
		}
		property := boundProperty(bound.key, info.kind)
		schema[property] = value.text
	}
	if tags.set["min"] && tags.set["max"] {
		min, _ := parseBound(tags.min, info.kind)
		max, _ := parseBound(tags.max, info.kind)
		if min.Cmp(max) > 0 {
			return fmt.Errorf("%s：min 不能大于 max", at)
		}
	}
	return nil
}

func parseDefault(value, kind string) (any, error) {
	switch kind {
	case "string":
		return value, nil
	case "boolean":
		parsed, err := strconv.ParseBool(value)
		return parsed, err
	case "integer":
		if strings.HasPrefix(value, "-") {
			parsed, err := strconv.ParseInt(value, 10, 64)
			return json.Number(strconv.FormatInt(parsed, 10)), err
		}
		parsed, err := strconv.ParseUint(value, 10, 64)
		return json.Number(strconv.FormatUint(parsed, 10)), err
	case "number":
		parsed, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsInf(parsed, 0) || math.IsNaN(parsed) {
			if err == nil {
				err = fmt.Errorf("数字必须有限")
			}
			return nil, err
		}
		return json.Number(strconv.FormatFloat(parsed, 'f', -1, 64)), nil
	default:
		return nil, fmt.Errorf("该类型不支持 default")
	}
}

type boundValue struct {
	number float64
	text   json.Number
}

func (v boundValue) Cmp(other boundValue) int {
	if v.number < other.number {
		return -1
	}
	if v.number > other.number {
		return 1
	}
	return 0
}

func parseBound(value, kind string) (boundValue, error) {
	switch kind {
	case "integer", "number":
		parsed, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			if err == nil {
				err = fmt.Errorf("数字必须有限")
			}
			return boundValue{}, err
		}
		return boundValue{number: parsed, text: json.Number(strconv.FormatFloat(parsed, 'f', -1, 64))}, nil
	case "string", "array", "map":
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return boundValue{}, err
		}
		if parsed < 0 {
			return boundValue{}, fmt.Errorf("长度下限不能为负数")
		}
		return boundValue{number: float64(parsed), text: json.Number(strconv.FormatInt(parsed, 10))}, nil
	default:
		return boundValue{}, fmt.Errorf("该类型不支持 min/max")
	}
}

func boundProperty(tag, kind string) string {
	if kind == "string" {
		if tag == "min" {
			return "minLength"
		}
		return "maxLength"
	}
	if kind == "array" {
		if tag == "min" {
			return "minItems"
		}
		return "maxItems"
	}
	if kind == "map" {
		if tag == "min" {
			return "minProperties"
		}
		return "maxProperties"
	}
	if tag == "min" {
		return "minimum"
	}
	return "maximum"
}

func typeError(pkg *packageTypes, name, reason string) error {
	path := filepath.ToSlash(filepath.Join(pkg.moduleDir, pkg.relDir))
	return fmt.Errorf("%s.%s：%s", path, name, reason)
}

func checkOutputs(schemaDir string, outputs []outputFile) error {
	want := make(map[string][]byte, len(outputs))
	for _, output := range outputs {
		want[filepath.Clean(output.path)] = output.content
	}
	for _, output := range outputs {
		path := filepath.Clean(output.path)
		actual, err := os.ReadFile(filepath.Join(schemaDir, path))
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("schema 生成物缺失：%s；运行 go run ./core/tools/schemagen", filepath.ToSlash(path))
			}
			return fmt.Errorf("读取 schema 生成物 %s 失败：%w", filepath.ToSlash(path), err)
		}
		if string(actual) != string(output.content) {
			return fmt.Errorf("schema 生成物已漂移：%s；运行 go run ./core/tools/schemagen", filepath.ToSlash(path))
		}
	}
	var extras []string
	err := filepath.WalkDir(schemaDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) && path == schemaDir {
				return nil
			}
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".json") && entry.Name() != "types.ts" {
			return nil
		}
		rel, err := filepath.Rel(schemaDir, path)
		if err != nil {
			return err
		}
		if _, exists := want[filepath.Clean(rel)]; !exists {
			extras = append(extras, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("检查 schema 目录失败：%w", err)
	}
	if len(extras) > 0 {
		sort.Strings(extras)
		return fmt.Errorf("schema 含过期生成物：%s；运行 go run ./core/tools/schemagen", strings.Join(extras, ", "))
	}
	return nil
}

func writeOutputs(schemaDir string, outputs []outputFile) error {
	if err := os.MkdirAll(schemaDir, 0o755); err != nil {
		return fmt.Errorf("创建 schema 目录失败：%w", err)
	}
	want := make(map[string]bool, len(outputs))
	for _, output := range outputs {
		want[filepath.Clean(output.path)] = true
	}
	var stale []string
	if err := filepath.WalkDir(schemaDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || (!strings.HasSuffix(entry.Name(), ".json") && entry.Name() != "types.ts") {
			return nil
		}
		rel, err := filepath.Rel(schemaDir, path)
		if err != nil {
			return err
		}
		if !want[filepath.Clean(rel)] {
			stale = append(stale, path)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("查找过期 schema 生成物失败：%w", err)
	}
	for _, path := range stale {
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("删除过期 schema 生成物 %s 失败：%w", filepath.ToSlash(path), err)
		}
	}
	for _, output := range outputs {
		path := filepath.Join(schemaDir, output.path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("创建目录 %s 失败：%w", filepath.ToSlash(filepath.Dir(path)), err)
		}
		if existing, err := os.ReadFile(path); err == nil && string(existing) == string(output.content) {
			continue
		} else if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("读取 %s 失败：%w", filepath.ToSlash(output.path), err)
		}
		if err := os.WriteFile(path, output.content, 0o644); err != nil {
			return fmt.Errorf("写入 %s 失败：%w", filepath.ToSlash(output.path), err)
		}
	}
	return nil
}

func skippedDirectory(name string) bool {
	switch name {
	case ".dependencies", ".git", ".work", "archive", "deprecated_plugin_reference", "node_modules", "runtimes", "vendor":
		return true
	default:
		return false
	}
}
