package dispatch

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
)

// SearchInput 按名称或说明查找当前身份可发现的已加载操作；留空返回全部。
type SearchInput struct {
	Query string `json:"query,omitempty" doc:"操作名称或说明中的关键词；留空列出当前可发现的操作"`
}

// CatalogDefinitions 提供公开操作发现入口，由组装层与其他 Core 操作一起登记。
func (d *Dispatcher) CatalogDefinitions() []op.Def {
	return []op.Def{{Name: "tools.search", Summary: "查找当前身份可发现的已加载操作与参数", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisAlways, Input: SearchInput{}, Output: []op.Description{}, Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
		return d.catalog(ctx, args.(SearchInput).Query)
	}}}
}

func (d *Dispatcher) catalog(ctx context.Context, query string) ([]op.Description, error) {
	d.mu.RLock()
	defs := make([]op.Def, 0, len(d.operations))
	for _, reg := range d.operations {
		if reg.def.Visibility != op.VisInternal {
			defs = append(defs, reg.def)
		}
	}
	d.mu.RUnlock()
	result := make([]op.Description, 0, len(defs))
	terms := strings.Fields(strings.ToLower(query))
	for _, def := range defs {
		matched := len(terms) == 0
		for _, term := range terms {
			if strings.Contains(strings.ToLower(def.Name+" "+def.Summary), term) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		// 无参数时只能检查节点、操作和风险；资源权限留待真实调用检查。
		if err := d.authorizer.Check(ctx, authz.Request{Node: d.node, Operation: def.Name, Risk: def.Risk, Discovery: true}); err != nil {
			code := errs.Normalize(err).Code
			if code == errs.PermissionDenied || code == errs.Precondition {
				continue
			}
			return nil, err
		}
		desc, err := describe(def)
		if err != nil {
			return nil, err
		}
		result = append(result, desc)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

// RegisteredDescription 供组装层读取指定插件的公开声明。调用权限仍由派发流水线核验。
func (d *Dispatcher) RegisteredDescription(plugin, name string) (op.Description, error) {
	d.mu.RLock()
	reg, ok := d.operations[name]
	d.mu.RUnlock()
	if !ok || reg.plugin != plugin || reg.def.Visibility == op.VisInternal {
		return op.Description{}, errs.New(errs.NotFound, "operation_missing", "未找到指定插件的公开操作")
	}
	return describe(reg.def)
}

func describe(def op.Def) (op.Description, error) {
	schema := map[string]any{"type": "object", "properties": map[string]any{}}
	if def.Input != nil {
		typ := reflect.TypeOf(def.Input)
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		var err error
		schema, err = inputSchema(typ)
		if err != nil {
			return op.Description{}, err
		}
	}
	return op.Description{Name: def.Name, ExternalName: op.ExternalToolName(def.Name), Summary: def.Summary, Risk: def.Risk, Mode: def.Mode, Idempotency: def.Idempotency, Visibility: def.Visibility, InputSchema: schema, InvocationCheckNeeded: true, ResourceCheckNeeded: def.Resource != nil}, nil
}

func inputSchema(typ reflect.Type) (map[string]any, error) {
	if typ.Kind() == reflect.Pointer {
		schema, err := inputSchema(typ.Elem())
		if err == nil {
			if kind, ok := schema["type"].(string); ok {
				schema["type"] = []string{kind, "null"}
			}
		}
		return schema, err
	}
	schema := map[string]any{}
	switch typ.Kind() {
	case reflect.String:
		schema["type"] = "string"
	case reflect.Bool:
		schema["type"] = "boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		schema["type"] = "integer"
	case reflect.Float32, reflect.Float64:
		schema["type"] = "number"
	case reflect.Slice, reflect.Array:
		items, err := inputSchema(typ.Elem())
		if err != nil {
			return nil, err
		}
		schema["type"], schema["items"] = "array", items
	case reflect.Map:
		items, err := inputSchema(typ.Elem())
		if err != nil {
			return nil, err
		}
		schema["type"], schema["additionalProperties"] = "object", items
	case reflect.Interface:
	case reflect.Struct:
		properties := map[string]any{}
		required := []string{}
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			parts := strings.Split(field.Tag.Get("json"), ",")
			if !field.IsExported() || parts[0] == "-" {
				continue
			}
			name := parts[0]
			if name == "" {
				name = field.Name
			}
			property, err := inputSchema(field.Type)
			if err != nil {
				return nil, err
			}
			fieldType := field.Type
			for fieldType.Kind() == reflect.Pointer {
				fieldType = fieldType.Elem()
			}
			if doc := field.Tag.Get("doc"); doc != "" {
				property["description"] = doc
			}
			if pattern := field.Tag.Get("pattern"); pattern != "" {
				property["pattern"] = pattern
			}
			if enum := field.Tag.Get("enum"); enum != "" {
				values := []any{}
				for _, value := range strings.Split(enum, ",") {
					values = append(values, value)
				}
				if field.Type.Kind() == reflect.Pointer {
					values = append(values, nil)
				}
				property["enum"] = values
			}
			def, hasDefault := field.Tag.Lookup("default")
			if hasDefault {
				var value any = def
				if fieldType.Kind() != reflect.String {
					if err := json.Unmarshal([]byte(def), &value); err != nil {
						return nil, errs.Wrap(err, errs.Internal, "invalid_input_definition", "操作默认值无效")
					}
				}
				property["default"] = value
			}
			for _, bound := range []string{"min", "max"} {
				if value, ok := field.Tag.Lookup(bound); ok {
					number, err := strconv.ParseFloat(value, 64)
					if err != nil {
						return nil, errs.Wrap(err, errs.Internal, "invalid_input_definition", "操作范围定义无效")
					}
					key := "minimum"
					if bound == "max" {
						key = "maximum"
					}
					if fieldType.Kind() == reflect.String {
						key = bound + "Length"
					} else if fieldType.Kind() == reflect.Array || fieldType.Kind() == reflect.Slice {
						key = bound + "Items"
					} else if fieldType.Kind() == reflect.Map {
						key = bound + "Properties"
					}
					property[key] = number
				}
			}
			optional := false
			for _, option := range parts[1:] {
				optional = optional || option == "omitempty" || option == "omitzero"
			}
			if !optional && !hasDefault {
				required = append(required, name)
			}
			properties[name] = property
		}
		schema["type"], schema["properties"] = "object", properties
		if len(required) > 0 {
			schema["required"] = required
		}
	default:
		return nil, errs.New(errs.Internal, "invalid_input_definition", "操作输入包含不支持的参数类型")
	}
	return schema, nil
}
