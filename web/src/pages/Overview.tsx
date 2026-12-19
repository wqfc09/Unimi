import { useQuery } from "@tanstack/react-query";
import { ArrowUpRight, Activity } from "lucide-react";
import { Link } from "react-router";
import { read } from "../api/client";
import type { Overview } from "../api/contract";
import { OpErrorView } from "../components/OpErrorView";
import { ReadyBadge, StateBadge } from "../components/StateBadge";
import { Button } from "../components/ui/button";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../components/ui/table";

export function OverviewPage() {
  const overview = useQuery({ queryKey: ["op", "hub.overview"], queryFn: ({ signal }) => read<Overview>("hub.overview", {}, signal) });
  if (overview.isPending) return <p role="status" className="text-muted-foreground">读取节点状态…</p>;
  if (overview.isError) return <OpErrorView error={overview.error} />;
  const data = overview.data;
  const work = data.work ?? [];
  const plugins = Object.entries(data.plugins ?? {}).sort(([a], [b]) => a.localeCompare(b));
  return (
    <div className="space-y-9 lg:space-y-11">
      <header className="flex flex-wrap items-end justify-between gap-4 border-b pb-6 lg:pb-8">
        <div className="min-w-0">
          <h1 className="text-[22px] font-semibold tracking-tight">概览</h1>
          <p className="mt-2 font-mono text-sm break-all text-muted-foreground">{data.node}</p>
        </div>
        <dl className="flex flex-wrap gap-x-6 gap-y-2 text-sm">
          <div><dt className="text-xs text-muted-foreground">节点类型</dt><dd className="mt-1 font-mono">{data.profile}</dd></div>
          <div><dt className="text-xs text-muted-foreground">配置版本</dt><dd className="mt-1 font-mono">{data.config_version}</dd></div>
        </dl>
      </header>

      <section aria-labelledby="work-heading">
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
          <h2 id="work-heading" className="text-base font-semibold">进行中的任务</h2>
          <Button variant="outline" asChild><Link to="/work">按编号查询<ArrowUpRight aria-hidden="true" /></Link></Button>
        </div>
        {work.length === 0 ? (
          <div className="flex min-h-28 items-center gap-3 rounded-lg border bg-background px-5 text-sm text-muted-foreground">
            <Activity size={18} aria-hidden="true" />暂无进行中的任务
          </div>
        ) : (
          <div className="border-y">
            <Table aria-labelledby="work-heading">
              <TableHeader className="bg-background">
                <TableRow className="hover:bg-background">
                  <TableHead scope="col" className="pl-4 text-muted-foreground">操作</TableHead>
                  <TableHead scope="col" className="text-muted-foreground">状态</TableHead>
                  <TableHead scope="col" className="hidden text-muted-foreground sm:table-cell">工作区</TableHead>
                  <TableHead scope="col" className="hidden pr-4 text-right text-muted-foreground lg:table-cell">更新时间</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {work.map((item) => (
                  <TableRow key={item.id}>
                    <TableCell className="py-2.5 pl-4 whitespace-normal">
                      <Link to={`/work?work=${encodeURIComponent(item.id)}`} className="font-mono break-all underline-offset-4 hover:text-primary hover:underline">{item.name}</Link>
                      <span className="mt-1 block font-mono text-xs text-muted-foreground sm:hidden">{item.workspace ?? "—"}</span>
                      <time dateTime={item.updated_at} className="mt-1 block text-xs text-muted-foreground lg:hidden">{new Date(item.updated_at).toLocaleString()}</time>
                    </TableCell>
                    <TableCell><StateBadge state={item.state} /></TableCell>
                    <TableCell className="hidden font-mono whitespace-normal break-all text-muted-foreground sm:table-cell">{item.workspace ?? "—"}</TableCell>
                    <TableCell className="hidden pr-4 text-right text-muted-foreground lg:table-cell"><time dateTime={item.updated_at}>{new Date(item.updated_at).toLocaleString()}</time></TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
      </section>

      <section aria-labelledby="plugins-heading">
        <h2 id="plugins-heading" className="mb-3 text-base font-semibold">插件能力</h2>
        {plugins.length === 0 ? (
          <p className="border-y py-5 text-sm text-muted-foreground">本节点尚未启用插件。</p>
        ) : (
          <div className="divide-y border-y">
            {plugins.map(([id, capabilities]) => (
              <div key={id} className="grid gap-2 py-3 sm:grid-cols-[minmax(7rem,11rem)_minmax(0,1fr)]">
                <span className="font-mono text-sm break-all">{id}</span>
                <ul className="space-y-2">
                  {capabilities.length === 0 && <li className="text-sm text-muted-foreground">未声明能力</li>}
                  {capabilities.map((capability) => (
                    <li key={capability.name} className="flex flex-wrap items-baseline gap-x-3 gap-y-1 text-sm">
                      <span className="break-all">{capability.name}</span>
                      <ReadyBadge ready={capability.ready} />
                      {!capability.ready && capability.reason && <span className="break-all text-muted-foreground">{capability.reason}</span>}
                    </li>
                  ))}
                </ul>
              </div>
            ))}
          </div>
        )}
      </section>
    </div>
  );
}
