import net from "node:net";
import { Bridge } from "./bridge.mjs";
import { attach } from "./transport.mjs";

// 隔离替身仅验证桥接；不导入任何 SDK，也不执行模型或工具。
export function fixtureBridge({ emitStarted = true } = {}) {
  let emit, lost;
  const calls = [];
  const thread = { id: "t3-thread:opaque", nativeThreadRef: { nativeId: "not/a/pi/path", driver: "fixture" }, status: "idle" };
  const turn = { id: "t3-turn:opaque", nativeTurnRef: { nativeId: "opaque-turn" }, providerThreadId: thread.id, status: "running" };
  const session = {
    modelSelection: { model: "fixture" }, runtimePolicy: {}, appThread: { title: "fixture" },
    async call(method, input) {
      calls.push({ method, input });
      if (method === "ensureThread" || method === "resumeThread") return thread;
      if (method === "startTurn") {
        if (emitStarted) setTimeout(() => emit({ type: "provider_turn.updated", providerTurn: { ...turn } }), 5);
        return;
      }
    },
    async close() {},
  };
  const bridge = new Bridge({ factory: { ready: true, metadata: { driver: "fixture", sdk_version: "test-only" },
    async open(spec, appId, onEvent, onLost) { emit = onEvent; lost = onLost; return session; } } });
  bridge.info.caps.approvals.native_modes = ["test-only"];
  bridge.info.caps.approvals.enforcement = "provider";
  return { bridge, calls, thread, turn, emit: (event) => emit(event), lose: () => lost() };
}
if (process.argv[2]) {
  const { bridge } = fixtureBridge();
  const server = net.createServer((socket) => attach(socket, bridge, { token: "fixture-token" }));
  server.listen(process.argv[2], () => console.log("ready"));
}
