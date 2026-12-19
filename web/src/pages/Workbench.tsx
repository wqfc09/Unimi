import { useState, type FormEvent } from "react";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useSearchParams } from "react-router";
import { ArrowUpRight, MessageSquare, Send, Square } from "lucide-react";
import { OpFailure, read } from "../api/client";
import { createActionInvoker } from "../api/operations";
import { OpErrorView } from "../components/OpErrorView";
import { WorkspaceLookup } from "../components/WorkspaceLookup";
import { Badge } from "../components/ui/badge";
import { Button, PageHeader, Input, Textarea } from "@suite-ui/react";

interface ThreadRequest {
  id: string;
  kind: string;
  title: string;
  state: string;
  options: Array<{ id: string; label: string }>;
}
interface Thread {
  id: string;
  identity: string;
  workspace: string;
  instance: string;
  state: string;
  work?: string;
  compute_mode?: string;
  compute_node?: string;
  storage_node?: string;
  requests: ThreadRequest[];
  turns: Array<{ id: string; ordinal: number; state: string; failure_message?: string }>;
}
interface Item {
  id: string;
  kind: string;
  status: string | null;
  turn_ordinal: number;
  data: { text?: string; data?: { title?: string; toolName?: string } };
}

const stateLabel: Record<string, string> = {
  booting: "启动中", preparing: "准备中", starting: "启动中", idle: "空闲", waiting: "等待中",
  running: "运行中", queued: "已排队", stopping: "正在停止", interrupt_requested: "已请求停止",
  interrupted: "已停止", completing: "正在收尾", ended: "已结束", completed: "已完成",
  done: "已完成", failed: "失败", broken: "需要检查", packed: "已打包", unknown: "等待对账", not_resumable: "无法恢复",
};
const itemLabel: Record<string, string> = {
  message: "消息", user_message: "你", assistant_message: "Agent", tool_call: "工具调用", command: "命令", file_change: "文件改动", plan: "计划",
};

export function WorkbenchPage() {
  const [search, setSearch] = useSearchParams();
  const workspace = search.get("workspace") ?? "";
  const thread = search.get("thread") ?? "";
  return (
    <div className="space-y-6">
      <PageHeader title="工作台" />
      <WorkspaceLookup key={workspace} workspace={workspace} onLookup={(value) => setSearch({ workspace: value })} />
      {workspace && <WorkspaceThreads key={workspace} workspace={workspace} thread={thread} onSelect={(value) => setSearch({ workspace, thread: value })} />}
    </div>
  );
}

function WorkspaceThreads({ workspace, thread, onSelect }: { workspace: string; thread: string; onSelect: (thread: string) => void }) {
  const catalog = useQuery({
    queryKey: ["op", "agent.thread.list", workspace],
    queryFn: ({ signal }) => read<{ threads: Thread[] | null }>("agent.thread.list", { workspace }, signal),
  });
  return (
    <div className="min-w-0 border-y lg:grid lg:grid-cols-[minmax(12rem,0.75fr)_minmax(0,2fr)]">
      <aside aria-label="线程列表" className="min-w-0 py-4 lg:pr-4">
        <h2 className="mb-3 text-base font-semibold">线程</h2>
        {catalog.isPending && <p role="status" className="text-sm text-muted-foreground">读取线程…</p>}
        {catalog.isError && <OpErrorView error={catalog.error} />}
        {catalog.isSuccess && (
          <>
            {(catalog.data.threads?.length ?? 0) === 0 && <p className="text-sm text-muted-foreground">此工作区暂无线程。</p>}
            <ul className="max-h-48 space-y-1 overflow-y-auto lg:max-h-[34rem]">
              {(catalog.data.threads ?? []).map((item) => (
                <li key={item.id}>
                  <button type="button" aria-pressed={thread === item.id} onClick={() => onSelect(item.id)} className="w-full rounded-md border border-transparent px-2 py-2 text-left hover:bg-muted focus-visible:outline-offset-[-2px] aria-pressed:bg-rail-active">
                    <span className="block truncate text-sm font-medium" title={item.identity}>{item.identity}</span>
                    <span className="block truncate font-mono text-xs text-muted-foreground" title={item.id}>{item.id}</span>
                    <span className="mt-1 block text-xs text-muted-foreground">{stateLabel[item.state] ?? item.state}</span>
                  </button>
                </li>
              ))}
            </ul>
            <NewThread workspace={workspace} />
          </>
        )}
      </aside>
      {thread ? <ThreadPanel key={thread} thread={thread} /> : catalog.isSuccess && (
        <div className="flex min-h-24 items-center gap-3 border-t py-4 text-sm text-muted-foreground lg:border-t-0 lg:border-l lg:px-6">
          <MessageSquare size={17} aria-hidden="true" />选择一个线程
        </div>
      )}
    </div>
  );
}

