import assert from "node:assert/strict";
import test from "node:test";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { Bridge, caps, publicError, providerDiagnostic } from "./bridge.mjs";
import { fixtureBridge } from "./test-fixture.mjs";
import { loadT3, createT3Factory } from "./t3-provider.mjs";

const spec = { policy: { mode: "test-only", sandbox: "seatbelt" }, model: { route: "fixture" } };
const input = { message: { role: "user", text: "synthetic input" } };

test("provider diagnostics preserve phase and causes without request secrets", () => {
  const diagnostic = providerDiagnostic({
    phase: "provider.startTurn",
    provider: "pi",
    op: "runtime.start_turn",
    request: "startTurn",
    error: new Error("request failed: Bearer super-secret at http://127.0.0.1:1234/v1?token=secret", {
      cause: new TypeError("api_key=another-secret"),
    }),
  });
  assert.equal(diagnostic.phase, "provider.startTurn");
  assert.equal(diagnostic.provider, "pi");
  assert.equal(diagnostic.op, "runtime.start_turn");
  assert.equal(diagnostic.request, "startTurn");
  assert.equal(diagnostic.causes.length, 2);
  const text = JSON.stringify(diagnostic);
  assert.equal(text.includes("super-secret"), false);
  assert.equal(text.includes("another-secret"), false);
  assert.equal(text.includes("127.0.0.1:1234"), false);
  assert.equal(text.includes("token=secret"), false);
});

test("public provider errors preserve sanitized filesystem causes", () => {
  const error = new Error("Pi config directory must be writable: EROFS: read-only file system, open '/private/run/pi'");
  error.cause = Object.assign(new Error("Bearer secret-token"), { code: "EROFS" });
  const projected = publicError(error);
  assert.equal(projected.code, "unavailable");
  assert.equal(projected.reason, "provider_operation_failed");
  assert.equal(projected.details.causes[0].message.includes("EROFS"), true);
  assert.equal(JSON.stringify(projected).includes("secret-token"), false);
  assert.equal(projected.details.causes[1].kind, "code:EROFS");
});

test("opaque refs, original option IDs, cancellation and stream loss remain distinct", async () => {
  const { bridge, emit, calls, lose, turn } = fixtureBridge();
  const ref = await bridge.dispatch("runtime.start_thread", { spec });
  assert.deepEqual(Object.keys(bridge.handshake().bridge.drivers), ["fixture"]);
  assert.equal(ref.id, "t3-thread:opaque");
  assert.equal(JSON.parse(ref.native_id).nativeId, "not/a/pi/path");
  const started = bridge.dispatch("runtime.start_turn", { ref, input });
  await bridge.cancelStart(ref);
  const turnRef = await started;
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(calls.at(-1).method, "interruptTurn");
  assert.equal(bridge.events(ref, "").filter((event) => event.type === "turn.terminal").length, 0);
  const item = { id: "opaque-item", type: "assistant_message", providerTurnId: turn.id, status: "running", streaming: true, text: "hello" };
  emit({ type: "turn_item.updated", turnItem: item });
  emit({ type: "turn_item.updated", turnItem: { ...item, text: "hello world" } });
  emit({ type: "turn_item.updated", turnItem: { ...item, status: "completed", streaming: false, text: "hello world" } });
  const mappedItems = bridge.events(ref, "").filter((event) => event.type === "turn.item");
  assert.equal(mappedItems.length, 1);
  assert.equal(mappedItems[0].item.id, item.id);
  assert.equal(mappedItems[0].item.text, "hello world");
  assert.equal(bridge.events(ref, "").filter((event) => event.type === "turn.delta").map((event) => event.delta).join(""), "hello world");
  const request = { id: "sdk-request", status: "pending", providerTurnId: turn.id };
  emit({ type: "runtime_request.updated", runtimeRequest: request });
  assert.equal(bridge.events(ref, "").filter((event) => event.type === "request.opened").length, 0);
  emit({ type: "turn_item.updated", turnItem: { type: "approval_request", requestId: request.id, prompt: "Approve?", options: [{ decision: "acceptForSession", label: "translated label" }] } });
  const opened = bridge.events(ref, "").find((event) => event.type === "request.opened");
  assert.equal(opened.request.options[0].id, "acceptForSession");
  await assert.rejects(bridge.dispatch("runtime.respond", { request: opened.request.ref, answer: { option_id: "translated label" } }), { reason: "option_unknown" });
  await bridge.dispatch("runtime.respond", { request: opened.request.ref, answer: { option_id: "acceptForSession" } });
  assert.equal(calls.at(-1).input.decision, "acceptForSession");
  emit({ type: "runtime_request.updated", runtimeRequest: { ...request, status: "resolved" } });
  const cursor = bridge.events(ref, "").at(-1).cursor;
  const abort = new AbortController();
  const waiting = bridge.waitEvents(ref, cursor, abort.signal, 1000);
  abort.abort(); await waiting;
  lose();
  assert.equal((await bridge.dispatch("runtime.inspect", { ref })).turn.id, turnRef.id);
  assert.equal(bridge.events(ref, "").filter((event) => event.type === "turn.terminal").length, 0);
  assert.equal((await bridge.dispatch("runtime.inspect", { ref })).alive, false);
  emit({ type: "turn.terminal", providerTurnId: turn.id, status: "interrupted", threadDisposition: "reusable" });
  emit({ type: "turn.terminal", providerTurnId: turn.id, status: "interrupted", threadDisposition: "reusable" });
  assert.equal(bridge.events(ref, "").filter((event) => event.type === "turn.terminal").length, 1);
  assert.equal(bridge.events(ref, cursor)[0].type, "thread.updated");
  assert.throws(() => bridge.events(ref, "unknown-cursor"), { reason: "cursor_unavailable" });
});

