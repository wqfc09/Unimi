import { useState } from "react";
import { useInfiniteQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router";
import { OpFailure, read } from "../api/client";
import { createActionInvoker } from "../api/operations";
import { OpErrorView } from "../components/OpErrorView";
import { Button } from "../components/ui/button";

interface InboxMessage {
  id: string;
  kind: string;
  body: { event_type?: string; workspace?: string; summary?: string; title?: string; work?: string };
  thread_ref: string | null;
  created_at: number;
}

const messageLabel: Record<string, string> = {
  decision_request: "决策请求",
  "agent.request.opened": "Agent 请求回应",
  "agent.request.resolved": "Agent 请求已处理",
  "agent.thread.completed": "线程已完成",
  "agent.thread.changed": "线程状态更新",
  "agent.turn.changed": "回合状态更新",
  "agent.item.added": "线程有新内容",
};

export function InboxPage() {
  const inbox = useInfiniteQuery({
    queryKey: ["op", "inbox.list"],
    queryFn: ({ pageParam, signal }) => read<{ messages: InboxMessage[]; next_cursor?: string }>("inbox.list", { limit: 30, before: pageParam }, signal),
    initialPageParam: "",
    getNextPageParam: (page) => page.next_cursor,
  });
  const messages = inbox.data?.pages.flatMap((page) => page.messages) ?? [];

  return (
    <section className="space-y-5" aria-labelledby="inbox-heading">
      <h1 id="inbox-heading" className="text-[22px] font-semibold tracking-tight">待办</h1>
      {inbox.isPending && <p role="status" className="text-sm text-muted-foreground">读取待办…</p>}
      {inbox.isError && <OpErrorView error={inbox.error} />}
      {inbox.isSuccess && messages.length === 0 && <p className="border-y py-5 text-sm text-muted-foreground">暂无待处理消息。</p>}
      {messages.length > 0 && <ul className="divide-y border-y">{messages.map((message) => <InboxRow key={message.id} message={message} />)}</ul>}
      {inbox.hasNextPage && <Button type="button" variant="outline" onClick={() => void inbox.fetchNextPage()} disabled={inbox.isFetchingNextPage}>加载更多</Button>}
    </section>
  );
}

function InboxRow({ message }: { message: InboxMessage }) {
  const queries = useQueryClient();
  const [action] = useState(createActionInvoker);
  const acknowledgment = useMutation({
    mutationFn: async () => {
      const result = await action("inbox.ack", { message: message.id }, "write");
      if (result.error) throw new OpFailure(result);
    },
    onSuccess: () => queries.invalidateQueries({ queryKey: ["op", "inbox.list"] }),
  });
  const label = messageLabel[message.body.event_type ?? message.kind] ?? message.kind;
  const workbenchLink = message.thread_ref && message.body.workspace
    ? `/workbench?${new URLSearchParams({ workspace: message.body.workspace, thread: message.thread_ref })}`
    : "";
  const unknown = acknowledgment.error instanceof OpFailure && acknowledgment.error.result.error?.code === "unknown_outcome";

  return (
    <li className="py-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0">
          <h2 className="font-medium break-words">{label}</h2>
          {(message.body.summary ?? message.body.title) && <p className="mt-1 text-sm break-words">{message.body.summary ?? message.body.title}</p>}
          <p className="mt-1 text-xs text-muted-foreground">{new Date(message.created_at).toLocaleString()}</p>
        </div>
        <div className="flex flex-wrap gap-2">
          {workbenchLink && <Button variant="ghost" asChild><Link to={workbenchLink}>查看线程</Link></Button>}
          <Button type="button" variant="outline" disabled={acknowledgment.isPending || unknown} onClick={() => acknowledgment.mutate()}>{acknowledgment.isPending ? "正在确认…" : "标为已处理"}</Button>
        </div>
      </div>
      {acknowledgment.error && <div className="mt-3"><OpErrorView error={acknowledgment.error} /></div>}
    </li>
  );
}
