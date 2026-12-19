import { createRequire } from "node:module";
import { readFile } from "node:fs/promises";
import { pathToFileURL } from "node:url";
import path from "node:path";
import { T3_COMMIT, fault, caps, writeProviderDiagnostic } from "./bridge.mjs";

// 包解析锚定四包镜像；不会落到宿主全局依赖或直接导入 Pi SDK。
export async function loadT3(mirrorRoot, { driver = "pi" } = {}) {
  if (driver !== "pi") throw fault("unavailable", "driver_unsupported", "This T3 provider loader does not implement the requested driver");
  if (process.version !== "v26.12.1") throw new Error("runtime-t3 requires Node v26.12.1");
  const marker = await readFile(path.join(mirrorRoot, ".unimi-t3-bridge-owner"), "utf8");
  if (marker !== `${T3_COMMIT}\ncomplete\n`) throw new Error("T3 mirror has not completed preparation at the locked commit");
  const require = createRequire(path.join(mirrorRoot, "packages/t3-pi-probe/package.json"));
  const load = (name) => import(pathToFileURL(require.resolve(name)).href);
  const source = (packageName, relativePath) => import(pathToFileURL(
    path.join(mirrorRoot, "packages", packageName, "src", relativePath),
  ).href);
  const [provider, Effect, Scope, Exit, Stream, Fiber, contracts, model, Layer, ManagedRuntime,
    NodeServices, AgentScope, HostProcess, IdAllocator, McpProviderSessions,
    ProviderContinuationRequests, ProviderHost, ProviderAdapter, ProviderErrors] = await Promise.all([
    import(pathToFileURL(path.join(mirrorRoot, "packages/provider-pi/src/server.ts")).href), load("effect/Effect"), load("effect/Scope"), load("effect/Exit"),
    load("effect/Stream"), load("effect/Fiber"),
    import(pathToFileURL(path.join(mirrorRoot, "packages/contracts/src/index.ts")).href),
    source("shared", "model.ts"), load("effect/Layer"), load("effect/ManagedRuntime"),
    load("@effect/platform-node/NodeServices"), source("shared", "AgentScope.ts"),
    source("shared", "HostProcess.ts"), source("provider-core", "server/IdAllocator.ts"),
    source("provider-core", "server/McpProviderSessions.ts"),
    source("provider-core", "server/ProviderContinuationRequests.ts"),
    source("provider-core", "server/ProviderHost.ts"),
    source("provider-core", "server/ProviderAdapter.ts"),
    source("provider-core", "server/errors.ts"),
  ]);
  return { AdapterDriver: provider.PiAdapterV2Driver, metadata: { driver: "pi", sdk_version: "1.4.0" },
    Effect, Scope, Exit, Stream, Fiber, Layer, ManagedRuntime, NodeServices, AgentScope, HostProcess,
    IdAllocator, McpProviderSessions, ProviderContinuationRequests, ProviderHost, ProviderAdapter,
    ProviderCredentialError: ProviderErrors.ProviderCredentialError,
    contracts, createModelSelection: model.createModelSelection, runtimeModes: contracts.RuntimeMode.literals };
}

