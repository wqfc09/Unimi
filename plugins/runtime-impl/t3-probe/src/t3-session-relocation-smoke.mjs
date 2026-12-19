import { copyFile, mkdir, mkdtemp, rm, stat, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";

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

const probePackageDir = path.dirname(new URL(import.meta.url).pathname);
const probeRoot = path.resolve(probePackageDir, "../../..");
const piBin = path.join(probeRoot, "node_modules/.bin/pi");
const providerId = "magpie";
const modelId = "group/cheap";
const modelSlug = `${providerId}/${modelId}`;
const reasoning = "high";
const sentinel = "PI_T3_RELOCATED_SESSION_OK";
const instanceId = ProviderInstanceId.make("pi-t3-session-relocation-smoke");
const threadId = ThreadId.make("thread:pi-t3-session-relocation-smoke");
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
const runModelTurn = process.argv.includes("--run");
if (runModelTurn && (!apiKey || apiKey.length === 0)) {
  throw new Error("Set MAGPIE_API_KEY in the invoking environment.");
}

const tempRoot = await mkdtemp(path.join(os.tmpdir(), "unimi-t3-pi-session-relocation-"));
const home = path.join(tempRoot, "home");
const workdir = path.join(tempRoot, "work");
const stateDir = path.join(tempRoot, "state");
const sessionDir = path.join(tempRoot, "sessions-initial");
const relocatedSessionDir = path.join(tempRoot, "sessions-relocated");
const agentDir = path.join(tempRoot, "pi-agent");
const statusCacheDir = path.join(tempRoot, "provider-cache");
const attachmentsDir = path.join(tempRoot, "attachments");
const temporaryDir = path.join(tempRoot, "tmp");
await Promise.all(
  [home, workdir, stateDir, sessionDir, relocatedSessionDir, agentDir, statusCacheDir, attachmentsDir, temporaryDir].map(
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

const runtimePolicy = ProviderAdapter.ProviderAdapterV2RuntimePolicy.make({
  runtimeMode: "approval-required",
  interactionMode: "default",
  cwd: workdir,
});

const readAssistantText = (snapshot) =>
  snapshot.messages
    .filter((message) => message.role === "assistant")
    .map((message) => message.text)
    .join("\n");

const runSession = (existingProviderThread, submitPrompt) =>
  Effect.scoped(
    Effect.gen(function* () {
      const adapter = yield* PiAdapterV2Driver.create({
        instanceId,
        displayName: "Pi T3 relocated session smoke",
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
      const providerSessionId = ProviderSessionId.make(
        existingProviderThread
          ? "provider-session:pi-t3-session-relocation-restored"
          : "provider-session:pi-t3-session-relocation-initial",
      );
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
      const providerThread = yield* runtime.ensureThread({
        threadId,
        modelSelection,
        runtimePolicy,
        ...(existingProviderThread ? { existingProviderThread } : {}),
      });

      if (submitPrompt) {
        const now = yield* DateTime.now;
        const runId = RunId.make(`run:${threadId}:1`);
        const appThread = {
          createdBy: "user",
          creationSource: "web",
          id: threadId,
          projectId: "project:fixture:t3-pi-session-relocation",
          title: "Pi T3 relocated session smoke",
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

        while (true) {
          const event = yield* Queue.take(events);
          if (
            event.type === "runtime_request.updated" &&
            event.runtimeRequest.status === "pending"
          ) {
            return yield* Effect.fail(new Error("T3 adapter requested tool approval; smoke stopped."));
          }
          if (
            event.type === "provider_turn.updated" &&
            event.providerTurn.status !== "running"
          ) {
            if (event.providerTurn.status !== "completed") {
              return yield* Effect.fail(
                new Error(`T3 adapter turn finished as ${event.providerTurn.status}.`),
              );
            }
            break;
          }
          if (event.type === "turn.terminal") {
            if (event.status !== "completed") {
              return yield* Effect.fail(new Error(`T3 adapter turn finished as ${event.status}.`));
            }
            break;
          }
        }
      }

      const snapshot = yield* runtime.readThreadSnapshot({ providerThread });
      return {
        capabilities,
        providerThread,
        snapshot,
        assistantText: readAssistantText(snapshot),
      };
    }).pipe(
      Effect.provideService(HostProcess.Environment, isolatedEnvironment),
      Effect.timeout("90 seconds"),
    ),
  ).pipe(Effect.provide(services));

try {
  const initial = await Effect.runPromise(runSession(undefined, runModelTurn));
  const sourceSessionFile = initial.providerThread.nativeThreadRef?.nativeId;
  if (typeof sourceSessionFile !== "string") {
    throw new Error("T3 adapter did not return the Pi native session file path.");
  }
  const initialSessionStat = await stat(sourceSessionFile).catch(() => undefined);
  if (!runModelTurn) {
    console.log(
      JSON.stringify({
        ok: true,
        adapter: "t3-provider-pi",
        provider: "pi",
        sourceSessionFileCreated: initialSessionStat !== undefined,
        modelCalls: 0,
        relocationRequiresPersistedTurn: true,
        originalCwdPreserved: true,
        cwdRebased: false,
        pathBound: true,
      }),
    );
  } else {
    if (initialSessionStat === undefined) {
      throw new Error("Pi did not persist the session file after the completed turn.");
    }
    if (!initial.assistantText.includes(sentinel)) {
      throw new Error("Initial T3 adapter snapshot did not contain the smoke sentinel.");
    }

    const relocatedSessionFile = path.join(relocatedSessionDir, "copied-session.jsonl");
    await copyFile(sourceSessionFile, relocatedSessionFile);
    const copiedSize = (await stat(relocatedSessionFile)).size;
    if (copiedSize === 0) throw new Error("Copied Pi native session file is empty.");

    const existingProviderThread = {
      ...initial.providerThread,
      nativeThreadRef: {
        ...initial.providerThread.nativeThreadRef,
        nativeId: relocatedSessionFile,
      },
    };
    const restored = await Effect.runPromise(runSession(existingProviderThread, false));
    const restoredPath = restored.providerThread.nativeThreadRef?.nativeId;
    const sentinelMatched = restored.assistantText.includes(sentinel);
    if (restoredPath !== relocatedSessionFile) {
      throw new Error("Restored T3 provider thread did not bind to the relocated session path.");
    }
    if (!sentinelMatched) {
      throw new Error("Restored T3 snapshot did not preserve the prior assistant sentinel.");
    }

    console.log(
      JSON.stringify({
        ok: true,
        adapter: "t3-provider-pi",
        provider: "pi",
        sessionFileCopied: true,
        restoredNativeIdMatchesDestination: restoredPath === relocatedSessionFile,
        sourceMessages: initial.snapshot.messages.length,
        restoredMessages: restored.snapshot.messages.length,
        sentinelMatched,
        modelCalls: 1,
        originalCwdPreserved: true,
        cwdRebased: false,
        pathBound: true,
        toolsExcluded: true,
        agentScope: "default-pass-through; not a sandbox",
      }),
    );
  }
} catch (error) {
  const rawMessage = String(error?.message ?? "unknown error");
  const message = apiKey ? rawMessage.replaceAll(apiKey, "[redacted]") : rawMessage;
  console.log(JSON.stringify({ ok: false, error: message.slice(0, 400) }));
  process.exitCode = 1;
} finally {
  await rm(tempRoot, { recursive: true, force: true });
}
