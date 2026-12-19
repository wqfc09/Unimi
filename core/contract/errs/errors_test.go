package errs_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/base"
	"github.com/wqfc09/unimi/core/contract/errs"
)

func TestCodesAndNormalize(t *testing.T) {
	cases := []struct {
		code   errs.Code
		retry  bool
		status int
	}{{errs.InvalidInput, false, 400}, {errs.NotFound, false, 404}, {errs.PermissionDenied, false, 403}, {errs.Conflict, false, 409}, {errs.Precondition, false, 412}, {errs.Unavailable, true, 503}, {errs.Timeout, true, 504}, {errs.UnknownOutcome, false, 502}, {errs.Cancelled, false, 499}, {errs.Internal, false, 500}}
	for _, tt := range cases {
		t.Run(string(tt.code), func(t *testing.T) {
			e := errs.New(tt.code, "reason", "消息")
			if e.Retryable != tt.retry || tt.code.HTTPStatus() != tt.status || e.SideEffect != errs.SideEffectNone {
				t.Fatalf("错误码默认值不匹配：%+v", e)
			}
		})
	}
	cause := errors.New("secret-token")
	for _, input := range []error{cause, fmt.Errorf("wrapped: %w", errs.New(errs.Conflict, "conflict", "冲突"))} {
		e := errs.Normalize(input)
		if e.Code != errs.Internal || e.Cause != input || !errors.Is(e, input) {
			t.Fatalf("普通错误未保留 Cause：%+v", e)
		}
	}
	e := errs.New(errs.Precondition, "not_ready", "未就绪")
	if errs.Normalize(e) != e || errs.Normalize(nil) != nil {
		t.Fatal("契约错误或 nil 未保留")
	}
}
func TestSafeProjection(t *testing.T) {
	e := errs.Wrap(errors.New("private-secret"), errs.Precondition, "path_belongs_to_workspace", "unimi://PC/myapp/src/a.go 属于 ws_myapp（kind=git），直接写入会绕过版本协调。")
	e.Op = "op_01JC8Z4K…"
	e.Target = "unimi://PC/myapp/src/a.go"
	e.Stage = "handler"
	e.NextActions = []base.Suggestion{{Op: "workspace.checkout", Args: map[string]any{"workspace": "ws_myapp"}, Why: "在副本里修改"}}
	got, err := json.Marshal(e.Project())
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"error":{"code":"precondition","reason":"path_belongs_to_workspace","message":"unimi://PC/myapp/src/a.go 属于 ws_myapp（kind=git），直接写入会绕过版本协调。","op":"op_01JC8Z4K…","target":"unimi://PC/myapp/src/a.go","retryable":false,"side_effect":"none","details":{},"next_actions":[{"op":"workspace.checkout","args":{"workspace":"ws_myapp"},"why":"在副本里修改"}]}}`
	var a, b any
	if err = json.Unmarshal(got, &a); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("投影不符合冻结形状：%s", got)
	}
	direct, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"Cause", "cause", "stage", "handler", "private-secret"} {
		if strings.Contains(string(direct), private) {
			t.Fatalf("内部字段泄露：%s", direct)
		}
	}
}
