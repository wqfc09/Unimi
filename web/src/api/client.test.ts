import { afterEach, describe, expect, it, vi } from "vitest";
import { invoke, listOAuthGrants, read, revokeOAuthGrant, OpFailure, TransportError } from "./client";

function respond(status: number, body: unknown) {
  vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } })));
}

afterEach(() => vi.unstubAllGlobals());

describe("invoke", () => {
  it("returns the full op.Result for operation errors (200 + error)", async () => {
    respond(200, { op: "op_1", error: { code: "precondition", message: "需要先登记", reason: "x" }, next_actions: [{ op: "workspace.register", why: "先登记" }] });
    const result = await invoke({ name: "workspace.status" });
    expect(result.error?.code).toBe("precondition");
    expect(result.next_actions?.[0]?.op).toBe("workspace.register");
  });
  it("throws TransportError on 401", async () => {
    respond(401, { op: "", error: { code: "permission_denied", message: "需要登录", reason: "login_required" } });
    await expect(invoke({ name: "hub.overview" })).rejects.toSatisfy((error: unknown) => error instanceof TransportError && error.loginRequired);
  });
});

describe("read", () => {
  it("throws OpFailure when result has an error", async () => {
    respond(200, { op: "op_2", error: { code: "not_found", message: "没有", reason: "x" } });
    await expect(read("x.get")).rejects.toBeInstanceOf(OpFailure);
  });
});

describe("MCP grant management", () => {
  it("accepts the top-level list, including when no grants are active", async () => {
    const created = { id: "grant_local", client_label: "Local fixture", created_at: 1750000000, expires_at: 1790000000 };
    respond(200, { grants: [created] });
    await expect(listOAuthGrants()).resolves.toEqual([created]);
    respond(200, { grants: [] });
    await expect(listOAuthGrants()).resolves.toEqual([]);
  });

  it("sends only the grant identifier and handles a 204 without JSON", async () => {
    const fetch = vi.fn<typeof globalThis.fetch>().mockResolvedValue(new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetch);
    await expect(revokeOAuthGrant("grant_local")).resolves.toBeUndefined();
    expect(fetch).toHaveBeenCalledWith("/api/oauth/grants/revoke", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ id: "grant_local" }),
    });
    respond(403, { error: { message: "授权不可撤销" } });
    await expect(revokeOAuthGrant("grant_local")).rejects.toMatchObject({ status: 403, message: "授权不可撤销" });
  });
});
