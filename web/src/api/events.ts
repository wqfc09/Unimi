import type { QueryClient } from "@tanstack/react-query";
import type { StreamEvent } from "./contract";

// 每个标签页只开一条事件流（0097 决定 6）。事件只说明“什么变了”：
// 收到后使查询缓存失效、重新读取，不在浏览器里推算状态。

export type LinkState = "connecting" | "live" | "reconnecting" | "closed";

export interface LinkSnapshot {
  state: LinkState;
  cursor: string;
  lastChangeAt: number;
  changes: number;
}

type Listener = () => void;

export class EventLink {
  private source?: EventSource;
  private snapshot: LinkSnapshot = { state: "closed", cursor: "", lastChangeAt: 0, changes: 0 };
  private listeners = new Set<Listener>();
  private retry?: ReturnType<typeof setTimeout>;
  private flush?: ReturnType<typeof setTimeout>;
  private readonly queries: QueryClient;
  private readonly url: string;
  private readonly onClosed: () => void;

  constructor(queries: QueryClient, onClosed: () => void, url = "/api/events") {
    this.queries = queries;
    this.onClosed = onClosed;
    this.url = url;
  }

  subscribe = (listener: Listener): (() => void) => {
    this.listeners.add(listener);
    return () => this.listeners.delete(listener);
  };

  getSnapshot = (): LinkSnapshot => this.snapshot;

  private set(patch: Partial<LinkSnapshot>) {
    this.snapshot = { ...this.snapshot, ...patch };
    this.listeners.forEach((listener) => listener());
  }

  start() {
    if (this.source) return;
    this.set({ state: this.snapshot.cursor ? "reconnecting" : "connecting" });
    // 新建的 EventSource 不会自动带 Last-Event-ID，用查询参数补上（后端两者都认）。
    const url = this.snapshot.cursor ? `${this.url}?last_event_id=${encodeURIComponent(this.snapshot.cursor)}` : this.url;
    const source = new EventSource(url, { withCredentials: true });
    this.source = source;
    source.addEventListener("stream.ready", (event) => {
      this.set({ state: "live", cursor: (event as MessageEvent).lastEventId });
    });
    source.addEventListener("stream.reset", (event) => {
      // 游标失效：重新读取当前页面全部数据。
      this.set({ state: "live", cursor: (event as MessageEvent).lastEventId });
      void this.queries.invalidateQueries();
    });
    source.onmessage = (event) => {
      const change = JSON.parse(event.data) as StreamEvent;
      this.set({ cursor: change.cursor || event.lastEventId, lastChangeAt: Date.now(), changes: this.snapshot.changes + 1 });
      this.scheduleInvalidate();
    };
    source.onerror = () => {
      if (source.readyState === EventSource.CONNECTING) {
        this.set({ state: "reconnecting" });
        return;
      }
      // 非 200（如 401）时浏览器不再重试：关闭后交给会话检查，再按退避重连。
      source.close();
      this.source = undefined;
      this.set({ state: "closed" });
      this.onClosed();
      this.retry = setTimeout(() => this.start(), 5000);
    };
  }

  stop() {
    clearTimeout(this.retry);
    clearTimeout(this.flush);
    this.source?.close();
    this.source = undefined;
    this.set({ state: "closed" });
  }

  // 同一批变化合并成一次失效，避免连续事件引发重复读取。
  private scheduleInvalidate() {
    if (this.flush) return;
    this.flush = setTimeout(() => {
      this.flush = undefined;
      void this.queries.invalidateQueries();
    }, 250);
  }
}
