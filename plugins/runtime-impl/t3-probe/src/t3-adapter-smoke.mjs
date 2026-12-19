import { mkdtemp, mkdir, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

import * as NodeServices from "@effect/platform-node/NodeServices";
import {
  NodeId,
  ProviderInstanceId,
  ProviderSessionId,
  RunAttemptId,
  RunId,
  ThreadId,
} from "@t3tools/contracts";
import * as IdAllocator from "@t3tools/provider-core/server/IdAllocator";
import * as McpProviderSessions from "@t3tools/provider-core/server/McpProviderSessions";
import * as ProviderAdapter from "@t3tools/provider-core/server/ProviderAdapter";
import * as ProviderContinuationRequests from "@t3tools/provider-core/server/ProviderContinuationRequests";
import * as ProviderHost from "@t3tools/provider-core/server/ProviderHost";
import { PiAdapterV2Driver } from "@t3tools/provider-pi/server";
import * as HostProcess from "@t3tools/shared/HostProcess";
import { createModelSelection } from "@t3tools/shared/model";
import * as DateTime from "effect/DateTime";
import * as Effect from "effect/Effect";
import * as Layer from "effect/Layer";
import * as Queue from "effect/Queue";
import * as Stream from "effect/Stream";

const probePackageDir = path.dirname(fileURLToPath(import.meta.url));
const probeRoot = path.resolve(probePackageDir, "../../..");
const piBin = path.join(probeRoot, "node_modules/.bin/pi");
const providerId = "magpie";
const modelId = "group/cheap";
const modelSlug = `${providerId}/${modelId}`;
const reasoning = "high";
const sentinel = "PI_T3_ADAPTER_MAGPIE_OK";
const instanceId = ProviderInstanceId.make("pi-t3-adapter-smoke");
const threadId = ThreadId.make("thread:pi-t3-adapter-smoke");
const providerSessionId = ProviderSessionId.make("provider-session:pi-t3-adapter-smoke");
const modelSelection = createModelSelection(instanceId, modelSlug, [
  { id: "thinking", value: reasoning },
]);
const launchArgs = [
  "--offline",
  "--no-approve",
  "--no-extensions",
  "--no-tools",
  "--exclude-tools=*",
  "--no-skills",
  "--no-prompt-templates",
  "--no-context-files",
  "--no-mcp",
].join(" ");

const apiKey = process.env.MAGPIE_API_KEY;
if (process.argv.includes("--run") && (!apiKey || apiKey.length === 0)) {
  throw new Error("Set MAGPIE_API_KEY in the invoking environment.");
}

const tempRoot = await mkdtemp(path.join(os.tmpdir(), "unimi-t3-pi-adapter-"));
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
    (dir) => mkdir(dir, { recursive: true }),
  ),
);

const isolatedEnvironment = {
  HOME: home,
  PATH: [path.dirname(process.execPath), "/usr/bin", "/bin", "/usr/sbin", "/sbin"].join(path.delimiter),
  TMPDIR: temporaryDir,
  PI_CODING_AGENT_DIR: agentDir,
  PI_CODING_AGENT_SESSION_DIR: sessionDir,
  PI_OFFLINE: "1",
  PI_TELEMETRY: "0",
  ...(apiKey ? { MAGPIE_API_KEY: apiKey } : {}),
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
  ProviderContinuationRequests.layer,
  Layer.succeed(ProviderHost.ProviderHost, host),
);

if (apiKey) {
  await writeFile(
    path.join(agentDir, "models.json"),
    `${JSON.stringify(
      {
        $schema: "https://pi.dev/schemas/models.schema.json",
        providers: {
          [providerId]: {
            name: "Magpie",
            baseUrl: "http://127.0.0.1:3425/v1",
            api: "openai-completions",
            apiKey: "${MAGPIE_API_KEY}",
            authHeader: true,
            compat: { supportsReasoningEffort: true, thinkingFormat: "openai" },
            models: [
              {
                id: modelId,
                name: "Cheap",
                reasoning: true,
                contextWindow: 32768,
                maxTokens: 1024,
                thinkingLevelMap: { [reasoning]: reasoning },
              },
            ],
          },
        },
      },
      null,
      2,
    )}\n`,
    { mode: 0o600 },
  );
}