function NewThread({ workspace }: { workspace: string }) {
  const queries = useQueryClient();
  const [identity, setIdentity] = useState("");
  const [task, setTask] = useState("");
  const [action] = useState(createActionInvoker);
  const mutation = useMutation({
    mutationFn: async () => {
      const { session } = await read<{ session: { id: string } }>("session.start", { workspace });
      const args = { identity: identity.trim(), task: task.trim(), session: session.id };
      const launch = await action<{ work: string }>("agent.thread.start", args, "exec");
      if (launch.error) throw new OpFailure(launch);
      return launch.data?.work;
    },
    onSuccess: () => queries.invalidateQueries({ queryKey: ["op", "agent.thread.list", workspace] }),
  });
  const unknown = mutation.error instanceof OpFailure && mutation.error.result.error?.code === "unknown_outcome";

  return (
    <details className="mt-4 border-t pt-3">
      <summary className="cursor-pointer rounded-sm text-sm font-medium text-primary">启动线程</summary>
      <form className="mt-3 space-y-3" onSubmit={(event) => { event.preventDefault(); if (!mutation.isPending && !unknown && identity.trim() && task.trim()) mutation.mutate(); }}>
        <label className="block text-sm">已登记 Agent 身份<Input required value={identity} onChange={(event) => setIdentity(event.target.value)} className="mt-1 font-mono" /></label>
        <label className="block text-sm">任务<Textarea required value={task} onChange={(event) => setTask(event.target.value)} className="mt-1" /></label>
        <Button variant="primary" type="submit" disabled={mutation.isPending || unknown}>{mutation.isPending ? "正在启动…" : "启动"}</Button>
        {mutation.data && <Link to={`/work?work=${encodeURIComponent(mutation.data)}`} className="block text-sm text-primary underline">查看启动任务</Link>}
        {mutation.error && <OpErrorView error={mutation.error} />}
      </form>
    </details>
  );
}

