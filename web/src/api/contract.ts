// 与 Go 契约逐字段对应（core/contract/op、errs、base）。
// 现为手写镜像；schemagen 覆盖 op.Result 后改为生成（frontend-design-plan 4.1）。
// 操作的输入类型已由 schemagen 生成在 schema/types.ts。

export type ErrorCode =
  | "invalid_input"
  | "not_found"
  | "permission_denied"
  | "conflict"
  | "precondition"
  | "unavailable"
  | "timeout"
  | "unknown_outcome"
  | "cancelled"
  | "internal";

export type SideEffect = "none" | "possible" | "applied" | string;

export interface Suggestion {
  op: string;
  args?: Record<string, unknown>;
  why: string;
}

export interface OpError {
  code: ErrorCode;
  message: string;
  reason: string;
  op: string;
  target: string;
  retryable: boolean;
  side_effect: SideEffect;
  details: Record<string, unknown> | null;
  next_actions: Suggestion[] | null;
}

export interface Hint {
  skill: string;
  message: string;
}

export interface InboxSummary {
  unread: number;
  urgent?: { id: string; summary: string };
}

export interface OpRequest {
  name: string;
  args?: unknown;
  idempotency_key?: string;
  if_version?: number;
  deadline?: string;
}

export interface OpResult<T = unknown> {
  op: string;
  data?: T;
  error?: OpError;
  next_actions?: Suggestion[];
  hints?: Hint[];
  inbox?: InboxSummary;
}

// core/work 的状态。
export type WorkState =
  | "accepted"
  | "preparing"
  | "waiting_approval"
  | "running"
  | "cancel_requested"
  | "succeeded"
  | "failed"
  | "cancelled"
  | "unknown";

// contract/stream.Event：只说明“什么变了”。
export interface StreamEvent {
  cursor: string;
  type: string;
  node?: string;
  resource?: string;
  resource_version?: string;
  op?: string;
}

export interface Session {
  node: string;
  principal: string;
  client: string;
  label: string;
  owner: boolean;
  read_only: boolean;
  expires_at: number;
}

// contract/host.Capability：按钮是否可用由后端决定，前端不重算（4.3）。
export interface Capability {
  name: string;
  ready: boolean;
  reason?: string;
  fix?: Suggestion;
}

export interface WorkRecord {
  id: string;
  op: string;
  name: string;
  plugin: string;
  workspace?: string;
  state: WorkState;
  stage?: string;
  progress?: { done?: number; total?: number };
  created_at: string;
  updated_at: string;
}

export interface Overview {
  node: string;
  principal: string;
  profile: string;
  config_version: number;
  work: WorkRecord[] | null;
  plugins: Record<string, Capability[]>;
  development: boolean;
}

// core/face：本节点的监听与路由（hub.listeners）。
export interface Listener {
  face: string;
  network: string;
  address: string;
  owner: string;
  framings: string[];
}

export interface Listeners {
  listeners: Listener[];
  routes: Record<string, { pattern: string; framing: string }[] | null>;
}
