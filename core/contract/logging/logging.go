// Package logging 让插件取得调用上下文中的日志器，无需依赖 Core 实现。
package logging

import (
	"context"
	"log/slog"
)

type key struct{}

// WithLogger 由宿主在操作入口注入带定位字段的日志器。
func WithLogger(ctx context.Context, logger *slog.Logger) context.Context {
	return context.WithValue(ctx, key{}, logger)
}

// Log 返回宿主注入的日志器；操作外使用进程默认日志器。
func Log(ctx context.Context) *slog.Logger {
	if logger, ok := ctx.Value(key{}).(*slog.Logger); ok {
		return logger
	}
	return slog.Default()
}
