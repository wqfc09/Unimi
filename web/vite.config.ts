import { fileURLToPath, URL } from "node:url";
import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";

// 开发时把后端路由转发到客户端面（0097 默认 127.0.0.1:17430）；可用 UNIMI_CLIENT 覆盖。
const client = process.env.UNIMI_CLIENT ?? "http://127.0.0.1:17430";
const proxied = ["/api", "/mcp", "/oauth", "/setup", "/.well-known"];

export default defineConfig({
  plugins: [react(), tailwindcss()],
  resolve: { alias: { "@": fileURLToPath(new URL("./src", import.meta.url)) } },
  build: { outDir: "build", emptyOutDir: true, sourcemap: false },
  server: {
    port: 5173,
    strictPort: true,
    // 改写 Origin/Host，使后端的同源检查在开发代理下也成立。
    proxy: Object.fromEntries(proxied.map((path) => [path, { target: client, changeOrigin: true, headers: { origin: client } }])),
  },
  test: { environment: "node" },
});
