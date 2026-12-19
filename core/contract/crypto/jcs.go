// Package crypto 提供 L2a 契约使用的 JSON 确定性编码与 Ed25519 原语。
//
// JSON Canonicalization Scheme（JCS，RFC 8785）不是 encoding/json 的输出
// 格式。Canonicalize 会解析 JSON、按 UTF-16 码元排序对象成员，并按
// ECMAScript 的双精度数字格式重新编码。
package crypto

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

type objectMember struct {
	key   string
	value any
}

type objectValue []objectMember

// Canonicalize 返回 raw 的 RFC 8785 JCS canonical bytes。
// 输入必须是合法 UTF-8 JSON，重复对象成员、非有限数字和尾随数据都会报错。
func Canonicalize(raw []byte) ([]byte, error) {
	if !utf8.Valid(raw) {
		return nil, errors.New("json is not valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := decode(decoder)
	if err != nil {
		return nil, fmt.Errorf("decode JSON: %w", err)
	}
	if _, err := decoder.Token(); err == nil {
		return nil, errors.New("trailing JSON data")
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("decode trailing JSON: %w", err)
	}

	out := make([]byte, 0, len(raw))
	if err := appendValue(&out, value); err != nil {
		return nil, err
	}
	return out, nil
}

// CanonicalBytes 是 Canonicalize 的可读别名，供签名调用点使用。
func CanonicalBytes(raw []byte) ([]byte, error) { return Canonicalize(raw) }

func decode(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch delimiter := token.(type) {
	case json.Delim:
		switch delimiter {
		case '{':
			members := make(objectValue, 0)
			seen := make(map[string]struct{})
			for decoder.More() {
				keyToken, err := decoder.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyToken.(string)
				if !ok {
					return nil, errors.New("object member name is not a string")
				}
				if _, exists := seen[key]; exists {
					return nil, fmt.Errorf("duplicate object member %q", key)
				}
				seen[key] = struct{}{}
				value, err := decode(decoder)
				if err != nil {
					return nil, err
				}
				members = append(members, objectMember{key: key, value: value})
			}
			closeToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			if closeToken != json.Delim('}') {
				return nil, errors.New("object is not closed")
			}
			return members, nil
		case '[':
			values := make([]any, 0)
			for decoder.More() {
				value, err := decode(decoder)
				if err != nil {
					return nil, err
				}
				values = append(values, value)
			}
			closeToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			if closeToken != json.Delim(']') {
				return nil, errors.New("array is not closed")
			}
			return values, nil
		default:
			return nil, fmt.Errorf("unexpected JSON delimiter %q", delimiter)
		}
	default:
		return token, nil
	}
}

func appendValue(out *[]byte, value any) error {
	switch value := value.(type) {
	case nil:
		*out = append(*out, "null"...)
	case bool:
		if value {
			*out = append(*out, "true"...)
		} else {
			*out = append(*out, "false"...)
		}
	case string:
		*out = appendJSONString(*out, value)
	case json.Number:
		number, err := canonicalNumber(value.String())
		if err != nil {
			return err
		}
		*out = append(*out, number...)
	case []any:
		*out = append(*out, '[')
		for index, element := range value {
			if index > 0 {
				*out = append(*out, ',')
			}
			if err := appendValue(out, element); err != nil {
				return err
			}
		}
		*out = append(*out, ']')
	case objectValue:
		sort.Slice(value, func(left, right int) bool {
			return utf16Less(value[left].key, value[right].key)
		})
		*out = append(*out, '{')
		for index, member := range value {
			if index > 0 {
				*out = append(*out, ',')
			}
			*out = appendJSONString(*out, member.key)
			*out = append(*out, ':')
			if err := appendValue(out, member.value); err != nil {
				return err
			}
		}
		*out = append(*out, '}')
	default:
		return fmt.Errorf("unsupported JSON value %T", value)
	}
	return nil
}

func utf16Less(left, right string) bool {
	leftUnits := utf16.Encode([]rune(left))
	rightUnits := utf16.Encode([]rune(right))
	for index := 0; index < len(leftUnits) && index < len(rightUnits); index++ {
		if leftUnits[index] != rightUnits[index] {
			return leftUnits[index] < rightUnits[index]
		}
	}
	return len(leftUnits) < len(rightUnits)
}

func appendJSONString(out []byte, value string) []byte {
	const hexadecimal = "0123456789abcdef"
	out = append(out, '"')
	for _, character := range value {
		switch character {
		case '"', '\\':
			out = append(out, '\\', byte(character))
		case '\b':
			out = append(out, '\\', 'b')
		case '\f':
			out = append(out, '\\', 'f')
		case '\n':
			out = append(out, '\\', 'n')
		case '\r':
			out = append(out, '\\', 'r')
		case '\t':
			out = append(out, '\\', 't')
		default:
			if character < 0x20 {
				out = append(out, '\\', 'u', '0', '0', hexadecimal[character>>4], hexadecimal[character&0x0f])
			} else {
				out = append(out, string(character)...)
			}
		}
	}
	return append(out, '"')
}

func canonicalNumber(raw string) (string, error) {
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return "", fmt.Errorf("JSON number %q is not an IEEE-754 double: %w", raw, err)
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return "", fmt.Errorf("JSON number %q is not finite", raw)
	}
	if value == 0 {
		return "0", nil
	}

	negative := value < 0
	if negative {
		value = -value
	}
	var result string
	if value >= 1e-6 && value < 1e21 {
		result = strconv.FormatFloat(value, 'f', -1, 64)
	} else {
		result = strconv.FormatFloat(value, 'e', -1, 64)
		marker := strings.IndexByte(result, 'e')
		exponent := result[marker+1:]
		sign := byte('+')
		switch exponent[0] {
		case '-':
			sign = '-'
			exponent = exponent[1:]
		case '+':
			exponent = exponent[1:]
		}
		exponent = strings.TrimLeft(exponent, "0")
		if exponent == "" {
			exponent = "0"
		}
		result = result[:marker] + "e" + string(sign) + exponent
	}
	if negative {
		result = "-" + result
	}
	return result, nil
}
