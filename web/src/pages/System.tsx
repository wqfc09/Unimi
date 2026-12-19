import { useQuery } from "@tanstack/react-query";
import { read } from "../api/client";
import type { Listeners } from "../api/contract";
import { OAuthGrants } from "../components/OAuthGrants";
import { OpErrorView } from "../components/OpErrorView";
import { Badge } from "../components/ui/badge";

const faceName: Record<string, string> = {
  admin: "管理面",
  peer: "节点面",
  client: "客户端面",
  sandbox_control: "沙箱控制",
  model: "模型端点",
};

export function SystemPage() {
  const listeners = useQuery({ queryKey: ["op", "hub.listeners"], queryFn: ({ signal }) => read<Listeners>("hub.listeners", {}, signal) });
  return (
    <div className="space-y-6">
      <h1 className="text-[22px] font-semibold tracking-tight">系统</h1>
      <OAuthGrants />
      <section aria-labelledby="listen-heading">
        <h2 id="listen-heading" className="text-base font-semibold">入口与端口</h2>
        {listeners.isPending && <p role="status" className="mt-3 text-sm text-muted-foreground">读取入口…</p>}
        {listeners.isError && <div className="mt-3"><OpErrorView error={listeners.error} /></div>}
        {listeners.isSuccess && (
          <div className="mt-3 divide-y border-y">
            {listeners.data.listeners.map((listener) => {
              const routes = listeners.data.routes[listener.face] ?? [];
              return (
                <div key={listener.face + listener.address} className="grid gap-3 py-4 sm:grid-cols-[minmax(0,0.8fr)_minmax(0,1.2fr)]">
                  <div className="min-w-0">
                    <h3 className="font-medium">{faceName[listener.face] ?? listener.face}</h3>
                    <p className="mt-1 font-mono text-sm break-all text-muted-foreground">{listener.address}</p>
                  </div>
                  {routes.length > 0 && (
                    <ul className="space-y-1.5 text-sm">
                      {routes.map((route) => (
                        <li key={route.pattern} className="flex flex-wrap items-center gap-x-3 gap-y-1">
                          <span className="font-mono break-all">{route.pattern}</span>
                          <Badge variant="secondary" className="font-mono">{route.framing}</Badge>
                        </li>
                      ))}
                    </ul>
                  )}
                </div>
              );
            })}
          </div>
        )}
      </section>
    </div>
  );
}
