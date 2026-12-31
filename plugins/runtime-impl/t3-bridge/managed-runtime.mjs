import net from "node:net";
import { setGlobalProxyFromEnv } from "node:http";
import path from "node:path";
import { rm, writeFile } from "node:fs/promises";
import { randomUUID } from "node:crypto";

const MODEL_KEY_ENV = "UNIMI_MODEL_API_KEY";
const MODEL_METADATA_ENV = [
  "UNIMI_MODEL_PROVIDER", "UNIMI_MODEL_ID", "UNIMI_MODEL_ROUTE",
  "UNIMI_MODEL_PROTO", "UNIMI_MODEL_API", "UNIMI_MODEL_REASONING", "UNIMI_MODEL_BASE_URL",
];
const PROXY_ENV_KEYS = ["HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"];
const PROXY_BYPASS_ENV_KEYS = ["NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy"];
const MAX_SCOPE_FRAME_BYTES = 4096;

const fail = (reason, message) => Object.assign(new Error(message), {
  code: "unavailable",
  reason,
  bridgeError: true,
});

function requiredPath(value, name) {
  if (typeof value !== "string" || !path.isAbsolute(value))
    throw new Error(`${name} must be an absolute sandbox path`);
  return value;
}

async function verifyPiConfigWritable(configDir) {
  const probe = path.join(configDir, `.unimi-config-write-${randomUUID()}`);
  try {
    await writeFile(probe, "", { flag: "wx", mode: 0o600 });
  } catch (error) {
    const detail = error instanceof Error ? error.message : "config directory write failed";
    throw new Error(`Pi config directory must be writable: ${detail}`, { cause: error });
  } finally {
    await rm(probe, { force: true }).catch(() => {});
  }
}

function sandboxProxyEnvironment(environment) {
  for (const name of PROXY_BYPASS_ENV_KEYS) {
    if (environment[name] !== undefined)
      throw new Error(`${name} is forbidden in the sandbox T3 worker`);
  }
  const values = PROXY_ENV_KEYS.map((name) => environment[name]);
  if (values.some((value) => typeof value !== "string" || value.length === 0))
    throw new Error("All four sandbox HTTP(S) relay variables are required");
  const authorities = values.map((value) => {
    const match = /^http:\/\/127\.0\.0\.1:([0-9]{1,5})\/?$/.exec(value);
    const port = match ? Number(match[1]) : 0;
    if (!match || port < 1 || port > 65535)
      throw new Error("Sandbox HTTP(S) relay must be an unauthenticated loopback HTTP address");
    return `http://127.0.0.1:${port}`;
  });
  if (new Set(authorities).size !== 1)
    throw new Error("Sandbox HTTP(S) relay variables must target the same address");
  return Object.fromEntries(PROXY_ENV_KEYS.map((name, index) => [name, values[index]]));
}

function safePiEnvironment(environment, { includeModelKey = true } = {}) {
  if (environment.UNIMI_RUNTIME_TOKEN !== undefined)
    throw new Error("Broker token must be consumed before creating the T3 environment");
  const proxyEnvironment = sandboxProxyEnvironment(environment);
  const keys = [
    "HOME", "PATH", "TMPDIR", "TMP", "LANG", "LC_ALL",
    "PI_CODING_AGENT_DIR", "PI_CODING_AGENT_SESSION_DIR", "PI_SKIP_VERSION_CHECK",
    "PI_TELEMETRY", ...MODEL_METADATA_ENV, ...(includeModelKey ? [MODEL_KEY_ENV] : []),
  ];
  return {
    ...Object.fromEntries(keys.flatMap((key) =>
      typeof environment[key] === "string" && environment[key].length > 0
        ? [[key, environment[key]]]
        : [])),
    ...proxyEnvironment,
    NODE_USE_ENV_PROXY: "1",
  };
}

export function installNodeProxy(configuration) {
  const environment = Object.fromEntries(configuration.environment.map(({ name, value }) => [name, value]));
  const proxyEnvironment = sandboxProxyEnvironment(environment);
  const restore = new Map([...PROXY_ENV_KEYS, ...PROXY_BYPASS_ENV_KEYS].map((name) => [name, process.env[name]]));
  try {
    Object.assign(process.env, proxyEnvironment);
    for (const name of PROXY_BYPASS_ENV_KEYS) delete process.env[name];
    setGlobalProxyFromEnv();
  } finally {
    for (const [name, value] of restore) {
      if (value === undefined) delete process.env[name];
      else process.env[name] = value;
    }
  }
}