function ThreadPanel({ thread }: { thread: string }) {
  const detail = useQuery({
    queryKey: ["op", "agent.thread.get", thread],
    queryFn: ({ signal }) => read<Thread>("agent.thread.get", { thread }, signal),
  });
  const history = useInfiniteQuery({
    queryKey: ["op", "agent.item.list", thread],
    queryFn: ({ pageParam, signal }) => read<{ items: Item[]; next_cursor?: string }>("agent.item.list", { thread, limit: 40, cursor: pageParam }, signal),
    initialPageParam: "",
    getNextPageParam: (page) => page.next_cursor,
  });

  return (
    <section className="min-w-0 space-y-5 border-t py-4 lg:border-t-0 lg:border-l lg:px-6" aria-labelledby="thread-heading">
      <header className="flex flex-wrap items-center gap-2">
        <h2 id="thread-heading" className="font-mono text-base font-semibold break-all">{thread}</h2>
        {detail.data && <Badge variant="secondary">{stateLabel[detail.data.state] ?? detail.data.state}</Badge>}
      </header>
      {detail.isError && <OpErrorView error={detail.error} />}
      {detail.data && (
        <details className="border-b pb-3">
          <summary className="cursor-pointer rounded-sm text-sm font-medium">执行环境</summary>
          <dl className="mt-3 grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1 text-sm">
            <dt className="text-muted-foreground">运行实例</dt><dd className="font-mono break-all">{detail.data.instance}</dd>
            <dt className="text-muted-foreground">执行模式</dt><dd>{detail.data.compute_mode ?? "—"}</dd>
            <dt className="text-muted-foreground">计算节点</dt><dd className="font-mono break-all">{detail.data.compute_node ?? "—"}</dd>
            <dt className="text-muted-foreground">存储节点</dt><dd className="font-mono break-all">{detail.data.storage_node ?? "—"}</dd>
          </dl>
          <div className="mt-3 flex flex-wrap gap-2">
            <Button variant="outline" className="min-h-11 sm:min-h-9" asChild><Link to={`/storage?workspace=${encodeURIComponent(detail.data.workspace)}`}>查看快照<ArrowUpRight size={15} aria-hidden="true" /></Link></Button>
            {detail.data.work && <Button variant="outline" className="min-h-11 sm:min-h-9" asChild><Link to={`/work?work=${encodeURIComponent(detail.data.work)}`}>查看任务<ArrowUpRight size={15} aria-hidden="true" /></Link></Button>}
          </div>
        </details>
      )}
      {history.isPending && <p role="status" className="text-sm text-muted-foreground">读取对话…</p>}
      {history.isError && <OpErrorView error={history.error} />}
      {history.isSuccess && history.data.pages[0]?.items.length === 0 && <p className="text-sm text-muted-foreground">暂无对话内容。</p>}
      {history.data && (
        <ol className="divide-y">
          {history.data.pages.flatMap((page) => page.items).map((item) => (
            <li key={item.id} className="py-3 text-sm">
              <p className="font-medium">{item.data.data?.title ?? item.data.data?.toolName ?? itemLabel[item.kind] ?? item.kind}</p>
              {item.data.text && <p className="mt-1 leading-6 break-words whitespace-pre-wrap">{item.data.text}</p>}
              {item.status && <p className="mt-1 text-xs text-muted-foreground">{stateLabel[item.status] ?? item.status}</p>}
            </li>
          ))}
        </ol>
      )}
      {history.hasNextPage && <Button type="button" variant="outline" onClick={() => void history.fetchNextPage()} disabled={history.isFetchingNextPage}>加载后续消息</Button>}
      {detail.data?.turns.some((turn) => turn.state === "queued" || turn.failure_message) && (
        <ul aria-label="回合状态" className="space-y-1 text-sm text-muted-foreground">
          {detail.data.turns.filter((turn) => turn.state === "queued" || turn.failure_message).map((turn) => <li key={turn.id}>回合 {turn.ordinal} · {stateLabel[turn.state] ?? turn.state}{turn.failure_message && ` · ${turn.failure_message}`}</li>)}
        </ul>
      )}
      {detail.data?.requests.map((request) => <RequestPanel key={request.id} request={request} thread={thread} />)}
      {detail.data && <><TurnComposer thread={detail.data} /><FinishThread thread={detail.data} /></>}
    </section>
  );
}

function TurnComposer({ thread }: { thread: Thread }) {
  const queries = useQueryClient();
  const [message, setMessage] = useState("");
  const [action] = useState(createActionInvoker);
  const mutation = useMutation({
    mutationFn: async (command: "start" | "steer" | "interrupt") => {
      const args = command === "interrupt" ? { thread: thread.id } : { thread: thread.id, message: message.trim() };
      const result = await action<{ state: string }>(`agent.turn.${command}`, args, command === "interrupt" ? "write" : "exec");
      if (result.error) throw new OpFailure(result);
      if (command !== "interrupt") setMessage("");
      return result.data?.state;
    },
    onSuccess: () => Promise.all([
      queries.invalidateQueries({ queryKey: ["op", "agent.thread.get", thread.id] }),
      queries.invalidateQueries({ queryKey: ["op", "agent.item.list", thread.id] }),
    ]),
  });
  const unknown = mutation.error instanceof OpFailure && mutation.error.result.error?.code === "unknown_outcome";
  const inactive = mutation.isPending || unknown;
  return (
    <form className="space-y-3 border-t pt-4" onSubmit={(event: FormEvent) => { event.preventDefault(); if (message.trim() && !inactive) mutation.mutate("start"); }}>
      <label htmlFor="thread-message" className="text-sm font-medium">给 Agent 发消息</label>
      <Textarea id="thread-message" value={message} onChange={(event) => setMessage(event.target.value)} className="mt-1.5 min-h-24" />
      <div className="flex flex-wrap gap-2">
        <Button variant="primary" type="submit" disabled={!message.trim() || inactive}><Send size={16} aria-hidden="true" />发送</Button>
        <Button type="button" variant="outline" disabled={!message.trim() || inactive} onClick={() => mutation.mutate("steer")}>插话或排队</Button>
        <Button type="button" variant="ghost" disabled={inactive} onClick={() => mutation.mutate("interrupt")}><Square size={15} aria-hidden="true" />请求停止</Button>
      </div>
      {mutation.data && <p role="status" className="text-sm text-muted-foreground">{stateLabel[mutation.data] ?? mutation.data}</p>}
      {mutation.error && <OpErrorView error={mutation.error} />}
    </form>
  );
}

