import path from "node:path";
import { fileURLToPath } from "node:url";
import { consumeRuntimeEnvironment, connectSupervisedWorker } from "./worker.mjs";
import { createT3Factory, loadT3 } from "./t3-provider.mjs";
import { createSandboxT3Binding } from "./sandbox-binding.mjs";
import {
  createManagedRuntime,
  createPiAdapterConfiguration,
  createSessionContext,
  installNodeProxy,
} from "./managed-runtime.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));

async function runPreparedWorker({ environment, credentials, binding, signal, t3, configuration }) {
  const managedRuntime = await createManagedRuntime({
    t3,
    environment,
    modelKey: configuration.modelEndpoint.token,
    providerHost: binding.providerHost,
    agentScope: binding.agentScope,
  });
  let worker;
  try {
    const sessionContext = createSessionContext({ t3, configuration, providerHost: binding.providerHost });
    const factory = await createT3Factory({ t3, managedRuntime, configuration, sessionContext });
    worker = await connectSupervisedWorker({
      socketPath: credentials.socketPath,
      token: credentials.token,
      instance: binding.instance ?? "runtime-t3",
      factory,
      signal,
    });
    return await worker.closed;
  } finally {
    const cleanupErrors = [];
    if (worker) try { await worker.close(); } catch (error) { cleanupErrors.push(error); }
    try { await managedRuntime.close(); } catch (error) { cleanupErrors.push(error); }
    if (cleanupErrors.length > 0) throw new AggregateError(cleanupErrors, "T3 worker cleanup failed");
  }
}

// broker token 的删除必须发生在加载服务模块与固定 T3 provider 之前。
export async function startT3Worker({
  environment = process.env,
  binding,
  mirrorRoot = path.join(here, ".work"),
  signal,
} = {}) {
  const credentials = consumeRuntimeEnvironment(environment);
  const t3 = await loadT3(mirrorRoot);
  let configuration;
  try {
    configuration = await createPiAdapterConfiguration({ t3, environment });
  } finally {
    delete environment.UNIMI_MODEL_API_KEY;
  }
  installNodeProxy(configuration);
  const scopeSocketPath = environment.UNIMI_T3_SCOPE_SOCKET_PATH;
  const scopeHelperPath = environment.UNIMI_T3_SCOPE_HELPER_PATH;
  delete environment.UNIMI_T3_SCOPE_SOCKET_PATH;
  delete environment.UNIMI_T3_SCOPE_HELPER_PATH;
  const sandboxBinding = binding ?? await createSandboxT3Binding({
    t3,
    environment,
    scopeSocketPath,
    scopeHelperPath,
  });
  return runPreparedWorker({ environment, credentials, binding: sandboxBinding, signal, t3, configuration });
}

async function main() {
  const environment = process.env;
  const shutdown = new AbortController();
  const abort = () => shutdown.abort();
  process.once("SIGINT", abort);
  process.once("SIGTERM", abort);
  try {
    await startT3Worker({ environment, signal: shutdown.signal });
  } finally {
    process.removeListener("SIGINT", abort);
    process.removeListener("SIGTERM", abort);
  }
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main().catch((error) => {
    process.stderr.write(`runtime-t3 worker startup failed: ${error instanceof Error ? error.message : "unknown error"}\n`);
    process.exitCode = 1;
  });
}
