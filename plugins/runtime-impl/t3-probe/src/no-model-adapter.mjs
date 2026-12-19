import { mkdtemp, mkdir, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

import * as NodeServices from "@effect/platform-node/NodeServices";
import {
  ProviderInstanceId,
  ProviderSessionId,
  ThreadId,
} from "@t3tools/contracts";
import * as IdAllocator from "@t3tools/provider-core/server/IdAllocator";
import * as McpProviderSessions from "@t3tools/provider-core/server/McpProviderSessions";
import * as ProviderAdapter from "@t3tools/provider-core/server/ProviderAdapter";
import * as ProviderHost from "@t3tools/provider-core/server/ProviderHost";
import { PiAdapterV2Driver } from "@t3tools/provider-pi/server";
import * as HostProcess from "@t3tools/shared/HostProcess";
import * as Effect from "effect/Effect";
import * as Layer from "effect/Layer";

const probePackageDir = path.dirname(fileURLToPath(import.meta.url));
const probeRoot = path.resolve(probePackageDir, "../../..");
const piBin = path.join(probeRoot, "node_modules/.bin/pi");
const instanceId = ProviderInstanceId.make("pi-extraction-probe");
const threadId = ThreadId.make("thread:pi-extraction-probe");
const providerSessionId = ProviderSessionId.make("provider-session:pi-extraction-probe");

const tempRoot = await mkdtemp(path.join(os.tmpdir(), "unimi-pi-no-model-"));
const home = path.join(tempRoot, "home");
const workdir = path.join(tempRoot, "work");
const stateDir = path.join(tempRoot, "state");
const sessionDir = path.join(tempRoot, "sessions");
const agentDir = path.join(tempRoot, "pi-agent");
const statusCacheDir = path.join(tempRoot, "provider-cache");
const attachmentsDir = path.join(tempRoot, "attachments");
const temporaryDir = path.join(tempRoot, "tmp");

await Promise.all(
  [home, workdir, stateDir, sessionDir, agentDir, statusCacheDir, attachmentsDir, temporaryDir].map(
    (directory) => mkdir(directory, { recursive: true }),
  ),
);

const isolatedEnvironment = {
  HOME: home,
  PATH: [
    path.dirname(process.execPath),
    "/usr/bin",
    "/bin",
    "/usr/sbin",
    "/sbin",
  ].join(path.delimiter),
  TMPDIR: temporaryDir,
  PI_CODING_AGENT_DIR: agentDir,
  PI_CODING_AGENT_SESSION_DIR: sessionDir,
  PI_OFFLINE: "1",
  PI_SKIP_VERSION_CHECK: "1",
  PI_TELEMETRY: "0",
};

const host = {
  paths: {
    cwd: workdir,
    baseDir: tempRoot,
    stateDir,
    providerStatusCacheDir: statusCacheDir,
    attachmentsDir,
  },
  resolveAttachmentPath: () => null,
};

const services = Layer.mergeAll(
  NodeServices.layer,
  IdAllocator.layer,
  McpProviderSessions.layer,
  Layer.succeed(ProviderHost.ProviderHost, host),
);

const program = Effect.scoped(
  Effect.gen(function* () {
    const adapter = yield* PiAdapterV2Driver.create({
      instanceId,
      displayName: "Pi extraction probe",
      accentColor: undefined,
      environment: [],
      enabled: true,
      config: {
        ...PiAdapterV2Driver.defaultConfig(),
        enabled: true,
        binaryPath: piBin,
        launchArgs: "--offline",
      },
    });

    const capabilities = yield* adapter.getCapabilities();
    const runtimePolicy = ProviderAdapter.ProviderAdapterV2RuntimePolicy.make({
      runtimeMode: "full-access",
      interactionMode: "default",
      cwd: workdir,
    });
    const modelSelection = { instanceId, model: "default" };
    const runtime = yield* adapter.openSession({
      threadId,
      providerSessionId,
      modelSelection,
      runtimePolicy,
    });
    const providerThread = yield* runtime.ensureThread({
      threadId,
      modelSelection,
      runtimePolicy,
    });
    const snapshot = yield* runtime.readThreadSnapshot({ providerThread });
    const nativePath = providerThread.nativeThreadRef?.nativeId;
    if (typeof nativePath !== "string") {
      return yield* Effect.fail(new Error("Pi did not return a native session path."));
    }
    const relativeSessionPath = path.relative(sessionDir, nativePath);
    if (relativeSessionPath.startsWith("../") || path.isAbsolute(relativeSessionPath)) {
      return yield* Effect.fail(new Error("Pi session escaped the isolated session directory."));
    }

    return {
      adapterImported: true,
      provider: runtime.driver,
      canReadThreadSnapshot: capabilities.threads.canReadThreadSnapshot,
      nativeSessionFileIsolated: true,
      snapshotProviderThread: snapshot.providerThread.id,
      snapshotMessageCount: snapshot.messages.length,
      modelCalls: 0,
    };
  }).pipe(
    Effect.provideService(HostProcess.Environment, isolatedEnvironment),
    Effect.timeout("30 seconds"),
  ),
).pipe(Effect.provide(services));

try {
  const result = await Effect.runPromise(program);
  console.log(JSON.stringify(result));
} finally {
  await rm(tempRoot, { recursive: true, force: true });
}
