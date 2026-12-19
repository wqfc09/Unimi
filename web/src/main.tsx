import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { RouterProvider } from "react-router";
import { router } from "./app/routes";
import { TransportError } from "./api/client";
import "./index.css";

const theme = window.matchMedia("(prefers-color-scheme: dark)");
const syncTheme = () => document.documentElement.classList.toggle("dark", theme.matches);
syncTheme();
theme.addEventListener("change", syncTheme);

const queries = new QueryClient({
  defaultOptions: {
    queries: {
      // 未登录不重试；其余错误重试一次。数据新鲜度靠事件流失效，不靠轮询。
      retry: (count, error) => !(error instanceof TransportError && error.loginRequired) && count < 1,
      staleTime: 30_000,
      refetchOnWindowFocus: false,
    },
    // 写操作永不自动重试（0096：unknown 不重发，先查原操作）。
    mutations: { retry: false },
  },
});

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <QueryClientProvider client={queries}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  </StrictMode>,
);
