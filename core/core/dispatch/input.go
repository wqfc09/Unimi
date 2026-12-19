package dispatch

import (
	"encoding/json"
	"fmt"
	"github.com/wqfc09/unimi/core/contract/errs"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

// validate 只在请求边界检查字段，插件接收已经解码的结构体。
func validate(value reflect.Value, fields map[string]json.RawMessage) error {
	typ := value.Type()
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if !field.IsExported() {
			continue
		}
		parts := strings.Split(field.Tag.Get("json"), ",")
		name := parts[0]
		if name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		optional := false
		for _, p := range parts[1:] {
			if p == "omitempty" || p == "omitzero" {
				optional = true
			}
		}
		raw, present := fields[name]
		v := value.Field(i)
		bad := func(reason, msg string) error { return errs.New(errs.InvalidInput, reason, msg).With("field", name) }
		if present && string(raw) == "null" && v.Kind() != reflect.Pointer {
			return bad("invalid_arguments", "参数不能为 null")
		}
		if !present {
			if def, ok := field.Tag.Lookup("default"); ok {
				defaultJSON := def
				if v.Kind() == reflect.String {
					b, _ := json.Marshal(def)
					defaultJSON = string(b)
				}
				if err := json.Unmarshal([]byte(defaultJSON), v.Addr().Interface()); err != nil {
					return errs.Wrap(err, errs.Internal, "invalid_input_definition", "操作默认值无效")
				}
			} else if !optional {
				return bad("required_field", "缺少必填参数")
			} else {
				continue
			}
		}
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				continue
			}
			v = v.Elem()
		}
		if enum := field.Tag.Get("enum"); enum != "" {
			actual := fmt.Sprint(v.Interface())
			matched := false
			for _, option := range strings.Split(enum, ",") {
				if actual == option {
					matched = true
					break
				}
			}
			if !matched {
				return bad("invalid_enum", "参数不在允许值中")
			}
		}
		if pattern := field.Tag.Get("pattern"); pattern != "" {
			re, err := regexp.Compile(pattern)
			if err != nil {
				return errs.Wrap(err, errs.Internal, "invalid_input_definition", "操作正则定义无效")
			}
			if v.Kind() != reflect.String || !re.MatchString(v.String()) {
				return bad("invalid_pattern", "参数格式不符合要求")
			}
		}
		for _, bound := range []string{"min", "max"} {
			if limit := field.Tag.Get(bound); limit != "" {
				n, err := strconv.ParseFloat(limit, 64)
				if err != nil {
					return errs.Wrap(err, errs.Internal, "invalid_input_definition", "操作范围定义无效")
				}
				var actual float64
				switch v.Kind() {
				case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
					actual = float64(v.Int())
				case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
					actual = float64(v.Uint())
				case reflect.Float32, reflect.Float64:
					actual = v.Float()
				case reflect.String:
					actual = float64(len([]rune(v.String())))
				case reflect.Array, reflect.Slice, reflect.Map:
					actual = float64(v.Len())
				default:
					return errs.New(errs.Internal, "invalid_input_definition", "范围标签用于不支持的类型")
				}
				if bound == "min" && actual < n || bound == "max" && actual > n {
					return bad("out_of_range", "参数超出允许范围")
				}
			}
		}
		if v.Kind() == reflect.Struct && present {
			var nested map[string]json.RawMessage
			if err := json.Unmarshal(raw, &nested); err == nil && nested != nil {
				if err := validate(v, nested); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
