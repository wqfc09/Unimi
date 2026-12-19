import type { OpError, OpRequest, OpResult, Session } from "./contract";

// 传输或认证层面的失败（HTTP 非 200）。操作本身的错误在 OpResult.error 里，不抛出。
export class TransportError extends Error {
  readonly status: number;
  readonly detail?: OpError;
  constructor(status: number, detail?: OpError) {
    super(detail?.message ?? `HTTP ${status}`);
    this.status = status;
    this.detail = detail;
  }
  get loginRequired(): boolean {
    return this.status === 401;
  }
}

async function readResult<T>(response: Response): Promise<OpResult<T>> {
  let body: OpResult<T> | undefined;
  try {
    body = (await response.json()) as OpResult<T>;
  } catch {
    body = undefined;
  }
  if (!response.ok) throw new TransportError(response.status, body?.error);
  if (!body) throw new TransportError(response.status);
  return body;
}

/** 调用一个操作，返回完整 op.Result；成功与否看 result.error。 */
export async function invoke<T = unknown>(request: OpRequest, signal?: AbortSignal): Promise<OpResult<T>> {
  const response = await fetch("/api/invoke", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(request),
    signal,
  });
  return readResult<T>(response);
}

/** 读操作的便捷形式：error 非空时抛出 OpFailure，交给 TanStack Query 的错误状态。 */
export class OpFailure extends Error {
  readonly result: OpResult;
  constructor(result: OpResult) {
    super(result.error?.message ?? "操作失败");
    this.result = result;
  }
}

export async function read<T>(name: string, args: unknown = {}, signal?: AbortSignal): Promise<T> {
  const result = await invoke<T>({ name, args }, signal);
  if (result.error) throw new OpFailure(result);
  return result.data as T;
}

/** 每次用户动作生成一次幂等键；重试沿用同一个键（frontend-design-plan 4.1）。 */
export function idempotencyKey(): string {
  return `web-${crypto.randomUUID()}`;
}

export async function fetchSession(signal?: AbortSignal): Promise<Session> {
  const response = await fetch("/api/session", { credentials: "same-origin", signal });
  const result = await readResult<Session>(response);
  return result.data as Session;
}

export async function logout(): Promise<void> {
  await fetch("/api/logout", { method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: "{}" });
}

export interface OAuthGrant {
  id: string;
  client_label: string;
  created_at: number;
  expires_at: number;
}

export async function listOAuthGrants(signal?: AbortSignal): Promise<OAuthGrant[]> {
  const response = await fetch("/api/oauth/grants", { credentials: "same-origin", signal });
  if (!response.ok) await readResult(response);
  const body = await response.json() as { grants?: OAuthGrant[] };
  if (!Array.isArray(body.grants)) throw new Error("服务器未返回授权列表。");
  return body.grants;
}

export async function revokeOAuthGrant(id: string): Promise<void> {
  const response = await fetch("/api/oauth/grants/revoke", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ id }),
  });
  if (response.status !== 204) {
    if (!response.ok) await readResult(response);
    throw new Error("服务器未确认撤销。");
  }
}
