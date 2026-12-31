import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { once } from "node:events";
import { createServer } from "node:http";
import { cp, chmod, mkdtemp, mkdir, readFile, realpath, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import test from "node:test";
import { createManagedRuntime, createPiAdapterConfiguration, createSandboxAgentScope, createSessionContext } from "./managed-runtime.mjs";
import { createSandboxProviderHost } from "./sandbox-binding.mjs";
import { createT3Factory, loadT3 } from "./t3-provider.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));
const modelToken = "model-endpoint-fixture-token";
const relayEnvironment = {
  HTTP_PROXY: "http://127.0.0.1:34123",
  HTTPS_PROXY: "http://127.0.0.1:34123",
  http_proxy: "http://127.0.0.1:34123",
  https_proxy: "http://127.0.0.1:34123",
};

async function makeConfiguration(t3, root, { route = "group/cheap" } = {}) {
  const configDir = path.join(root, "pi-config");
  const sessionDir = path.join(root, "pi-sessions");
  await Promise.all([mkdir(configDir), mkdir(sessionDir)]);
  const models = {
    providers: {
      magpie: {
        name: "Magpie",
        baseUrl: "http://127.0.0.1:3425/runs/fixture/v1",
        api: "openai-responses",
        apiKey: "$UNIMI_MODEL_API_KEY",
        authHeader: true,
        compat: { supportsReasoningEffort: true, thinkingFormat: "openai" },
        models: [{
          id: route,
          name: route,
          reasoning: true,
          contextWindow: 32768,
          maxTokens: 1024,
          thinkingLevelMap: { high: "high" },
        }],
      },
    },
  };
  await writeFile(path.join(configDir, "models.json"), `${JSON.stringify(models)}\n`);
  const environment = {
    HOME: root,
    PATH: "/usr/bin:/bin",
    PI_CODING_AGENT_DIR: configDir,
    PI_CODING_AGENT_SESSION_DIR: sessionDir,
    UNIMI_MODEL_API_KEY: modelToken,
    UNIMI_MODEL_PROVIDER: "magpie",
    UNIMI_MODEL_ID: route,
    UNIMI_MODEL_ROUTE: route,
    UNIMI_MODEL_PROTO: "openai.responses",
    UNIMI_MODEL_API: "openai-responses",
    UNIMI_MODEL_REASONING: "high",
    UNIMI_MODEL_BASE_URL: "http://127.0.0.1:3425/runs/fixture/v1",
    UNIMI_RUNTIME_SOCKET: path.join(root, "worker.sock"),
    ...relayEnvironment,
  };
  return { configuration: await createPiAdapterConfiguration({ t3, environment }), environment };
}

test("fixed T3 provider config keeps the endpoint token out of models.json and builds Pi High selection", async (t) => {
  const t3 = await loadT3(path.join(here, ".work"));
  const root = await mkdtemp(path.join(os.tmpdir(), "unimi-t3-managed-config-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  const { configuration, environment } = await makeConfiguration(t3, root);
  const modelFile = await readFile(path.join(environment.PI_CODING_AGENT_DIR, "models.json"), "utf8");
  assert.equal(modelFile.includes(modelToken), false);
  assert.equal(configuration.modelEndpoint.route, "group/cheap");
  assert.equal(configuration.modelEndpoint.model, "magpie/group/cheap");
  assert.equal(configuration.modelEndpoint.proto, "openai.responses");
  assert.equal(configuration.environment.find((entry) => entry.name === "UNIMI_MODEL_API_KEY").sensitive, true);
  assert.equal(configuration.environment.some((entry) => entry.name === "UNIMI_RUNTIME_TOKEN"), false);
  assert.equal(configuration.environment.find((entry) => entry.name === "NODE_USE_ENV_PROXY").value, "1");
  for (const name of Object.keys(relayEnvironment))
    assert.equal(configuration.environment.find((entry) => entry.name === name).value, relayEnvironment[name]);
  assert.equal(configuration.environment.some(({ name }) => ["NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy"].includes(name)), false);
  await assert.rejects(createPiAdapterConfiguration({
    t3,
    environment: { ...environment, HTTP_PROXY: "http://fixture-user@127.0.0.1:34123" },
  }), /unauthenticated loopback HTTP address/);
  await assert.rejects(createPiAdapterConfiguration({
    t3,
    environment: { ...environment, NO_PROXY: "*" },
  }), /NO_PROXY is forbidden/);

  const sessionContext = createSessionContext({
    t3,
    configuration,
    providerHost: { paths: { cwd: path.join(root, "workspace") } },
  });
  const appId = "thread:fixture";
  const context = await sessionContext({
    identity: "agent:fixture",
    workdir: path.join(root, "workspace", "project"),
    model: {
      route: "group/cheap",
      model: "magpie/group/cheap",
      base_url: configuration.modelEndpoint.baseUrl,
      proto: configuration.modelEndpoint.proto,
      token: modelToken,
    },
    policy: { mode: "approval-required", sandbox: "bwrap" },
    mcp: [{ name: "unimi", url: "http://127.0.0.1:9000/mcp", headers: { Authorization: "Bearer mcp-fixture" } }],
  }, appId);
  assert.equal(context.modelSelection.model, "magpie/group/cheap");
  assert.deepEqual(context.modelSelection.options, [{ id: "thinking", value: "high" }]);
  assert.equal(context.mcpSession.threadId, appId);
  assert.equal(context.mcpSession.authorizationHeader, "Bearer mcp-fixture");
  await assert.rejects(sessionContext({ model: { ...configuration.modelEndpoint, route: "other/route" } }, appId),
    { reason: "model_endpoint_mismatch" });
  await assert.rejects(sessionContext({
    workdir: path.join(root, "workspace", "project"),
    model: {
      route: "group/cheap", model: "magpie/group/cheap",
      base_url: configuration.modelEndpoint.baseUrl, proto: configuration.modelEndpoint.proto, token: modelToken,
    },
    policy: { mode: "approval-required" },
    mcp: [{ name: "other", url: "http://127.0.0.1:9000/mcp", headers: { Authorization: "Bearer mcp-fixture" } }],
  }, appId), { reason: "mcp_binding_invalid" });
  assert.throws(() => createSandboxAgentScope({
    t3,
    socketPath: "/fixture/scope.sock",
    helperPath: "/fixture/unimi-sandbox",
    platform: "darwin",
  }), { reason: "agent_scope_unsupported" });
});

test("model route is carried from the issued selection without a runtime constant", async (t) => {
  const t3 = await loadT3(path.join(here, ".work"));
  const root = await mkdtemp(path.join(os.tmpdir(), "unimi-t3-route-selection-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  const { configuration } = await makeConfiguration(t3, root, { route: "group/test" });
  assert.equal(configuration.modelEndpoint.route, "group/test");
  assert.equal(configuration.modelEndpoint.model, "magpie/group/test");
  assert.equal(configuration.modelEndpoint.proto, "openai.responses");
});

test("bridge trusts the issued selection and does not reread models.json", async (t) => {
  const t3 = await loadT3(path.join(here, ".work"));
  const root = await mkdtemp(path.join(os.tmpdir(), "unimi-t3-selection-only-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  const { environment } = await makeConfiguration(t3, root, { route: "group/test" });
  await rm(path.join(environment.PI_CODING_AGENT_DIR, "models.json"));
  const { modelEndpoint } = await createPiAdapterConfiguration({ t3, environment });
  assert.equal(modelEndpoint.route, "group/test");
  assert.equal(modelEndpoint.baseUrl, environment.UNIMI_MODEL_BASE_URL);
});

test("read-only Pi config fails before session preparation with the underlying filesystem cause", async (t) => {
  const t3 = await loadT3(path.join(here, ".work"));
  const root = await mkdtemp(path.join(os.tmpdir(), "unimi-t3-readonly-config-"));
  const { environment } = await makeConfiguration(t3, root);
  t.after(async () => {
    await chmod(environment.PI_CODING_AGENT_DIR, 0o700).catch(() => {});
    await rm(root, { recursive: true, force: true });
  });
  await chmod(environment.PI_CODING_AGENT_DIR, 0o500);
  await assert.rejects(createPiAdapterConfiguration({ t3, environment }), (error) => {
    assert.match(String(error?.message), /Pi config directory must be writable/);
    assert.match(String(error?.cause?.message ?? error?.message), /(EACCES|EROFS)/);
    return true;
  });
});

test("managed T3 runtime refuses a missing ProviderHost service", async () => {
  const t3 = await loadT3(path.join(here, ".work"));
  await assert.rejects(createManagedRuntime({
    t3,
    environment: {},
    providerHost: {},
    agentScope: {},
  }), /complete fixed T3 ProviderHost service/);
});

test("sandbox ProviderHost binds paths under private HOME and exposes explicit Pi-only policies", async (t) => {
  const t3 = await loadT3(path.join(here, ".work"));
  const root = await mkdtemp(path.join(os.tmpdir(), "unimi-t3-provider-host-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  const home = path.join(root, "home");
  const workspace = path.join(root, "workspace");
  const config = path.join(root, "run", "pi");
  const session = path.join(home, "sessions", "thread");
  await Promise.all([
    mkdir(home, { mode: 0o700 }),
    mkdir(workspace),
    mkdir(config, { recursive: true, mode: 0o700 }),
    mkdir(session, { recursive: true, mode: 0o700 }),
  ]);
  await chmod(config, 0o500);
  const host = await createSandboxProviderHost({
    t3,
    cwd: workspace,
    environment: { HOME: home, PI_CODING_AGENT_DIR: config, PI_CODING_AGENT_SESSION_DIR: session },
  });
  assert.equal(host.paths.cwd, workspace);
  assert.equal(host.paths.baseDir, await realpath(home));
  for (const name of ["stateDir", "providerStatusCacheDir", "attachmentsDir"])
    assert.equal(path.relative(host.paths.baseDir, host.paths[name]).startsWith(".."), false);
  const settings = await t3.Effect.runPromise(host.settings.get);
  const expectedSettings = structuredClone(t3.contracts.DEFAULT_SERVER_SETTINGS);
  expectedSettings.enableProviderUpdateChecks = false;
  assert.deepEqual(settings, expectedSettings);
  assert.equal(Object.isFrozen(settings), true);
  assert.equal(settings.enableProviderUpdateChecks, false);
  assert.equal(await t3.Effect.runPromise(host.shouldRunBackgroundWork({ type: "diagnostics" })), false);
  assert.equal(host.resolveAttachmentPath({ id: "not-mounted", type: "file" }), null);
  await assert.rejects(t3.Effect.runPromise(host.credentials("pi", "magpie")), /Could not get stored provider credentials/);
});

test("managed runtime retains continuation requests for their creator thread without dispatching them", async (t) => {
  const t3 = await loadT3(path.join(here, ".work"));
  const root = await mkdtemp(path.join(os.tmpdir(), "unimi-t3-continuation-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  const home = path.join(root, "home");
  const workspace = path.join(root, "workspace");
  const config = path.join(root, "pi-config");
  const session = path.join(root, "pi-sessions");
  await Promise.all([
    mkdir(home, { mode: 0o700 }), mkdir(workspace), mkdir(config), mkdir(session),
  ]);
  const providerHost = await createSandboxProviderHost({
    t3,
    cwd: workspace,
    environment: { HOME: home, PI_CODING_AGENT_DIR: config, PI_CODING_AGENT_SESSION_DIR: session },
  });
  const scope = Object.fromEntries(["wrap", "stop", "kill", "oomKilled", "clear"].map((name) => [name, () => t3.Effect.void]));
  const managed = await createManagedRuntime({
    t3,
    environment: { HOME: home, PATH: "/usr/bin:/bin", ...relayEnvironment },
    providerHost,
    agentScope: scope,
  });
  t.after(() => managed.close());

  const projected = [];
  const registration = managed.registerContinuationThread("thread:creator", (pending) => projected.push(pending));
  registration.bindProviderThread("provider-thread:1");
  let dispatchCalls = 0;
  let clearCalls = 0;
  const request = {
    threadId: "thread:creator",
    providerThreadId: "provider-thread:1",
    driver: t3.metadata.driver,
    detail: null,
    delivery: "adapter_buffered",
    dispatchIfCurrent: () => { dispatchCalls++; throw new Error("must not dispatch autonomously"); },
    clearIfCurrent: () => { clearCalls++; throw new Error("must not clear autonomously"); },
  };
  const offer = t3.Effect.gen(function* () {
    const service = yield* t3.ProviderContinuationRequests.ProviderContinuationRequests;
    yield* service.offer(request);
  });
  await managed.runPromise(offer);
  await managed.runPromise(offer);
  assert.deepEqual(projected, [true]);
  registration.adopted("provider-thread:1", true);
  assert.deepEqual(projected, [true]);
  registration.adopted("provider-thread:1", false);
  assert.deepEqual(projected, [true, false]);
  assert.equal(dispatchCalls, 0);
  assert.equal(clearCalls, 0);
  await managed.runPromise(offer);
  assert.deepEqual(projected, [true, false, true]);

  registration.close();
  assert.deepEqual(projected, [true, false, true]);
});

test("fixed T3 adapter creation reads capabilities without opening a provider session", async (t) => {
  const t3 = await loadT3(path.join(here, ".work"));
  const root = await mkdtemp(path.join(os.tmpdir(), "unimi-t3-capabilities-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  const home = path.join(root, "home");
  const workspace = path.join(root, "workspace");
  const configDir = path.join(root, "pi-config");
  const sessionDir = path.join(root, "pi-sessions");
  await Promise.all([
    mkdir(home, { mode: 0o700 }), mkdir(workspace),
  ]);
  const { configuration, environment } = await makeConfiguration(t3, root);
  const providerHost = await createSandboxProviderHost({
    t3,
    cwd: workspace,
    environment: {
      ...environment,
      HOME: home,
      PI_CODING_AGENT_DIR: configDir,
      PI_CODING_AGENT_SESSION_DIR: sessionDir,
    },
  });
  const agentScope = Object.fromEntries(["wrap", "stop", "kill", "oomKilled", "clear"].map((name) => [name, () => t3.Effect.void]));
  const managedRuntime = await createManagedRuntime({
    t3,
    environment: { HOME: home, PATH: "/usr/bin:/bin", ...relayEnvironment },
    modelKey: modelToken,
    providerHost,
    agentScope,
  });
  t.after(() => managedRuntime.close());
  const childEnvironment = await managedRuntime.runPromise(t3.Effect.gen(function* () {
    return yield* t3.HostProcess.Environment;
  }));
  assert.equal(childEnvironment.UNIMI_MODEL_API_KEY, modelToken);
  assert.equal(childEnvironment.UNIMI_RUNTIME_TOKEN, undefined);
  const factory = await createT3Factory({
    t3,
    managedRuntime,
    configuration,
    sessionContext: createSessionContext({ t3, configuration, providerHost, managedRuntime }),
  });
  assert.equal(factory.ready, true);
  assert.equal(factory.metadata.driver, "pi");
  assert.equal(factory.caps.turns.background_work, true);
  assert.ok(Array.isArray(factory.caps.approvals.native_modes));

  const unreadyFactory = await createT3Factory({ t3 });
  assert.equal(unreadyFactory.ready, false);
  assert.equal(unreadyFactory.caps.turns.background_work, false);
});

test("Node worker and Pi child fetch through the injected relay", { timeout: 5000 }, async (t) => {
  const requests = [];
  const proxy = createServer((request, response) => {
    requests.push(`HTTP ${request.url}`);
    response.end(`relayed:${request.url}`);
  });
  proxy.on("connect", (request, socket) => {
    requests.push(`CONNECT ${request.url}`);
    socket.end("HTTP/1.1 502 Fixture HTTPS tunnel observed\r\nConnection: close\r\n\r\n");
  });
  await new Promise((resolve) => proxy.listen(0, "127.0.0.1", resolve));
  t.after(async () => {
    proxy.closeAllConnections();
    await new Promise((resolve) => proxy.close(resolve));
  });
  const address = `http://127.0.0.1:${proxy.address().port}`;
  const target = "http://model-fake.invalid/v1";
  const environment = { PATH: process.env.PATH };
  for (const name of Object.keys(relayEnvironment)) environment[name] = address;
  for (const name of ["NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy", "NODE_OPTIONS", "NODE_USE_ENV_PROXY"])
    delete environment[name];

  const moduleUrl = new URL("./managed-runtime.mjs", import.meta.url).href;
  const workerSource = `import { installNodeProxy } from ${JSON.stringify(moduleUrl)};
const environment = ["HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"].map((name) => ({ name, value: process.env[name] }));
installNodeProxy({ environment });
const response = await fetch(${JSON.stringify(target)});
console.log(await response.text());
try { await fetch("https://model-fake.invalid/v1"); } catch { console.log("https-proxy-observed"); }`;
  const worker = spawn(process.execPath, ["--input-type=module", "-e", workerSource], {
    env: environment,
    stdio: ["ignore", "pipe", "pipe"],
  });
  let workerStdout = "", workerStderr = "";
  worker.stdout.setEncoding("utf8").on("data", (chunk) => { workerStdout += chunk; });
  worker.stderr.setEncoding("utf8").on("data", (chunk) => { workerStderr += chunk; });
  const [workerCode] = await once(worker, "close");
  assert.equal(workerCode, 0, workerStderr);
  assert.match(workerStdout, /relayed:http:\/\/model-fake\.invalid\/v1/);
  assert.match(workerStdout, /https-proxy-observed/);

  const childSource = `const response = await fetch(${JSON.stringify(target)}); console.log(await response.text());
try { await fetch("https://model-fake.invalid/v1"); } catch { console.log("https-proxy-observed"); }`;
  const child = spawn(process.execPath, ["--input-type=module", "-e", childSource], {
    env: { ...environment, NODE_USE_ENV_PROXY: "1" },
    stdio: ["ignore", "pipe", "pipe"],
  });
  let childStdout = "", childStderr = "";
  child.stdout.setEncoding("utf8").on("data", (chunk) => { childStdout += chunk; });
  child.stderr.setEncoding("utf8").on("data", (chunk) => { childStderr += chunk; });
  const [childCode] = await once(child, "close");
  assert.equal(childCode, 0, childStderr);
  assert.match(childStdout, /relayed:http:\/\/model-fake\.invalid\/v1/);
  assert.match(childStdout, /https-proxy-observed/);
  assert.deepEqual(requests, [
    "HTTP http://model-fake.invalid/v1",
    "CONNECT model-fake.invalid:443",
    "HTTP http://model-fake.invalid/v1",
    "CONNECT model-fake.invalid:443",
  ]);
});

test("private Pi skills load offline without project skills or global configuration", {
  skip: process.env.UNIMI_TEST_PI !== "1", timeout: 20000,
}, async (t) => {
  const root = await mkdtemp(path.join(os.tmpdir(), "unimi-skills-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  const { configuration, environment } = await makeConfiguration({
    AdapterDriver: { defaultConfig: () => ({}) },
    contracts: { ProviderInstanceId: { make: (id) => id } },
  }, root);
  await cp(path.resolve(here, "../../runtime-agent-env/skills"), path.join(root, "skills"), { recursive: true });
  const cwd = path.join(root, "work");
  for (const base of [path.join(cwd, ".pi"), path.join(root, ".agents")]) {
    const dir = path.join(base, "skills", "ignored");
    await mkdir(dir, { recursive: true });
    await writeFile(path.join(dir, "SKILL.md"), "---\nname: ignored\ndescription: untrusted\n---\n");
  }
  const [flags, skillPath] = configuration.config.launchArgs.split(" --skill ");
  assert.doesNotMatch(flags, /--(?:no-tools|no-builtin-tools|exclude-tools)/);
  const pi = spawn("pi", ["--mode", "rpc", "--offline", "--no-session", ...flags.split(" "), "--skill", JSON.parse(skillPath)], {
    cwd, env: {
      HOME: root, PATH: process.env.PATH, PI_SKIP_VERSION_CHECK: "1", PI_TELEMETRY: "0",
      PI_CODING_AGENT_DIR: environment.PI_CODING_AGENT_DIR,
      PI_CODING_AGENT_SESSION_DIR: environment.PI_CODING_AGENT_SESSION_DIR,
    },
  });
  t.after(() => { if (pi.exitCode === null) pi.kill(); });
  const done = once(pi, "close");
  let commands, stderr = "";
  pi.stderr.on("data", (b) => { stderr += b; });
  const lines = createInterface({ input: pi.stdout });
  pi.stdin.write('{"type":"get_commands"}\n');
  for await (const line of lines) {
    const event = JSON.parse(line);
    if (event.command === "get_commands") {
      commands = event.data.commands;
      pi.stdin.write('{"type":"bash","command":"printf native-ok > result.txt"}\n');
    } else if (event.command === "bash") {
      assert.equal(event.success, true, event.error);
      pi.stdin.end();
    }
  }
  const [code] = await done;
  assert.equal(code, 0, stderr);
  assert.deepEqual(commands.filter((c) => c.source === "skill").map((c) => c.name).sort(),
    ["skill:unimi-checkpoint", "skill:unimi-run"]);
  assert.equal(await readFile(path.join(cwd, "result.txt"), "utf8"), "native-ok");
});
