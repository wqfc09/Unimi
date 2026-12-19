import net from "node:net";
import { Bridge } from "./bridge.mjs";
import { attach } from "./transport.mjs";

// 入口必须先消费身份凭据，再创建任何 managed services、adapter 或 SDK 环境快照。
export function consumeRuntimeEnvironment(environment = process.env) {
  const socketPath = environment.UNIMI_RUNTIME_SOCKET;
  const token = environment.UNIMI_RUNTIME_TOKEN;
  delete environment.UNIMI_RUNTIME_TOKEN;
  if (typeof socketPath !== "string" || !socketPath || typeof token !== "string" || !token)
    throw new Error("Runtime socket and broker token are required at startup");
  return { socketPath, token };
}

// 直接连接用于本地协议测试；生产监督器使用下面的 connectSupervisedWorker。
export async function connectWorker({ socketPath, token, instance, factory = null }) {
  if (!socketPath || !token) throw new Error("Sandbox socket and token are required");
  const bridge = new Bridge({ instance, factory });
  const socket = net.createConnection(socketPath);
  await new Promise((resolve, reject) => { socket.once("connect", resolve); socket.once("error", reject); });
  attach(socket, bridge, { token });
  return { bridge, socket };
}

const MAX_AUTH_BYTES = 4096;
const MIN_RETRY_MS = 50;
const MAX_RETRY_MS = 2000;
const aborted = () => Object.assign(new Error("Supervised worker connection aborted"), { name: "AbortError" });
const brokerError = (code, message) => Object.assign(new Error(message), { code, brokerRejected: true });

// broker ACK 后可能紧接首条 Core RPC；暂停并归还多余字节，交给 extproto 消费。
function authenticate(socket, token, signal) {
  const preface = Buffer.from(JSON.stringify({ token }) + "\n");
  if (preface.length > MAX_AUTH_BYTES) throw brokerError("broker_preface_too_large", "Broker preface exceeds 4096 bytes");
  return new Promise((resolve, reject) => {
    let buffered = Buffer.alloc(0);
    const cleanup = () => {
      socket.removeListener("data", data);
      socket.removeListener("error", fail);
      socket.removeListener("close", disconnected);
      signal.removeEventListener("abort", abort);
    };
    const fail = (error) => { cleanup(); reject(error); };
    const abort = () => fail(aborted());
    const disconnected = () => fail(Object.assign(new Error("Broker disconnected before authentication"), { code: "broker_disconnected" }));
    const data = (chunk) => {
      buffered = Buffer.concat([buffered, chunk]);
      const end = buffered.indexOf(10);
      if (end < 0) {
        if (buffered.length >= MAX_AUTH_BYTES) fail(brokerError("broker_ack_invalid", "Broker ACK exceeds 4096 bytes"));
        return;
      }
      if (end + 1 > MAX_AUTH_BYTES) { fail(brokerError("broker_ack_invalid", "Broker ACK exceeds 4096 bytes")); return; }
      let ack;
      try { ack = JSON.parse(buffered.subarray(0, end).toString("utf8")); }
      catch { fail(brokerError("broker_ack_invalid", "Broker ACK is not valid JSON")); return; }
      if (ack?.ok !== true) { fail(brokerError("broker_auth_rejected", "Broker rejected worker authentication")); return; }
      socket.pause();
      cleanup();
      const remaining = buffered.subarray(end + 1);
      if (remaining.length) socket.unshift(remaining);
      resolve();
    };
    socket.on("data", data);
    socket.once("error", fail);
    socket.once("close", disconnected);
    signal.addEventListener("abort", abort, { once: true });
    if (signal.aborted) { abort(); return; }
    socket.once("connect", () => socket.write(preface));
  });
}

function waitRetry(milliseconds, signal) {
  if (signal.aborted) return Promise.resolve();
  return new Promise((resolve) => {
    const finish = () => { clearTimeout(timer); signal.removeEventListener("abort", finish); resolve(); };
    const timer = setTimeout(finish, milliseconds);
    signal.addEventListener("abort", finish, { once: true });
  });
}

// 生产连接必须走 broker 认证；重连只重建传输，Bridge 与 T3 会话保留，绝不重放操作。
export async function connectSupervisedWorker({ socketPath, token, instance, factory = null, signal }) {
  if (!socketPath || typeof token !== "string" || !token) throw new Error("Broker socket and token are required");
  if (signal?.aborted) throw aborted();
  const local = new AbortController();
  const lifetime = signal ? AbortSignal.any([signal, local.signal]) : local.signal;
  const bridge = new Bridge({ instance, factory });
  let socket;
  let readyResolve, readyReject;
  const ready = new Promise((resolve, reject) => { readyResolve = resolve; readyReject = reject; });
  const stop = () => socket?.destroy();
  lifetime.addEventListener("abort", stop);
  const closed = (async () => {
    let delay = MIN_RETRY_MS;
    try {
      while (!lifetime.aborted) {
        const connection = net.createConnection(socketPath);
        socket = connection;
        // socket 失败后释放本轮连接；close 唤醒循环并进入有界退避。
        connection.on("error", () => connection.destroy());
        const ended = new Promise((resolve) => connection.once("close", resolve));
        const began = Date.now();
        try {
          await authenticate(socket, token, lifetime);
          if (lifetime.aborted) break;
          attach(socket, bridge, { token });
          socket.resume();
          readyResolve();
          await ended;
          if (Date.now() - began >= MAX_RETRY_MS) delay = MIN_RETRY_MS;
        } catch (error) {
          socket.destroy();
          await ended;
          if (error.brokerRejected) throw error;
          if (lifetime.aborted) break;
        }
        await waitRetry(delay, lifetime);
        delay = Math.min(delay * 2, MAX_RETRY_MS);
      }
      readyReject(aborted());
      return { reason: local.signal.aborted ? "closed" : "aborted" };
    } catch (error) {
      readyReject(error);
      return { reason: "failed", error };
    } finally {
      socket?.destroy();
      lifetime.removeEventListener("abort", stop);
    }
  })();
  await ready;
  return { bridge, closed, close() { local.abort(); return closed; } };
}
