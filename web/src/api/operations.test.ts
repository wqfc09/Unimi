import { afterEach, describe, expect, it, vi } from "vitest";
import { createActionInvoker, isUnknownOutcome, isWriteOperation, operationDefinitions } from "./operations";

afterEach(() => vi.unstubAllGlobals());

describe("operation console adapter", () => {
  it("reuses one idempotency key when a write is clicked twice", async () => {
    const requests: Request[] = [];
    vi.stubGlobal("fetch", vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      requests.push(new Request("http://unimi.test/api/invoke", init));
      return new Response(JSON.stringify({ op: "config.reload", data: { ok: true } }), { status: 200, headers: { "content-type": "application/json" } });
    }));
    const invokeAction = createActionInvoker();
    await invokeAction("config.reload", {});
    await invokeAction("config.reload", {});
    const first = JSON.parse(await requests[0]!.text()) as { idempotency_key?: string };
    const second = JSON.parse(await requests[1]!.text()) as { idempotency_key?: string };
    expect(isWriteOperation("config.reload")).toBe(true);
    expect(first.idempotency_key).toBeTruthy();
    expect(second.idempotency_key).toBe(first.idempotency_key);
    await invokeAction("config.reload", { version: 2 });
    const changed = JSON.parse(await requests[2]!.text()) as { idempotency_key?: string };
    expect(changed.idempotency_key).not.toBe(first.idempotency_key);
  });

  it("keeps unknown outcomes for reconciliation instead of retrying", () => {
    expect(isUnknownOutcome({ op: "agent.turn.start", error: { code: "unknown_outcome", message: "unknown", reason: "", op: "agent.turn.start", target: "", retryable: false, side_effect: "possible", details: null, next_actions: null } })).toBe(true);
  });

  it("reads the direct Go tools.search array and preserves its schema", () => {
    const item = { name: "work.status", summary: "查询持久化长任务", risk: "read", input_schema: { type: "object", required: ["work"] } };
    expect(operationDefinitions([item, null])).toEqual([item]);
    expect(isWriteOperation("snapshot.verify", "read")).toBe(false);
  });

  it("unwraps a tools.search catalog from data", () => {
    expect(operationDefinitions({ data: { results: [{ name: "work.status" }] } })).toEqual([{ name: "work.status" }]);
  });
});
