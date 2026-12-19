package app

import (
	"net/http"

	"github.com/wqfc09/unimi/core/core/face"
)

// registerOAuthHandler 在客户端面挂载与提供方无关的 OAuth API 路由（0097：OAuth 全部路由
// 在客户端面，浏览器可达）。handler 为 nil 时不挂载，正式启动不会暗中启用内存授权服务器。
// 同意页由 oauthUIHandler 提供，直到浏览器会话与授权服务器接通。
func registerOAuthHandler(mux *face.Mux, handler http.Handler) error {
	if handler == nil {
		return nil
	}
	for _, route := range []struct {
		pattern string
		framing face.Framing
	}{
		{"GET /.well-known/oauth-authorization-server", face.HTTPJSON},
		{"POST /oauth/token", face.HTTPJSON},
		{"POST /oauth/revoke", face.HTTPJSON},
	} {
		if err := mux.Mount(route.pattern, route.framing, handler); err != nil {
			return err
		}
	}
	return nil
}