const program = Effect.scoped(
  Effect.gen(function* () {
    const adapter = yield* PiAdapterV2Driver.create({
      instanceId,
      displayName: "Pi T3 adapter smoke",
      accentColor: undefined,
      environment: [],
      enabled: true,
      config: {
        ...PiAdapterV2Driver.defaultConfig(),
        enabled: true,
        binaryPath: piBin,
        launchArgs,
        customModels: [modelSlug],
      },
    });
    const capabilities = yield* adapter.getCapabilities();
    const runtimePolicy = ProviderAdapter.ProviderAdapterV2RuntimePolicy.make({
      runtimeMode: "approval-required",
      interactionMode: "default",
      cwd: workdir,
    });
    const runtime = yield* adapter.openSession({
      threadId,
      providerSessionId,
      modelSelection,
      runtimePolicy,
    });
    const events = yield* Queue.unbounded();
    yield* runtime.events.pipe(
      Stream.runForEach((event) => Queue.offer(events, event)),
      Effect.forkScoped,
    );
    const providerThread = yield* runtime.ensureThread({ threadId, modelSelection, runtimePolicy });

    if (!process.argv.includes("--run")) {
      const snapshot = yield* runtime.readThreadSnapshot({ providerThread });
      return {
        adapter: "t3-provider-pi",
        provider: runtime.driver,
        canReadThreadSnapshot: capabilities.threads.canReadThreadSnapshot,
        snapshotMessageCount: snapshot.messages.length,
        modelCalls: 0,
        toolsExcluded: true,
        agentScope: "default-pass-through; not a sandbox",
      };
    }

    const now = yield* DateTime.now;
    const runId = RunId.make(`run:${threadId}:1`);
    const appThread = {
      createdBy: "user",
      creationSource: "web",
      id: threadId,
      projectId: "project:fixture:t3-pi-smoke",
      title: "Pi T3 adapter smoke",
      providerInstanceId: instanceId,
      modelSelection,
      runtimeMode: "approval-required",
      interactionMode: "default",
      branch: null,
      worktreePath: null,
      activeProviderThreadId: null,
      lineage: { parentThreadId: null, relationshipToParent: null, rootThreadId: threadId },
      forkedFrom: null,
      createdAt: now,
      updatedAt: now,
      archivedAt: null,
      settledOverride: null,
      settledAt: null,
      lastVisitedAt: null,
      deletedAt: null,
    };

    yield* runtime.startTurn({
      appThread,
      threadId,
      runId,
      runOrdinal: 1,
      providerTurnOrdinal: 1,
      attemptId: RunAttemptId.make(`run-attempt:${runId}:1`),
      rootNodeId: NodeId.make(`node:${runId}:root`),
      providerThread,
      message: {
        messageId: `message:${threadId}:1`,
        text: `Reply with exactly ${sentinel}. Do not use tools.`,
        attachments: [],
        createdBy: "user",
        creationSource: "web",
      },
      modelSelection,
      runtimePolicy,
    });

    let terminal;
    while (true) {
      const event = yield* Queue.take(events);
      if (
        event.type === "runtime_request.updated" &&
        event.runtimeRequest.status === "pending"
      ) {
        return yield* Effect.fail(new Error("T3 adapter requested a tool approval; smoke stopped."));
      }
      if (
        event.type === "provider_turn.updated" &&
        event.providerTurn.status !== "running"
      ) {
        terminal = event.providerTurn.status;
        break;
      }
      if (event.type === "turn.terminal") {
        terminal = event.status;
        break;
      }
    }
    if (terminal !== "completed") {
      return yield* Effect.fail(new Error(`T3 adapter turn finished as ${terminal}.`));
    }

    const snapshot = yield* runtime.readThreadSnapshot({ providerThread });
    const assistantText = snapshot.messages
      .filter((message) => message.role === "assistant")
      .map((message) => message.text)
      .join("\n");
    if (!assistantText.includes(sentinel)) {
      return yield* Effect.fail(new Error("T3 adapter snapshot did not contain the smoke sentinel."));
    }
    return {
      ok: true,
      adapter: "t3-provider-pi",
      provider: runtime.driver,
      model: modelSlug,
      reasoning,
      completed: terminal === "completed",
      sentinelMatched: true,
      promptSubmissions: 1,
      toolsExcluded: true,
      agentScope: "default-pass-through; not a sandbox",
    };
  }).pipe(
    Effect.provideService(HostProcess.Environment, isolatedEnvironment),
    Effect.timeout("90 seconds"),
  ),
).pipe(Effect.provide(services));

try {
  const result = await Effect.runPromise(program);
  console.log(JSON.stringify(result));
} catch (error) {
  const rawMessage = String(error?.message ?? "unknown error");
  const message = apiKey ? rawMessage.replaceAll(apiKey, "[redacted]") : rawMessage;
  console.log(JSON.stringify({ ok: false, error: message.slice(0, 400) }));
  process.exitCode = 1;
} finally {
  await rm(tempRoot, { recursive: true, force: true });
}
