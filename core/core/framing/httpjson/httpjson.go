// Package httpjson 是一问一答的 JSON 帧格式（0097 决定 3）：请求体是 op.Request，
// 响应体是完整的 op.Result。HTTP 状态码如何表达操作错误由面决定。
package httpjson

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
)

// Status 决定操作错误是否映射为 HTTP 状态码。
type Status int

const (
	// StatusFromError 用错误码映射 HTTP 状态（管理面沿用的旧行为）。
	StatusFromError Status = iota
	// StatusAlwaysOK 让操作错误一律 200 + error；HTTP 状态码只表达传输与认证层面的失败
	// （客户端面，用户 2026-11-16 确定）。
	StatusAlwaysOK
)

// MaxRequestBytes 是操作请求体的默认上限。
const MaxRequestBytes = 1 << 20

// DecodeRequest 读取一个 op.Request；多余内容与超长请求体都视为无效输入。
func DecodeRequest(w http.ResponseWriter, r *http.Request, limit int64) (op.Request, *errs.Error) {
	if limit <= 0 {
		limit = MaxRequestBytes
	}
	var request op.Request
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if err := decoder.Decode(&request); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return op.Request{}, errs.New(errs.InvalidInput, "request_too_large", "请求体超过上限")
		}
		return op.Request{}, errs.New(errs.InvalidInput, "invalid_request", "请求不是有效的操作 JSON")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return op.Request{}, errs.New(errs.InvalidInput, "invalid_request", "请求体只能包含一个操作")
	}
	return request, nil
}

// WriteResult 写出完整的 op.Result。
func WriteResult(w http.ResponseWriter, result op.Result, status Status) {
	data, err := json.Marshal(result)
	if err != nil {
		result = op.Result{Op: result.Op, Err: errs.New(errs.Internal, "result_encoding", "操作结果无法编码")}
		data, _ = json.Marshal(result)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if result.Err != nil && status == StatusFromError {
		w.WriteHeader(result.Err.Code.HTTPStatus())
	}
	_, _ = w.Write(data)
}

// WriteTransportError 写出传输或认证层面的失败（如 401 未登录）；
// 响应体仍是 op.Result，便于前端统一解析。
func WriteTransportError(w http.ResponseWriter, code int, failure *errs.Error) {
	data, _ := json.Marshal(op.Result{Err: failure})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(data)
}
