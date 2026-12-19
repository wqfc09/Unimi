import { useEffect, useMemo, useState, useSyncExternalStore } from "react";
import { NavLink, Outlet, useLocation } from "react-router";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Activity, Box, Database, Inbox, Layers, LayoutDashboard, PanelLeftClose, PanelLeftOpen, Settings2, SquareTerminal } from "lucide-react";
import { fetchSession, logout, TransportError } from "../api/client";
import { EventLink, type LinkSnapshot } from "../api/events";
import { CommandPalette } from "../components/CommandPalette";
import { ErrorBoundary } from "../components/ErrorBoundary";
import { OpErrorView } from "../components/OpErrorView";
import { Button } from "@suite-ui/react";
import { LoginPage } from "../pages/Login";
import { cn } from "../lib/cn";

const nav = [
  { to: "/", label: "概览", icon: LayoutDashboard, end: true },
  { to: "/workbench", label: "工作台", icon: Layers },
  { to: "/todo", label: "待办", icon: Inbox },
  { to: "/console", label: "操作台", icon: SquareTerminal },
  { to: "/work", label: "任务查询", icon: Activity },
  { to: "/storage", label: "存储", icon: Database },
  { to: "/system", label: "系统", icon: Settings2 },
];

export function Shell() {
  const [compact, setCompact] = useState(false);
  const [mobileOpen, setMobileOpen] = useState(false);
  const queries = useQueryClient();
  const { pathname } = useLocation();
  const session = useQuery({ queryKey: ["session"], queryFn: ({ signal }) => fetchSession(signal), staleTime: 5 * 60_000 });
  const link = useMemo(() => new EventLink(queries, () => void queries.invalidateQueries({ queryKey: ["session"] })), [queries]);
  const loggedIn = session.isSuccess;
  useEffect(() => setMobileOpen(false), [pathname]);

  useEffect(() => {
    if (!loggedIn) return;
    link.start();
    return () => link.stop();
  }, [link, loggedIn]);

  if (session.isPending) return <div role="status" className="p-8 text-muted-foreground">正在连接本节点…</div>;
  if (session.error instanceof TransportError && session.error.loginRequired) return <LoginPage />;
  if (session.isError) return <main className="mx-auto max-w-lg p-8"><OpErrorView error={session.error} /></main>;

  return (
    <div className="flex min-h-dvh flex-col">
      <a href="#main-content" className="sr-only focus:not-sr-only focus:absolute focus:z-30 focus:m-2 focus:bg-card focus:p-2">跳到内容</a>
      <ConnectionStrip toggle={<>
        <Button variant="ghost" size="icon" className="hidden size-11 md:inline-flex" aria-controls="navigation" aria-expanded={!compact}
          aria-label={compact ? "展开侧栏" : "收起侧栏"} onClick={() => setCompact(!compact)}>
          {compact ? <PanelLeftOpen size={18} /> : <PanelLeftClose size={18} />}
        </Button>
        <Button variant="ghost" size="icon" className="size-11 shrink-0 md:hidden" aria-controls="navigation" aria-expanded={mobileOpen}
          aria-label={mobileOpen ? "收起导航" : "展开导航"} onClick={() => setMobileOpen(!mobileOpen)}>
          {mobileOpen ? <PanelLeftClose size={18} /> : <PanelLeftOpen size={18} />}
        </Button>
      </>} link={link} node={session.data.node} label={session.data.label} onLogout={async () => {
        await logout();
        link.stop();
        queries.clear();
        window.location.assign("/");
      }} />
      <div className={cn("flex flex-1 flex-col md:grid", compact ? "md:grid-cols-[4rem_minmax(0,1fr)]" : "md:grid-cols-[12rem_minmax(0,1fr)] lg:grid-cols-[14rem_minmax(0,1fr)]")}>
        <nav id="navigation" aria-label="主导航" className={cn("border-b bg-rail p-2 md:block md:border-r md:border-b-0 md:py-4", !mobileOpen && "hidden")}>
          <ul className="grid grid-cols-2 gap-1 sm:grid-cols-3 md:flex md:flex-col">
            {nav.map(({ to, label, icon: Icon, end }) => (
              <li key={to} className="min-w-0">
                <NavLink
                  to={to}
                  end={end}
                  aria-label={label}
                  title={compact ? label : undefined}
                  onClick={() => setMobileOpen(false)}
                  className={({ isActive }) => cn(
                    "flex min-h-11 items-center gap-1.5 rounded-md px-2 text-sm whitespace-nowrap md:gap-2.5 md:px-3",
                    compact && "md:justify-center md:px-0",
                    isActive ? "bg-rail-active font-semibold" : "text-muted-foreground hover:bg-rail-active hover:text-foreground",
                  )}
                >
                  <Icon size={16} className="shrink-0" aria-hidden="true" />
                  <span className={compact ? "md:sr-only" : undefined}>{label}</span>
                </NavLink>
              </li>
            ))}
          </ul>
        </nav>
        <main id="main-content" tabIndex={-1} className="min-w-0 bg-card px-4 py-5 sm:px-6 lg:px-9 lg:py-7">
          <div className="mx-auto max-w-6xl">
            <ErrorBoundary key={pathname}>
              <Outlet />
            </ErrorBoundary>
          </div>
        </main>
      </div>
    </div>
  );
}

const linkText: Record<LinkSnapshot["state"], string> = {
  connecting: "正在连接",
  live: "实时连接",
  reconnecting: "正在重连",
  closed: "连接断开",
};

function ConnectionStrip({ toggle, link, node, label, onLogout }: { toggle: React.ReactNode; link: EventLink; node: string; label: string; onLogout: () => void }) {
  const snapshot = useSyncExternalStore(link.subscribe, link.getSnapshot);
  const live = snapshot.state === "live";
  return (
    <header className="flex min-h-14 min-w-0 items-center gap-1 border-b bg-card px-2 sm:gap-3 md:pr-6">
      {toggle}
      <NavLink to="/" aria-label="Unimi 概览" className="flex shrink-0 items-center gap-2.5 rounded-sm text-lg font-semibold tracking-tight">
        <span className="grid size-8 place-items-center rounded-lg bg-primary text-primary-foreground"><Box size={19} strokeWidth={1.8} aria-hidden="true" /></span>
        <span className="hidden min-[375px]:inline">Unimi</span>
      </NavLink>
      <span title={node} className="hidden min-w-0 truncate border-l sm:block pl-3 font-mono text-xs text-muted-foreground sm:pl-5">{node}</span>
      <span role="status" aria-live="polite" className={cn("ml-auto flex shrink-0 items-center gap-1.5 whitespace-nowrap text-xs font-medium sm:gap-2 sm:text-sm", live ? "text-ok" : "text-wait")}>
        <span aria-hidden="true" className={cn("size-2 rounded-full", live ? "bg-ok" : "bg-wait")} />
        {linkText[snapshot.state]}
      </span>
      <CommandPalette />
      <Button variant="ghost" type="button" onClick={onLogout} title={label} className="min-h-11 px-2 sm:px-3">退出</Button>
    </header>
  );
}
