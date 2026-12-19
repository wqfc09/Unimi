import assert from "node:assert/strict";
import net from "node:net";
import { mkdtemp, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { fixtureBridge } from "./test-fixture.mjs";
import { connectSupervisedWorker, consumeRuntimeEnvironment } from "./worker.mjs";

// 本地 broker fixture 仅认证并转发 NDJSON；fake adapter 不创建 SDK/模型会话。
async function brokerFixture(t, { accept = true } = {}) {
  const root = await mkdtemp(path.join(os.tmpdir(), "unimi-worker-broker-"));
  const socketPath = path.join(root, "worker.sock");
  const token = "fixture-worker-token";
  const connections = new Set(), cores = [], waiters = [];
  let attempts = 0;
  const server = net.createServer((socket) => {
    attempts++;
    connections.add(socket);
    socket.once("close", () => connections.delete(socket));
    let preface = "";
    const authenticate = (chunk) => {
      preface += chunk.toString("utf8");
      const end = preface.indexOf("\n");
      if (end < 0) return;
      socket.removeListener("data", authenticate);
      assert.ok(Buffer.byteLength(preface.slice(0, end + 1)) <= 4096);
      assert.equal(JSON.parse(preface.slice(0, end)).token, token);
      if (!accept) { socket.end('{"ok":false}\n'); return; }
      let buffered = "", counter = 0;
      const requests = new Map(), operations = new Map();
      socket.on("data", (bytes) => {
        buffered += bytes.toString("utf8");
        let newline;
        while ((newline = buffered.indexOf("\n")) >= 0) {
          const message = JSON.parse(buffered.slice(0, newline));
          buffered = buffered.slice(newline + 1);
          if (message.method === "host.result") {
            const resolve = operations.get(message.params.op);
            operations.delete(message.params.op);
            resolve(message.params);
          } else {
            const pending = requests.get(message.id);
            requests.delete(message.id);
            message.error ? pending.reject(new Error(message.error.message)) : pending.resolve(message.result);
          }
        }
      });
      const rpc = (method, params, prefix = "") => new Promise((resolve, reject) => {
        const id = `request:${++counter}`;
        requests.set(id, { resolve, reject });
        socket.write(prefix + JSON.stringify({ jsonrpc: "2.0", id, method, params }) + "\n");
      });
      const core = { socket, rpc, async invoke(name, args) {
        const op = `operation:${++counter}`;
        const completed = new Promise((resolve) => operations.set(op, resolve));
        assert.deepEqual(await rpc("invoke", { op, name, args }), { accepted: true });
        const result = await completed;
        assert.equal(result.ok, true);
        return result.data;
      } };
      // ACK 与第一条 Core 握手故意同包，验证 worker 不吞首条 RPC。
      core.ready = rpc("handshake", { contract: "1", host_version: "fixture", config: { token } }, '{"ok":true}\n');
      waiters.length ? waiters.shift()(core) : cores.push(core);
    };
    socket.on("data", authenticate);
  });
  await new Promise((resolve) => server.listen(socketPath, resolve));
  t.after(async () => {
    for (const socket of connections) socket.destroy();
    await new Promise((resolve) => server.close(resolve));
    await rm(root, { recursive: true, force: true });
  });
  return { token, socketPath, attempts: () => attempts,
    nextCore: () => cores.length ? Promise.resolve(cores.shift()) : new Promise((resolve) => waiters.push(resolve)) };
}

const tick = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

test("supervised reconnect retains the same T3 bridge and turn without replaying operations", { timeout: 3000 }, async (t) => {
  const broker = await brokerFixture(t);
  const fixture = fixtureBridge();
  const worker = await connectSupervisedWorker({ ...broker, factory: fixture.bridge.factory });
  t.after(() => worker.close());
  worker.bridge.info.caps.approvals.native_modes = ["test-only"];
  const first = await broker.nextCore();
  assert.equal((await first.ready).bridge.t3_commit, "a09aef3287d29f74e2270fae05ab0cef8202cfa1");
  const ref = await first.invoke("runtime.start_thread", { spec: { policy: { mode: "test-only", sandbox: "seatbelt" }, model: { route: "fixture" } } });
  const turn = await first.invoke("runtime.start_turn", { ref, input: { message: { role: "user", text: "synthetic" } } });
  const events = await first.invoke("runtime.events", { ref, cursor: "", wait: false });
  assert.deepEqual(await first.rpc("invoke", { op: "old-poll", name: "runtime.events", args: { ref, cursor: events.at(-1).cursor } }), { accepted: true });
  assert.equal(worker.bridge.thread(ref).waiters.size, 1);
  first.socket.destroy();
  const second = await broker.nextCore();
  await second.ready;
  assert.equal(worker.bridge.thread(ref).waiters.size, 0);
  const observed = await second.invoke("runtime.inspect", { ref });
  assert.equal(observed.alive, true);
  assert.equal(observed.state, "running");
  assert.deepEqual(observed.turn, turn);
  assert.deepEqual(await second.invoke("runtime.resume_thread", { ref }), ref);
  assert.equal(fixture.calls.filter((call) => call.method === "startTurn").length, 1);
  assert.equal(fixture.calls.filter((call) => call.method === "ensureThread").length, 1);
  assert.equal(broker.attempts(), 2);
  assert.deepEqual(await worker.close(), { reason: "closed" });
  await tick(120);
  assert.equal(broker.attempts(), 2);
});

test("broker rejection never falls back; AbortSignal stops reconnect attempts", { timeout: 3000 }, async (t) => {
  const environment = { UNIMI_RUNTIME_SOCKET: "/fixture/worker.sock", UNIMI_RUNTIME_TOKEN: "fixture-token", PATH: "/fixture/bin" };
  assert.deepEqual(consumeRuntimeEnvironment(environment), { socketPath: "/fixture/worker.sock", token: "fixture-token" });
  assert.equal("UNIMI_RUNTIME_TOKEN" in environment, false);
  assert.equal(environment.PATH, "/fixture/bin");
  const invalid = { UNIMI_RUNTIME_TOKEN: "fixture-token" };
  assert.throws(() => consumeRuntimeEnvironment(invalid), /required at startup/);
  assert.equal("UNIMI_RUNTIME_TOKEN" in invalid, false);
  const rejected = await brokerFixture(t, { accept: false });
  await assert.rejects(connectSupervisedWorker(rejected), { code: "broker_auth_rejected" });
  await tick(120);
  assert.equal(rejected.attempts(), 1);
  const broker = await brokerFixture(t);
  const abort = new AbortController();
  const worker = await connectSupervisedWorker({ ...broker, signal: abort.signal });
  const core = await broker.nextCore();
  await core.ready;
  core.socket.destroy();
  abort.abort();
  assert.deepEqual(await worker.closed, { reason: "aborted" });
  await tick(120);
  assert.equal(broker.attempts(), 1);
});