function RequestPanel({ request, thread }: { request: ThreadRequest; thread: string }) {
  const queries = useQueryClient();
  const [text, setText] = useState("");
  const [action] = useState(createActionInvoker);
  const mutation = useMutation({
    mutationFn: async (option: string) => {
      const result = await action("agent.request.respond", { request: request.id, option_id: option, text: text.trim() }, "write");
      if (result.error) throw new OpFailure(result);
    },
    onSuccess: () => queries.invalidateQueries({ queryKey: ["op", "agent.thread.get", thread] }),
  });
  const locked = mutation.isPending || mutation.isSuccess || mutation.error instanceof OpFailure && mutation.error.result.error?.code === "unknown_outcome";
  return (
    <section aria-label="Agent 请求" className="border-l-2 border-wait pl-3">
      <h3 className="font-medium break-words">{request.title}</h3>
      {request.state === "open" && request.kind === "question" && (
        <div className="mt-2 flex flex-wrap gap-2">
          {request.options.length > 0 ? request.options.map((option) => (
            <Button key={option.id} type="button" variant="outline" disabled={locked} onClick={() => mutation.mutate(option.id)}>{option.label}</Button>
          )) : (
            <form className="flex w-full gap-2" onSubmit={(event) => { event.preventDefault(); if (!locked && text.trim()) mutation.mutate(""); }}>
              <Input aria-label="回答 Agent 的问题" value={text} onChange={(event) => setText(event.target.value)} />
              <Button variant="primary" type="submit" disabled={locked || !text.trim()}>回答</Button>
            </form>
          )}
        </div>
      )}
      {request.state === "open" && request.kind !== "question" && <p className="mt-1 text-sm text-muted-foreground">等待执行端审批。</p>}
      {request.state !== "open" && <p className="mt-1 text-sm text-muted-foreground">{stateLabel[request.state] ?? request.state}</p>}
      {mutation.isSuccess && <p role="status" className="mt-2 text-sm text-muted-foreground">已提交回答，等待确认。</p>}
      {mutation.error && <div className="mt-2"><OpErrorView error={mutation.error} /></div>}
    </section>
  );
}

function FinishThread({ thread }: { thread: Thread }) {
  const [handoff, setHandoff] = useState("");
  const [plan, setPlan] = useState("");
  const [action] = useState(createActionInvoker);
  const mutation = useMutation({
    mutationFn: async () => {
      const result = await action<{ work: string }>("agent.thread.complete", {
        thread: thread.id, plan: plan.trim(), handoff: handoff.trim(),
      }, "write");
      if (result.error) throw new OpFailure(result);
      return result.data?.work;
    },
  });
  const unknown = mutation.error instanceof OpFailure && mutation.error.result.error?.code === "unknown_outcome";
  return (
    <details className="border-t pt-3">
      <summary className="cursor-pointer rounded-sm text-sm font-medium">完成线程</summary>
      <form className="mt-3 max-w-lg space-y-3" onSubmit={(event) => { event.preventDefault(); if (!mutation.isPending && !unknown) mutation.mutate(); }}>
        <label className="block text-sm">交接说明<Textarea value={handoff} onChange={(event) => setHandoff(event.target.value)} className="mt-1" /></label>
        <label className="block text-sm">计划编号（可选）<Input value={plan} onChange={(event) => setPlan(event.target.value)} className="mt-1 font-mono" /></label>
        <Button type="submit" variant="outline" disabled={mutation.isPending || unknown}>{mutation.isPending ? "正在提交…" : "提交完成"}</Button>
        {mutation.data && <Link to={`/work?work=${encodeURIComponent(mutation.data)}`} className="block text-sm text-primary underline">查看收尾任务</Link>}
        {mutation.error && <OpErrorView error={mutation.error} />}
      </form>
    </details>
  );
}
