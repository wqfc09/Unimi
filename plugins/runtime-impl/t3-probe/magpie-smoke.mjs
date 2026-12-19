import { mkdtemp, mkdir, rm, writeFile } from "node:fs/promises";
import { spawn, spawnSync } from "node:child_process";
import { StringDecoder } from "node:string_decoder";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const probePackageDir = path.dirname(fileURLToPath(import.meta.url));
const probeRoot = probePackageDir;
const piCli = path.join(probeRoot, "node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js");
const rootArgs = [
  "--mode", "rpc", "--no-session", "--offline", "--no-tools", "--no-extensions",
  "--no-skills", "--no-prompt-templates", "--no-context-files", "--no-mcp",
];
const modelId = "group/cheap";
const providerId = "magpie";
const thinkingLevel = "high";
const sentinel = "PI_MAGPIE_SMOKE_OK";

function checkCliFlags(env, cwd) {
  const result = spawnSync(process.execPath, [piCli, "--help"], {
    cwd,
    env,
    encoding: "utf8",
    timeout: 10_000,
  });
  if (result.status !== 0) {
    throw new Error("Pi --help failed in the isolated profile.");
  }
  const missing = rootArgs.filter((flag) => !result.stdout.includes(flag));
  if (missing.length > 0) {
    throw new Error(`Pi 1.4.0 does not advertise required flags: ${missing.join(", ")}`);
  }
}

function startPi(args, env, cwd) {
  const child = spawn(process.execPath, [piCli, ...args], {
    cwd,
    env,
    stdio: ["pipe", "pipe", "pipe"],
  });
  const decoder = new StringDecoder("utf8");
  let buffer = "";
  let nextId = 1;
  const pending = new Map();
  const listeners = new Set();
  let stderrBytes = 0;

  child.stderr.on("data", (chunk) => {
    stderrBytes += chunk.byteLength;
  });
  child.stdout.on("data", (chunk) => {
    buffer += decoder.write(chunk);
    while (true) {
      const newline = buffer.indexOf("\n");
      if (newline === -1) break;
      const line = buffer.slice(0, newline).replace(/\r$/u, "");
      buffer = buffer.slice(newline + 1);
      if (line.length === 0) continue;
      let record;
      try {
        record = JSON.parse(line);
      } catch {
        for (const waiter of listeners) waiter.reject(new Error("Pi emitted a non-JSON stdout record."));
        continue;
      }
      if (record?.type === "response" && typeof record.id === "string") {
        const waiter = pending.get(record.id);
        if (waiter !== undefined) {
          pending.delete(record.id);
          if (record.success === true) waiter.resolve(record.data);
          else waiter.reject(new Error(`Pi RPC command failed: ${String(record.command ?? "unknown")}`));
        }
      }
      for (const waiter of listeners) waiter.onRecord(record);
    }
  });
  child.stdout.on("end", () => {
    buffer += decoder.end();
    if (buffer.trim().length > 0) {
      for (const waiter of listeners) waiter.reject(new Error("Pi closed stdout with an incomplete record."));
    }
  });
  child.on("error", () => {
    for (const waiter of pending.values()) waiter.reject(new Error("Could not start Pi."));
    for (const waiter of listeners) waiter.reject(new Error("Could not start Pi."));
  });
  child.on("close", (code) => {
    for (const waiter of pending.values()) waiter.reject(new Error(`Pi exited with code ${code}.`));
    pending.clear();
  });

  return {
    child,
    request(record, timeoutMs = 15_000) {
      const id = `unimi-${nextId++}`;
      return new Promise((resolve, reject) => {
        const timer = setTimeout(() => {
          pending.delete(id);
          reject(new Error(`Pi RPC timed out: ${String(record.type ?? "unknown")}`));
        }, timeoutMs);
        pending.set(id, {
          resolve: (value) => {
            clearTimeout(timer);
            resolve(value);
          },
          reject: (error) => {
            clearTimeout(timer);
            reject(error);
          },
        });
        child.stdin.write(`${JSON.stringify({ ...record, id })}\n`, "utf8", (error) => {
          if (error) {
            const waiter = pending.get(id);
            if (waiter !== undefined) {
              pending.delete(id);
              waiter.reject(new Error(`Could not send Pi RPC command: ${String(record.type ?? "unknown")}`));
            }
          }
        });
      });
    },
    waitFor(predicate, timeoutMs = 45_000) {
      return new Promise((resolve, reject) => {
        const waiter = {
          onRecord(record) {
            if (predicate(record)) {
              listeners.delete(waiter);
              clearTimeout(timer);
              resolve(record);
            }
          },
          reject(error) {
            listeners.delete(waiter);
            clearTimeout(timer);
            reject(error);
          },
        };
        const timer = setTimeout(() => waiter.reject(new Error("Pi agent did not settle.")), timeoutMs);
        listeners.add(waiter);
      });
    },
    get stderrBytes() {
      return stderrBytes;
    },
  };
}

