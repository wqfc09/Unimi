package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/core/core/obs"
	"github.com/wqfc09/unimi/core/core/store"
)

func TestClientKeyHTTPRejectsAgentCallerClaim(t *testing.T) {
	state, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"), "node_test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	authenticator, err := NewLocalAuthenticator(context.Background(), state, "node_test")
	if err != nil {
		t.Fatal(err)
	}
	record := obs.New(state.DB(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	handler := clientKeysHandler(authenticator, state, record, authz.NewTokens(state, "node_test"), "node_test", "issue")
	request := httptest.NewRequest(http.MethodPost, "/client/issue", strings.NewReader(`{"agent_thread":"thr_claimed","label":"forged","expires_at":"2099-01-01T00:00:00Z","scopes":[{"node":"node_test","risk":["read"]}]}`))
	response := httptest.NewRecorder()
	handler(response, request)
	var result op.Result
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Err == nil || result.Err.Code != errs.InvalidInput {
		t.Fatalf("普通HTTP入口接受Agent来源声明: %+v", result)
	}
	var count int
	if err := state.DB().QueryRow(`SELECT count(*) FROM authz_client WHERE auth_kind='api_key'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("伪造请求仍签发凭据: %d %v", count, err)
	}
}

func TestAgentCallerCannotBypassPrivateCopyThroughHostTools(t *testing.T) {
	policy := apiKeyExecutionPolicy{base: scopeTestPolicy{}, checkAgent: func(context.Context, authz.Request) error { return nil }}
	agentCtx := authz.WithPrincipal(context.Background(), authz.Principal{ID: "prn_fixture", Client: "cli_fixture", AgentThread: "thr_fixture", TokenHash: "verified-token"})
	for _, operation := range []string{"fs.read", "fs.write", "exec.run", "snapshot.restore", "workspace.list"} {
		err := policy.Check(agentCtx, authz.Request{Operation: operation, Risk: op.RiskWrite, Resources: []string{"ws_fixture"}})
		if err == nil || errs.Normalize(err).Reason != "agent_private_workspace_required" {
			t.Fatalf("Agent取得宿主入口%s: %v", operation, err)
		}
	}
	if err := policy.Check(agentCtx, authz.Request{Operation: "work.cancel", Risk: op.RiskWrite}); err == nil || errs.Normalize(err).Reason != "agent_task_control_required" {
		t.Fatal("Agent绕过创建者控制取消宿主任务", err)
	}
	if err := policy.Check(agentCtx, authz.Request{Operation: "plan.update", Risk: op.RiskWrite, Resources: []string{"ws_fixture"}}); err != nil {
		t.Fatal(err)
	}
	userCtx := authz.WithPrincipal(context.Background(), authz.Principal{ID: "prn_fixture", Client: "cli_user", TokenHash: "user-token"})
	if err := policy.Check(userCtx, authz.Request{Operation: "fs.write", Risk: op.RiskWrite, Resources: []string{"ws_fixture"}}); err != nil {
		t.Fatal("普通用户授权入口改变", err)
	}
}
