// Package web 打包前端外壳的构建产物（go:embed），经客户端面同源提供（0097）。
//
// 构建：pnpm -C web install && pnpm -C web build，产物写入 web/build。
// 未构建时只提供一页说明，Go 程序照常编译。
package web

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:build
var embedded embed.FS

// Built 报告构建产物是否已打包进二进制。
func Built() bool {
	_, err := fs.Stat(embedded, "build/index.html")
	return err == nil
}

// Handler 提供前端静态资源：已有文件直接返回；无扩展名的路径回落到 index.html
// （前端路由）；带哈希的 assets 长期缓存，index.html 不缓存。
func Handler() http.Handler {
	root, err := fs.Sub(embedded, "build")
	if err != nil {
		panic(err)
	}
	files := http.FileServerFS(root)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 静态资源只有 GET/HEAD；其他方法落到这里说明没有对应路由（如管理面的 /client/*）。
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		if !Built() {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(notBuilt))
			return
		}
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if name == "" || name == "index.html" {
			serveIndex(w, r, root)
			return
		}
		if strings.HasPrefix(name, ".") || strings.Contains(name, "/.") {
			http.NotFound(w, r)
			return
		}
		if info, err := fs.Stat(root, name); err == nil && !info.IsDir() {
			if strings.HasPrefix(name, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
			files.ServeHTTP(w, r)
			return
		}
		if path.Ext(name) != "" {
			http.NotFound(w, r)
			return
		}
		serveIndex(w, r, root)
	})
}

func serveIndex(w http.ResponseWriter, r *http.Request, root fs.FS) {
	data, err := fs.ReadFile(root, "index.html")
	if err != nil {
		http.Error(w, "frontend_unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(data)
}

const notBuilt = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Unimi</title></head><body style="font-family:system-ui;max-width:40rem;margin:4rem auto;padding:0 1rem">
<h1>Unimi</h1><p>本二进制未打包前端。请先运行 <code>pnpm -C web install &amp;&amp; pnpm -C web build</code>，再重新编译。</p>
<p>开发时可运行 <code>pnpm -C web dev</code>，它会把 <code>/api</code>、<code>/mcp</code>、<code>/oauth</code>、<code>/setup</code> 转发到客户端面。</p>
</body></html>`