async function stopPi(connection) {
  const child = connection.child;
  if (child.exitCode !== null || child.signalCode !== null) return;
  child.stdin.end();
  const stopped = new Promise((resolve) => child.once("close", resolve));
  await Promise.race([stopped, new Promise((resolve) => setTimeout(resolve, 5_000))]);
  if (child.exitCode !== null || child.signalCode !== null) return;
  child.kill("SIGTERM");
  await Promise.race([stopped, new Promise((resolve) => setTimeout(resolve, 1_000))]);
  if (child.exitCode === null && child.signalCode === null) child.kill("SIGKILL");
}

const tempRoot = await mkdtemp(path.join(os.tmpdir(), "unimi-pi-magpie-"));
const home = path.join(tempRoot, "home");
const workdir = path.join(tempRoot, "work");
const agentDir = path.join(tempRoot, "pi-agent");
const sessionDir = path.join(tempRoot, "sessions");
const temporaryDir = path.join(tempRoot, "tmp");
await Promise.all([home, workdir, agentDir, sessionDir, temporaryDir].map((dir) => mkdir(dir, { recursive: true })));

const childEnvironment = {
  HOME: home,
  PATH: [path.dirname(process.execPath), "/usr/bin", "/bin", "/usr/sbin", "/sbin"].join(path.delimiter),
  LANG: "en_US.UTF-8",
  TMPDIR: temporaryDir,
  PI_CODING_AGENT_DIR: agentDir,
  PI_CODING_AGENT_SESSION_DIR: sessionDir,
  PI_OFFLINE: "1",
  PI_SKIP_VERSION_CHECK: "1",
  PI_TELEMETRY: "0",
};

try {
  checkCliFlags(childEnvironment, workdir);
  if (process.argv.includes("--check-cli")) {
    const connection = startPi(rootArgs, childEnvironment, workdir);
    try {
      const state = await connection.request({ type: "get_state" });
      if (typeof state !== "object" || state === null) throw new Error("Pi returned no state record.");
      console.log(JSON.stringify({ cliFlagsVerified: rootArgs, rpcGetState: true, modelCalls: 0 }));
    } finally {
      await stopPi(connection);
    }
  } else if (process.argv.includes("--run")) {
    const apiKey = process.env.MAGPIE_API_KEY;
    if (typeof apiKey !== "string" || apiKey.length === 0) {
      throw new Error("Set MAGPIE_API_KEY in the invoking environment.");
    }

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
                  thinkingLevelMap: { [thinkingLevel]: thinkingLevel },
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
    childEnvironment.MAGPIE_API_KEY = apiKey;
    const connection = startPi(rootArgs, childEnvironment, workdir);
    let promptAccepted = false;
    let settled;
    try {
      await connection.request({ type: "set_model", provider: providerId, modelId });
      await connection.request({ type: "set_thinking_level", level: thinkingLevel });
      const state = await connection.request({ type: "get_state" });
      const selectedModel = state?.model;
      if (selectedModel?.provider !== providerId || selectedModel?.id !== modelId) {
        throw new Error("Pi did not select the configured Magpie model.");
      }
      if (state?.thinkingLevel !== thinkingLevel) {
        throw new Error("Pi did not select the requested high reasoning level.");
      }

      const settledEvent = connection.waitFor((record) => record?.type === "agent_settled");
      await connection.request({
        type: "prompt",
        message: `Reply with exactly ${sentinel}.`,
        streamingBehavior: "steer",
      });
      promptAccepted = true;
      settled = await settledEvent;
      const last = await connection.request({ type: "get_last_assistant_text" });
      const text = typeof last?.text === "string" ? last.text.trim() : "";
      if (!text.includes(sentinel)) throw new Error("The short smoke reply missed its sentinel.");
      console.log(
        JSON.stringify({
          ok: true,
          provider: providerId,
          model: modelId,
          reasoning: thinkingLevel,
          completed: settled?.type === "agent_settled",
          sentinelMatched: true,
          promptSubmissions: 1,
        }),
      );
    } catch (error) {
      const phase = promptAccepted ? "model-turn" : "model-selection";
      console.log(JSON.stringify({ ok: false, phase, promptSubmissions: promptAccepted ? 1 : 0 }));
      process.exitCode = 1;
    } finally {
      await stopPi(connection);
    }
  } else {
    throw new Error("Use --check-cli for no-model verification or --run for one Magpie prompt.");
  }
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
} finally {
  await rm(tempRoot, { recursive: true, force: true });
}
