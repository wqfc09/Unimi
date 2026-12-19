import { fault, publicError, writeProviderDiagnostic } from "./bridge.mjs";

export const MAX_LINE_BYTES = 1024 * 1024;
export const MAX_BATCH_BYTES = 768 * 1024;
export const MAX_BATCH_EVENTS = 128;

// 每个连接单独握手与认证；运行时状态归沙箱 worker。
export function attach(socket, bridge, { token }) {
  if (typeof token !== "string" || !token) throw new Error("Sandbox handshake token is required");
  let authenticated = false;
  const operations = new Map();
  const send = (message) => {
    const line = JSON.stringify({ jsonrpc: "2.0", ...message }) + "\n";
    if (Buffer.byteLength(line) > MAX_LINE_BYTES) throw fault("precondition", "frame_too_large", "Runtime frame exceeds 1 MiB");
    if (!socket.destroyed) socket.write(line);
  };
  const result = (request, data) => send({ id: request.id, result: data });
  const rpcError = (request, code, message) => send({ id: request?.id ?? null, error: { code, message } });
  async function invoke(request) {
    const params = request.params;
    if (!params || typeof params.op !== "string" || !params.op || typeof params.name !== "string")
      return rpcError(request, -32602, "invoke requires op and name");
    if (operations.has(params.op)) return rpcError(request, -32602, "Operation already exists; query status");
    if (params.deadline && (!Number.isFinite(Date.parse(params.deadline)) || Date.parse(params.deadline) <= Date.now()))
      return rpcError(request, -32602, "Operation deadline has expired");
    const controller = new AbortController();
    const operation = { op: params.op, state: "running", controller, name: params.name, args: params.args };
    operations.set(params.op, operation);
    if (operations.size > 256) {
      for (const [key, value] of operations) {
        if (value.state !== "running") operations.delete(key);
        if (operations.size <= 256) break;
      }
    }
    result(request, { accepted: true });
    let deadline;
    const cancel = () => {
      controller.abort();
      if (operation.state === "running" && operation.name === "runtime.start_turn")
        bridge.cancelStart(operation.args.ref).catch((error) => { operation.error = publicError(error, true); });
    };
    operation.cancel = cancel;
    if (params.deadline) deadline = setTimeout(cancel, Date.parse(params.deadline) - Date.now());
    try {
      let data;
      if (params.name === "runtime.events") {
        const { ref, cursor = "" } = params.args;
        data = bridge.events(ref, cursor);
        if (data.length === 0 && !controller.signal.aborted && params.args.wait !== false) {
          await bridge.waitEvents(ref, cursor, controller.signal, 20_000);
          data = bridge.events(ref, cursor);
        }
        const batch = [];
        let bytes = 2;
        for (const event of data) {
          const next = Buffer.byteLength(JSON.stringify(event)) + 1;
          if (bytes + next > MAX_BATCH_BYTES) {
            if (!batch.length) throw fault("precondition", "event_too_large", "Runtime event exceeds the batch limit");
            break;
          }
          batch.push(event); bytes += next;
          if (batch.length === MAX_BATCH_EVENTS) break;
        }
        data = batch;
      } else data = await bridge.dispatch(params.name, params.args ?? {});
      operation.state = "completed"; operation.data = data;
      send({ method: "host.result", params: { op: params.op, ok: true, data } });
    } catch (error) {
      writeProviderDiagnostic({ phase: "bridge.invoke", op: params.name, request: params.name, error });
      operation.state = "failed"; operation.error = publicError(error,
        !["runtime.info", "runtime.probe", "runtime.events", "runtime.inspect", "runtime.read_thread"].includes(params.name));
      send({ method: "host.result", params: { op: params.op, ok: false, error: operation.error } });
    } finally { clearTimeout(deadline); }
  }
  async function receive(request) {
    if (!request || request.jsonrpc !== "2.0" || request.id == null || !["string", "number"].includes(typeof request.id))
      return rpcError(request, -32600, "Expected a JSON-RPC request ID");
    if (request.method === "handshake") {
      if (authenticated || request.params?.contract !== "1" || request.params?.config?.token !== token)
        return rpcError(request, -32602, "Handshake rejected");
      authenticated = true;
      return result(request, bridge.handshake());
    }
    if (!authenticated) return rpcError(request, -32001, "Handshake required");
    switch (request.method) {
      case "invoke": return invoke(request);
      case "status": {
        const operation = operations.get(request.params?.op);
        return result(request, operation ? { op: operation.op, state: operation.state, data: operation.data, error: operation.error }
          : { op: request.params?.op, state: "unknown" });
      }
      case "cancel": {
        const operation = operations.get(request.params?.op);
        operation?.cancel();
        result(request, { accepted: true });
        return;
      }
      case "reconcile": return result(request, { observations: [] });
      default: return rpcError(request, -32601, "Unknown bridge protocol method");
    }
  }
  let buffered = Buffer.alloc(0);
  socket.on("data", (chunk) => {
    buffered = Buffer.concat([buffered, chunk]);
    let end;
    while ((end = buffered.indexOf(10)) >= 0) {
      if (end + 1 > MAX_LINE_BYTES) { socket.destroy(); return; }
      const line = buffered.subarray(0, end).toString("utf8");
      buffered = buffered.subarray(end + 1);
      let request;
      try { request = JSON.parse(line); } catch { rpcError({}, -32700, "Invalid JSON"); continue; }
      receive(request).catch(() => rpcError(request, -32603, "Bridge protocol failure"));
    }
    if (buffered.length >= MAX_LINE_BYTES) socket.destroy();
  });
  socket.once("close", () => {
    for (const operation of operations.values()) operation.controller.abort();
  });
}