// managedRuntime 必须由真实沙箱 AgentScope 与 ProviderHost 装配；布尔 ready 不证明 OS 隔离。
// 此模块只调用 T3 的 driver / SessionRuntime；SDK RPC 与原生路径归 T3 provider。
export async function createT3Factory({ t3, managedRuntime, configuration, sessionContext }) {
  const ready = typeof managedRuntime?.runPromise === "function" &&
    typeof managedRuntime?.setMcpSession === "function" &&
    typeof managedRuntime?.clearMcpSession === "function" &&
    typeof managedRuntime?.registerContinuationThread === "function" &&
    typeof managedRuntime?.close === "function" &&
    configuration != null && typeof sessionContext === "function";
  const { Effect, Scope, Exit, Stream, Fiber } = t3;
  // 只创建 T3 adapter 并读取能力；不调用 openSession、模型、工具或 MCP。
  const adapter = ready ? await managedRuntime.runPromise(t3.AdapterDriver.create(configuration)) : null;
  const providerCapabilities = adapter ? await managedRuntime.runPromise(adapter.getCapabilities()) : null;
  const backgroundWork = ready && adapter !== null && providerCapabilities != null;
  return {
    ready,
    metadata: adapter ? t3.metadata : null,
    caps: caps(providerCapabilities, t3.runtimeModes, { backgroundWork }),
    async open(spec, appId, onEvent, onLost) {
      if (!ready) throw fault("unavailable", "sandbox_runtime_not_connected", "Sandbox services are not bound");
      const context = await sessionContext(spec, appId);
      if (context.runtimePolicy.runtimeMode !== spec.policy.mode || context.runtimePolicy.cwd !== spec.workdir)
        throw fault("precondition", "session_policy_mismatch", "T3 session policy must match the approved mode and sandbox workspace");
      if (!context.mcpSession || context.mcpSession.threadId !== appId)
        throw fault("precondition", "mcp_session_missing", "A thread-scoped Unimi MCP session is required");
      const continuation = managedRuntime.registerContinuationThread(appId, (pending) =>
        onEvent({ type: "background_work.updated", pending }));
      let scope;
      try {
        await managedRuntime.setMcpSession(context.mcpSession);
        scope = await managedRuntime.runPromise(Scope.make());
        const run = (effect) => managedRuntime.runPromise(Effect.provideService(effect, Scope.Scope, scope));
        let runtime;
        try {
          runtime = await run(adapter.openSession({ threadId: appId, providerSessionId: context.providerSessionId,
            modelSelection: context.modelSelection, runtimePolicy: context.runtimePolicy }));
        } catch (error) {
          writeProviderDiagnostic({ phase: "provider.openSession", op: "adapter.openSession", request: "openSession", error });
          throw error;
        }
        // Pi discovers its model inventory during ensureThread. Run that RPC
        // before returning the session so model/configuration failures surface
        // during thread preparation, before the first turn is submitted.
        let preparedThread;
        try {
          preparedThread = await run(runtime.ensureThread({ threadId: appId,
            modelSelection: context.modelSelection, runtimePolicy: context.runtimePolicy }));
        } catch (error) {
          writeProviderDiagnostic({ phase: "provider.get_available_models", op: "adapter.ensureThread", request: "get_available_models", error });
          throw error;
        }
        if (typeof runtime.hasPendingBackgroundWorkForThread !== "function")
          throw fault("unavailable", "background_state_unavailable", "T3 Pi session does not expose thread-scoped pending state");
        let closing = false;
        const stream = Effect.ensuring(Stream.runForEach(runtime.events, (event) => Effect.sync(() => onEvent(event))),
          Effect.sync(() => { if (!closing) onLost(); }));
        const fiber = await run(Effect.forkIn(stream, scope));
        return {
          modelSelection: context.modelSelection, runtimePolicy: context.runtimePolicy, appThread: context.appThread,
          async call(method, input) {
            let result;
            try {
              if (method === "ensureThread" && preparedThread !== undefined) {
                result = preparedThread;
                preparedThread = undefined;
              } else {
                result = await run(runtime[method](input));
              }
            } catch (error) {
              writeProviderDiagnostic({ phase: `provider.${method}`, op: `runtime.${method}`, request: method, error });
              throw error;
            }
            if (method === "ensureThread" || method === "resumeThread")
              continuation.bindProviderThread(result.id);
            if (method === "startTurn") {
              const pending = await run(runtime.hasPendingBackgroundWorkForThread(input.providerThread));
              continuation.adopted(input.providerThread.id, pending);
            }
            return result;
          },
          async close() {
            closing = true;
            const cleanupErrors = [];
            try { await run(Fiber.interrupt(fiber)); } catch (error) { cleanupErrors.push(error); }
            try { await managedRuntime.runPromise(Scope.close(scope, Exit.void)); } catch (error) { cleanupErrors.push(error); }
            try { continuation.close(); } catch (error) { cleanupErrors.push(error); }
            try { await managedRuntime.clearMcpSession(context.mcpSession.threadId); } catch (error) { cleanupErrors.push(error); }
            if (cleanupErrors.length > 0) throw new AggregateError(cleanupErrors, "T3 session cleanup failed");
          },
        };
      } catch (error) {
        const cleanupErrors = [];
        if (scope) try { await managedRuntime.runPromise(Scope.close(scope, Exit.void)); } catch (cleanupError) { cleanupErrors.push(cleanupError); }
        try { continuation.close(); } catch (cleanupError) { cleanupErrors.push(cleanupError); }
        try { await managedRuntime.clearMcpSession(context.mcpSession.threadId); } catch (cleanupError) { cleanupErrors.push(cleanupError); }
        if (cleanupErrors.length > 0) throw new AggregateError([error, ...cleanupErrors], "T3 session setup and cleanup failed");
        throw error;
      }
    },
  };
}
