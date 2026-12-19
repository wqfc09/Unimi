package oauth

import (
	"context"
	"regexp"
	"slices"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
)

type pendingRegistration struct {
	client  Client
	expires time.Time
}

func reviewGemini(c Client) bool {
	return c.ID == "gemini" && c.AllowRegistration && len(c.RedirectURIs) == 0 && c.SecretSHA256 == ""
}

// 仅接受个人网页连接，同一登记的生产、沙箱和测试回调必须指向同一应用。
var geminiCallback = regexp.MustCompile(`^https://oauth-redirect(?:-sandbox|-test)?\.googleusercontent\.com/[ra]/(user_bound_custom-mcp-[A-Za-z0-9._~-]+)$`)

func matchesRegistration(template Client, redirects []string) bool {
	if !reviewGemini(template) {
		return redirectSubset(template.RedirectURIs, redirects)
	}
	if len(redirects) == 0 || len(redirects) > 6 {
		return false
	}
	var app string
	for i, uri := range redirects {
		match := geminiCallback.FindStringSubmatch(uri)
		if match == nil || (i > 0 && app != match[1]) || slices.Contains(redirects[:i], uri) {
			return false
		}
		app = match[1]
	}
	return true
}

// 注册端点公开，未审批的登记只短暂占用有限内存。
func (s *PersistentServer) queueRegistration(client Client) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Now()
	for id, entry := range s.pending {
		if !now.Before(entry.expires) {
			delete(s.pending, id)
		}
	}
	if len(s.pending) >= 64 {
		return false
	}
	s.pending[client.ID] = pendingRegistration{client, now.Add(10 * time.Minute)}
	return true
}

// PendingRedirects 只供授权页展示。待审客户端不进入可换码的 clients。
func (s *PersistentServer) PendingRedirects(req AuthorizationRequest) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.pending[req.ClientID]
	if !ok || !s.cfg.Now().Before(entry.expires) || s.validateClientRequest(entry.client, req) != nil {
		return nil
	}
	return slices.Clone(entry.client.RedirectURIs)
}

// ReviewRegistration 由宿主验证节点管理员身份后调用，批准只登记回调。
func (s *PersistentServer) ReviewRegistration(ctx context.Context, id string, approve bool) error {
	s.mu.Lock()
	entry, ok := s.pending[id]
	delete(s.pending, id)
	s.mu.Unlock()
	if !ok || !s.cfg.Now().Before(entry.expires) {
		return errs.New(errs.NotFound, "oauth_review_expired", "登记已过期或处理")
	}
	if !approve {
		return nil
	}
	return s.saveRegistration(ctx, entry.client, s.templates["gemini"])
}