test("fixed T3 provider imports without a session; production probe fails closed", async () => {
  const here = path.dirname(fileURLToPath(import.meta.url));
  const t3 = await loadT3(path.resolve(here, ".work"));
  assert.equal(typeof t3.AdapterDriver.create, "function");
  const factory = await createT3Factory({ t3 });
  const bridge = new Bridge({ factory });
  assert.deepEqual(new Bridge().handshake().bridge.drivers, {});
  assert.deepEqual(bridge.handshake().bridge.drivers, {});
  assert.equal(bridge.probe().ready, false);
  assert.equal(bridge.probe().reason, "sandbox_runtime_not_connected");
  await assert.rejects(bridge.startThread(spec), { reason: "sandbox_runtime_not_connected" });
  assert.deepEqual(bridge.info.caps.approvals.native_modes, []);
  assert.equal(bridge.info.caps.turns.background_work, false);
  assert.equal(bridge.info.caps.sessions.import, false);
  assert.equal(bridge.info.caps.hooks.tool_result_note, false);
  assert.equal(bridge.info.caps.threads.read, false);
  const mirror = path.resolve(here, ".work");
  await assert.rejects(loadT3(mirror, { driver: "opencode" }), { reason: "driver_unsupported" });
  assert.equal(caps({ runtimePolicy: { enforcement: "client-boundary" } }, t3.runtimeModes).approvals.enforcement, "provider");
  assert.equal(caps({ runtimePolicy: { enforcement: "native" } }, t3.runtimeModes).approvals.enforcement, "sdk");
  assert.deepEqual(caps().approvals.native_modes, []);
  assert.equal(caps({}, [], { backgroundWork: true }).turns.background_work, true);
  assert.equal(caps({}, [], { backgroundWork: false }).turns.background_work, false);
});

test("real T3 event order, failure classes, dynamic tools and submitted-start disconnection map correctly", async () => {
  const { bridge, emit, thread, turn } = fixtureBridge();
  const ref = await bridge.startThread(spec);
  await bridge.startTurn(ref, input);
  const request = { id: "waiting-request", status: "pending", providerTurnId: turn.id };
  emit({ type: "runtime_request.updated", runtimeRequest: request });
  emit({ type: "turn_item.updated", turnItem: { type: "approval_request", requestId: request.id, prompt: "Approve?", options: [{ decision: "accept", label: "Allow" }] } });
  assert.equal(bridge.events(ref, "").at(-1).state, "waiting");
  emit({ type: "provider_thread.updated", providerThread: { ...thread, status: "active" } });
  assert.equal((await bridge.dispatch("runtime.inspect", { ref })).state, "waiting");
  emit({ type: "runtime_request.updated", runtimeRequest: { ...request, status: "resolved" } });
  assert.equal(bridge.events(ref, "").at(-1).state, "running");
  const tool = { id: "tool-read", type: "dynamic_tool", providerTurnId: turn.id, status: "completed", toolName: "read", input: { path: "fixture.txt" }, output: { content: [{ type: "text", text: "synthetic bytes" }], structuredContent: { fixture: true } } };
  emit({ type: "turn_item.updated", turnItem: tool });
  assert.equal(bridge.events(ref, "").at(-1).item.kind, "tool_call");
  assert.equal(bridge.events(ref, "").at(-1).item.text, "");
  assert.deepEqual(bridge.events(ref, "").at(-1).item.data, tool);
  emit({ type: "provider_turn.updated", providerTurn: { ...turn, status: "failed" } });
  emit({ type: "provider_thread.updated", providerThread: { ...thread, status: "idle" } });
  assert.equal((await bridge.dispatch("runtime.inspect", { ref })).state, "running");
  const resetAt = "2026-11-08T00:00:00Z";
  emit({ type: "turn.terminal", providerTurnId: turn.id, status: "failed", threadDisposition: "reusable", failure: { class: "usage_limit", message: "fixture limit", resetAt } });
  const events = bridge.events(ref, "");
  assert.deepEqual(events.at(-2).failure, { kind: "usage_limit", message: "fixture limit", reset_at: resetAt });
  assert.equal(events.at(-2).type, "turn.terminal");
  assert.equal(events.at(-1).type, "thread.updated");
  assert.equal(events.at(-1).state, "idle");
  const pending = fixtureBridge({ emitStarted: false });
  const pendingRef = await pending.bridge.startThread(spec);
  const submitted = pending.bridge.startTurn(pendingRef, input);
  pending.lose();
  await assert.rejects(submitted, (error) => {
    const projected = publicError(error, true);
    assert.equal(projected.code, "unknown_outcome");
    assert.equal(projected.side_effect, "possible");
    assert.equal(projected.retryable, false);
    return true;
  });
  assert.equal(pending.bridge.events(pendingRef, "").some((event) => event.type === "turn.terminal"), false);
});


test("confirmed session close clears pending work and late provider events preserve ended", async () => {
  const { bridge, emit, lose } = fixtureBridge();
  const ref = await bridge.dispatch("runtime.start_thread", { spec });
  emit({ type: "background_work.updated", pending: true });
  assert.equal((await bridge.dispatch("runtime.inspect", { ref })).background_pending, true);
  await bridge.dispatch("runtime.end_thread", { ref });
  const cursor = bridge.events(ref, "").at(-1).cursor;
  emit({ type: "background_work.updated", pending: true });
  lose();
  const observed = await bridge.dispatch("runtime.inspect", { ref });
  assert.equal(observed.state, "ended");
  assert.equal(observed.alive, false);
  assert.equal(observed.background_pending, false);
  assert.deepEqual(bridge.events(ref, cursor), []);
});