export async function createPiAdapterConfiguration({ t3, environment = process.env }) {
  const childEnvironment = safePiEnvironment(environment);
  const configDir = requiredPath(childEnvironment.PI_CODING_AGENT_DIR, "PI_CODING_AGENT_DIR");
  requiredPath(childEnvironment.PI_CODING_AGENT_SESSION_DIR, "PI_CODING_AGENT_SESSION_DIR");
  const token = childEnvironment[MODEL_KEY_ENV];
  if (!token) throw new Error("The temporary Magpie endpoint token is required");

  const providerId = childEnvironment.UNIMI_MODEL_PROVIDER;
  const modelId = childEnvironment.UNIMI_MODEL_ID;
  const route = childEnvironment.UNIMI_MODEL_ROUTE;
  const proto = childEnvironment.UNIMI_MODEL_PROTO;
  const api = childEnvironment.UNIMI_MODEL_API;
  const reasoning = childEnvironment.UNIMI_MODEL_REASONING;
  const baseUrlValue = childEnvironment.UNIMI_MODEL_BASE_URL;
  for (const [name, value] of Object.entries({
    UNIMI_MODEL_PROVIDER: providerId, UNIMI_MODEL_ID: modelId, UNIMI_MODEL_ROUTE: route,
    UNIMI_MODEL_PROTO: proto, UNIMI_MODEL_API: api, UNIMI_MODEL_REASONING: reasoning,
    UNIMI_MODEL_BASE_URL: baseUrlValue,
  })) {
    if (typeof value !== "string" || value.length === 0 || /[\r\n]/.test(value))
      throw new Error(`${name} is required in the issued model selection`);
  }

  // agent-env is the sole owner of models.json content. The bridge must not
  // read it back and maintain a second model registry; Pi itself validates the
  // file during the preflight ensureThread/get_available_models call.
  await verifyPiConfigWritable(configDir);
  let baseUrl;
  try { baseUrl = new URL(baseUrlValue ?? ""); }
  catch { baseUrl = null; }
  if (!baseUrl) {
    // The endpoint URL is carried by the issued model selection below; this
    // check intentionally does not inspect models.json.
    try { baseUrl = new URL(baseUrlValue ?? ""); }
    catch { baseUrl = null; }
  }
  if (!baseUrl) throw new Error("Issued model endpoint base URL is invalid");
  const authority = baseUrl.href.slice(baseUrl.protocol.length + 2).split(/[/?#]/, 1)[0];
  if (!['http:', 'https:'].includes(baseUrl.protocol) || authority.includes("@") || baseUrl.search || baseUrl.hash)
    throw new Error("Pi models.json contains an invalid model endpoint URL");

  const defaultConfig = t3.AdapterDriver.defaultConfig();
  return {
    instanceId: t3.contracts.ProviderInstanceId.make(`unimi-pi-${randomUUID()}`),
    displayName: "Unimi Pi runtime",
    accentColor: undefined,
    environment: Object.entries(childEnvironment).map(([name, value]) => ({
      name,
      value,
      sensitive: name === MODEL_KEY_ENV,
    })),
    enabled: true,
    config: {
      ...defaultConfig,
      enabled: true,
      binaryPath: defaultConfig.binaryPath || "pi",
      // 只加载本次运行的只读技能。保留 Pi 原生工具和 T3 注入的 MCP。
      launchArgs: [
        "--no-approve", "--no-extensions", "--no-prompt-templates", "--no-context-files",
        "--no-skills", "--skill", JSON.stringify(path.join(path.dirname(configDir), "skills")),
      ].join(" "),
      customModels: [],
    },
    modelEndpoint: {
      route,
      model: `${providerId}/${modelId}`,
      baseUrl: baseUrlValue,
      proto,
      token,
      reasoning,
    },
  };
}

function scopeRequest(socketPath, request) {
  return new Promise((resolve, reject) => {
    const socket = net.createConnection(socketPath);
    let buffered = Buffer.alloc(0);
    let settled = false;
    socket.setTimeout(30_000, () => finish(new Error("Sandbox scope request timed out")));
    const finish = (error, value) => {
      if (settled) return;
      settled = true;
      socket.destroy();
      error ? reject(error) : resolve(value);
    };
    socket.once("connect", () => {
      socket.write(`${JSON.stringify(request)}\n`);
    });
    socket.on("data", (chunk) => {
      buffered = Buffer.concat([buffered, chunk]);
      if (buffered.length > MAX_SCOPE_FRAME_BYTES) {
        finish(new Error("Sandbox scope response exceeded its frame limit"));
        return;
      }
      const end = buffered.indexOf(10);
      if (end < 0) return;
      if (end + 1 !== buffered.length) {
        finish(new Error("Sandbox scope returned more than one response"));
        return;
      }
      let response;
      try { response = JSON.parse(buffered.subarray(0, end).toString("utf8")); }
      catch { finish(new Error("Sandbox scope returned invalid JSON")); return; }
      if (response?.ok !== true || response.error !== undefined) {
        finish(new Error("Sandbox scope operation failed"));
        return;
      }
      finish(null, response);
    });
    socket.once("error", () => finish(new Error("Sandbox scope socket is unavailable")));
    socket.once("close", () => {
      if (!settled) finish(new Error("Sandbox scope closed before replying"));
    });
  });
}

function asEffect(Effect, operation) {
  return Effect.tryPromise({
    try: operation,
    catch: () => new Error("Sandbox AgentScope operation failed"),
  });
}

export function createSandboxAgentScope({ t3, socketPath, helperPath, platform = process.platform }) {
  if (platform !== "linux") throw fail("agent_scope_unsupported", "Per-session AgentScope is only available on Linux");
  requiredPath(socketPath, "scopeSocketPath");
  requiredPath(helperPath, "scopeHelperPath");
  const { Effect } = t3;
  return {
    wrap(input) {
      return asEffect(Effect, async () => {
        if (!input.threadId || input.shared === true || input.survivesRestart === true)
          throw new Error("T3 Pi process must belong to one non-restartable thread scope");
        const created = await scopeRequest(socketPath, { op: "create", thread: input.threadId });
        if (!/^[0-9a-f]{32}$/.test(created.unit ?? ""))
          throw new Error("Sandbox scope returned an invalid unit ID");
        return {
          command: helperPath,
          args: ["scope-exec", created.unit, "--", input.command, ...input.args],
          unit: created.unit,
        };
      });
    },
    stop(unit) {
      return asEffect(Effect, async () => {
        if (!/^[0-9a-f]{32}$/.test(unit ?? "")) throw new Error("Sandbox scope unit is invalid");
        await scopeRequest(socketPath, { op: "stop", unit });
      });
    },
    kill(threadId) {
      return asEffect(Effect, async () => {
        if (!threadId) throw new Error("T3 thread ID is required");
        const result = await scopeRequest(socketPath, { op: "kill", thread: threadId });
        if (typeof result.killed !== "boolean") throw new Error("Sandbox scope omitted kill status");
        return result.killed;
      });
    },
    oomKilled(threadId) {
      return asEffect(Effect, async () => {
        if (!threadId) throw new Error("T3 thread ID is required");
        const result = await scopeRequest(socketPath, { op: "oom", thread: threadId });
        if (typeof result.oom_killed !== "boolean") throw new Error("Sandbox scope omitted OOM status");
        return result.oom_killed;
      });
    },
    clear(threadId) {
      return asEffect(Effect, async () => {
        if (!threadId) throw new Error("T3 thread ID is required");
        const result = await scopeRequest(socketPath, { op: "clear", thread: threadId });
        if (typeof result.cleared !== "boolean") throw new Error("Sandbox scope omitted clear status");
      });
    },
  };
}

function validateProviderHost(host) {
  const isEffect = (value) => value && typeof value.pipe === "function";
  if (!host || !host.paths || typeof host.resolveAttachmentPath !== "function" ||
    typeof host.shouldRunBackgroundWork !== "function" || typeof host.credentials !== "function" ||
    !host.settings || !isEffect(host.settings.get) || typeof host.settings.withSnapshot !== "function" ||
    !isEffect(host.settings.changes) || !isEffect(host.settings.subscribe))
    throw new Error("The complete fixed T3 ProviderHost service is required");
  for (const name of ["cwd", "baseDir", "stateDir", "providerStatusCacheDir", "attachmentsDir"])
    requiredPath(host.paths[name], `ProviderHost.paths.${name}`);
}

function validateAgentScope(scope) {
  for (const name of ["wrap", "stop", "kill", "oomKilled", "clear"])
    if (typeof scope?.[name] !== "function") throw new Error(`Real T3 AgentScope.${name} binding is required`);
}

function makeContinuationRequests(t3, threads) {
  const { Effect, Layer, ProviderContinuationRequests } = t3;
  const service = {
    offer(request) {
      return Effect.try({
        try() {
          const registration = threads.get(request?.threadId);
          if (request?.driver !== t3.metadata.driver || !registration)
            throw new Error("T3 continuation request does not match an open Pi thread");
          if (registration.providerThreadId && registration.providerThreadId !== request.providerThreadId)
            throw new Error("T3 continuation request belongs to another provider thread");
          if (registration.pending) {
            if (registration.pending.providerThreadId === request.providerThreadId) return false;
            throw new Error("A different T3 continuation is already pending for this thread");
          }
          registration.pending = request;
          if (registration.providerThreadId) {
            try { registration.onBackground(true); }
            catch (error) { registration.pending = null; throw error; }
          }
          return true;
        },
        catch: (error) => error instanceof Error ? error : new Error("T3 continuation request could not be retained"),
      }).pipe(Effect.asVoid);
    },
    take: Effect.die(new Error("Pi continuation requests are consumed by the thread-bound offer service")),
  };
  return Layer.succeed(ProviderContinuationRequests.ProviderContinuationRequests, service);
}

export async function createManagedRuntime({ t3, environment, modelKey, providerHost, agentScope }) {
  validateProviderHost(providerHost);
  validateAgentScope(agentScope);

  // The broker token is consumed before this function runs. Re-inject only the
  // short-lived model endpoint key into the Pi child environment; it must remain
  // available because models.json resolves `$UNIMI_MODEL_API_KEY` at runtime.
  const childEnvironment = modelKey === undefined
    ? environment
    : { ...environment, [MODEL_KEY_ENV]: modelKey };
  const processEnvironment = safePiEnvironment(childEnvironment, { includeModelKey: true });
  const { Layer, ManagedRuntime: Runtime, NodeServices, IdAllocator, McpProviderSessions,
    ProviderContinuationRequests, ProviderHost: ProviderHostTag, AgentScope: AgentScopeTag, HostProcess } = t3;
  const threads = new Map();
  const layer = Layer.mergeAll(
    NodeServices.layer,
    IdAllocator.layer,
    McpProviderSessions.layer,
    makeContinuationRequests(t3, threads),
    Layer.succeed(ProviderHostTag.ProviderHost, providerHost),
    Layer.succeed(AgentScopeTag.AgentScope, agentScope),
    Layer.succeed(HostProcess.Environment, processEnvironment),
    Layer.succeed(HostProcess.HomeDirectory, providerHost.paths.baseDir),
    Layer.succeed(HostProcess.WorkingDirectory, providerHost.paths.cwd),
  );
  const runtime = Runtime.make(layer);
  let mcpSessions;
  try {
    mcpSessions = await runtime.runPromise(EffectService(t3, McpProviderSessions.McpProviderSessions));
  } catch (error) {
    await runtime.dispose();
    throw error;
  }
  let closing = false;
  return {
    runPromise: (effect) => runtime.runPromise(effect),
    setMcpSession: (session) => runtime.runPromise(mcpSessions.set(session)),
    clearMcpSession: (threadId) => runtime.runPromise(mcpSessions.clear(threadId)),
    registerContinuationThread(threadId, onBackground) {
      if (closing || typeof threadId !== "string" || !threadId || typeof onBackground !== "function")
        throw new Error("T3 continuation thread registration is invalid");
      if (threads.has(threadId)) throw new Error("A T3 session is already registered for this app thread");
      const registration = { providerThreadId: null, pending: null, onBackground };
      threads.set(threadId, registration);
      let released = false;
      return {
        bindProviderThread(providerThreadId) {
          if (released || threads.get(threadId) !== registration) return;
          if (typeof providerThreadId !== "string" || !providerThreadId ||
            (registration.providerThreadId && registration.providerThreadId !== providerThreadId))
            throw new Error("T3 continuation provider thread does not match its open session");
          registration.providerThreadId = providerThreadId;
          if (registration.pending) {
            if (registration.pending.providerThreadId !== providerThreadId)
              throw new Error("A pending T3 continuation belongs to another provider thread");
            registration.onBackground(true);
          }
        },
        adopted(providerThreadId, pending) {
          if (released || threads.get(threadId) !== registration || !registration.pending) return;
          if (registration.providerThreadId !== providerThreadId ||
            registration.pending.providerThreadId !== providerThreadId)
            throw new Error("StartTurn cannot claim another T3 provider thread's continuation");
          if (pending) return;
          registration.pending = null;
          registration.onBackground(false);
        },
        close() {
          if (released) return;
          released = true;
          if (threads.get(threadId) !== registration) return;
          threads.delete(threadId);
          registration.pending = null;
        },
      };
    },
    async close() {
      if (closing) return;
      closing = true;
      await runtime.dispose();
    },
  };
}

function EffectService(t3, service) {
  return t3.Effect.gen(function* () { return yield* service; });
}

export function createSessionContext({ t3, configuration, providerHost, managedRuntime }) {
  const endpoint = configuration.modelEndpoint;
  const instanceId = configuration.instanceId;
  const environmentId = t3.contracts.EnvironmentId.make(`unimi-env:${randomUUID()}`);
  return async (spec, appId) => {
    const model = spec?.model;
    if (model?.route !== endpoint.route || model?.model !== endpoint.model ||
      model?.base_url !== endpoint.baseUrl || model?.proto !== endpoint.proto ||
      model?.token !== endpoint.token)
      throw fail("model_endpoint_mismatch", "Thread model does not match the issued Pi endpoint configuration");
    if (!t3.runtimeModes.includes(spec?.policy?.mode))
      throw fail("native_mode_unsupported", "Thread policy is not supported by the fixed T3 provider");
    const cwd = requiredPath(spec?.workdir, "ThreadSpec.workdir");
    const relative = path.relative(providerHost.paths.cwd, cwd);
    if (relative === ".." || relative.startsWith(`..${path.sep}`) || path.isAbsolute(relative))
      throw fail("workspace_outside_sandbox", "Thread workspace must remain inside the sandbox ProviderHost root");

    const mcpServers = spec?.mcp;
    if (!Array.isArray(mcpServers) || mcpServers.length !== 1)
      throw fail("mcp_binding_invalid", "Pi requires exactly one thread-scoped Unimi MCP server");
    const mcpServer = mcpServers[0];
    const authorization = Object.entries(mcpServer?.headers ?? {}).find(([name]) => name.toLowerCase() === "authorization")?.[1];
    let mcpUrl;
    try { mcpUrl = new URL(mcpServer?.url); }
    catch { throw fail("mcp_binding_invalid", "Unimi MCP URL is invalid"); }
    const mcpAuthority = mcpUrl.href.slice(mcpUrl.protocol.length + 2).split(/[/?#]/, 1)[0];
    if (mcpServer?.name !== "unimi" || !["http:", "https:"].includes(mcpUrl.protocol) ||
      mcpAuthority.includes("@") || mcpUrl.search || mcpUrl.hash ||
      typeof authorization !== "string" || !authorization.startsWith("Bearer ") ||
      authorization.length <= "Bearer ".length || /[\r\n]/.test(authorization))
      throw fail("mcp_binding_invalid", "Unimi MCP URL and Authorization header are required");

    const threadId = t3.contracts.ThreadId.make(appId);
    const providerSessionId = t3.contracts.ProviderSessionId.make(`provider-session:${randomUUID()}`);
    const mcpSession = {
      environmentId,
      threadId,
      providerSessionId,
      providerInstanceId: instanceId,
      endpoint: mcpServer.url,
      authorizationHeader: authorization,
      browserToolsAvailable: false,
    };
    const modelSelection = t3.createModelSelection(instanceId, endpoint.model, [
      { id: "thinking", value: endpoint.reasoning },
    ]);
    const runtimePolicy = t3.ProviderAdapter.ProviderAdapterV2RuntimePolicy.make({
      runtimeMode: spec.policy.mode,
      interactionMode: "default",
      cwd,
    });
    return {
      providerSessionId,
      modelSelection,
      runtimePolicy,
      appThread: { id: threadId, title: spec.identity || appId },
      mcpSession,
    };
  };
}
