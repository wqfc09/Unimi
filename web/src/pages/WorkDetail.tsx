import { useState, type FormEvent } from "react";
import { useQuery } from "@tanstack/react-query";
import { Search } from "lucide-react";
import { useSearchParams } from "react-router";
import { invoke, OpFailure, read } from "../api/client";
import type { OpResult, WorkRecord } from "../api/contract";
import { OpErrorView } from "../components/OpErrorView";
import { StateBadge } from "../components/StateBadge";
import { Button } from "../components/ui/button";
import { Input } from "../components/ui/input";

export function WorkDetailPage() {
  const [search, setSearch] = useSearchParams();
  const work = search.get("work");
  const op = search.get("op");
  const reference = work ?? op ?? "";
  return (
    <div className="space-y-6">
      <h1 className="text-[22px] font-semibold tracking-tight">任务查询</h1>
      <LookupForm key={reference} reference={reference} onLookup={(value) => setSearch(value.startsWith("op_") ? { op: value } : { work: value })} />
      {work ? <WorkPanel workId={work} /> : op && <OperationStatus op={op} />}
    </div>
  );
}

function LookupForm({ reference, onLookup }: { reference: string; onLookup: (value: string) => void }) {
  const [input, setInput] = useState(reference);
  function submit(event: FormEvent) {
    event.preventDefault();
    if (input.trim()) onLookup(input.trim());
  }
  return (
    <form onSubmit={submit} className="max-w-[42rem]">
      <label htmlFor="work-reference" className="text-sm font-medium">任务或操作编号</label>
      <div className="mt-1.5 flex gap-2">
        <Input id="work-reference" required value={input} onChange={(event) => setInput(event.target.value)} placeholder="w_… / op_…" className="h-11 min-w-0 flex-1 font-mono" />
        <Button type="submit" className="h-11"><Search aria-hidden="true" />查询</Button>
      </div>
    </form>
  );
}

function WorkPanel({ workId }: { workId: string }) {
  const status = useQuery({
    queryKey: ["op", "work.status", workId],
    queryFn: ({ signal }) => invoke<WorkRecord>({ name: "work.status", args: { work: workId } }, signal),
    refetchInterval: (query) => {
      const state = query.state.data?.data?.state;
      return state && !["succeeded", "failed", "cancelled", "unknown"].includes(state) ? 5000 : false;
    },
  });
  const work = status.data?.data;
  const wait = useQuery({
    queryKey: ["op", "work.wait", workId],
    queryFn: ({ signal }) => invoke<WorkRecord>({ name: "work.wait", args: { work: workId } }, signal),
    enabled: !!work && !["succeeded", "failed", "cancelled", "unknown"].includes(work.state),
    staleTime: 5000,
  });
  if (status.isPending) return <p role="status" className="text-sm text-muted-foreground">读取任务状态…</p>;
  if (status.isError) return <OpErrorView error={status.error} />;
  if (status.data?.error?.code === "unknown_outcome") return <UnknownNotice result={status.data} />;
  if (status.data?.error) return <OpErrorView error={new OpFailure(status.data)} />;
  if (!work) return null;
  return (
    <div className="space-y-6">
      <section className="border-y py-5">
        <div className="flex flex-wrap items-center gap-3">
          <h2 className="font-mono font-semibold break-all">{work.name}</h2>
          <StateBadge state={work.state} />
        </div>
        <dl className="mt-4 grid grid-cols-[auto_minmax(0,1fr)] gap-x-5 gap-y-2 text-sm">
          <dt className="text-muted-foreground">任务编号</dt><dd className="font-mono break-all">{workId}</dd>
          <dt className="text-muted-foreground">阶段</dt><dd>{work.stage ?? "—"}</dd>
          <dt className="text-muted-foreground">进度</dt><dd>{work.progress ? `${work.progress.done ?? 0}/${work.progress.total ?? "?"}` : "—"}</dd>
        </dl>
        {work.state === "unknown" && <UnknownNotice result={status.data} />}
        {wait.isError && <div className="mt-4"><OpErrorView error={wait.error} /></div>}
        {wait.data?.error?.code === "unknown_outcome" && <UnknownNotice result={wait.data} />}
        {wait.data?.error && wait.data.error.code !== "unknown_outcome" && <div className="mt-4"><OpErrorView error={new OpFailure(wait.data)} /></div>}
      </section>
      {work.op && <OperationStatus op={work.op} />}
    </div>
  );
}

function OperationStatus({ op }: { op: string }) {
  const status = useQuery({
    queryKey: ["op", "op.status", op],
    queryFn: ({ signal }) => read<{ name: string; code?: string; reason?: string; started_at: number; ended_at?: number }>("op.status", { op }, signal),
  });
  return (
    <section aria-labelledby="operation-record" className="min-w-0">
      <h2 id="operation-record" className="text-base font-semibold">操作记录</h2>
      <p className="mt-1 font-mono text-xs break-all text-muted-foreground">{op}</p>
      {status.isPending && <p role="status" className="mt-2 text-sm text-muted-foreground">读取操作记录…</p>}
      {status.isError && <div className="mt-3"><OpErrorView error={status.error} /></div>}
      {status.isSuccess && (
        <dl className="mt-3 grid grid-cols-[auto_minmax(0,1fr)] gap-x-5 gap-y-2 border-y py-4 text-sm">
          <dt className="text-muted-foreground">操作</dt><dd className="font-mono break-all">{status.data.name}</dd>
          <dt className="text-muted-foreground">状态</dt><dd>{status.data.code ?? (status.data.ended_at ? "已结束" : "进行中")}</dd>
          {status.data.reason && <><dt className="text-muted-foreground">原因</dt><dd className="break-all">{status.data.reason}</dd></>}
          <dt className="text-muted-foreground">开始时间</dt><dd>{new Date(status.data.started_at).toLocaleString()}</dd>
        </dl>
      )}
    </section>
  );
}

function UnknownNotice({ result }: { result?: OpResult }) {
  return <p role="status" className="mt-4 border-l-2 border-wait pl-3 text-sm text-wait">等待对账。{result?.error?.message ?? "请稍后重新查询任务状态。"}</p>;
}
