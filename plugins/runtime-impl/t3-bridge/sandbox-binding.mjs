import path from "node:path";
import { mkdir, realpath, stat } from "node:fs/promises";
import { createSandboxAgentScope } from "./managed-runtime.mjs";

function absolute(value, label) {
  if (typeof value !== "string" || !path.isAbsolute(value))
    throw new Error(`${label} must be an absolute sandbox path`);
  return path.resolve(value);
}

function isWithin(root, candidate) {
  const relative = path.relative(root, candidate);
  return relative === "" || (relative !== ".." && !relative.startsWith(`..${path.sep}`) && !path.isAbsolute(relative));
}

async function privateDirectory(root, relative) {
  const candidate = path.join(root, relative);
  await mkdir(candidate, { recursive: true, mode: 0o700 });
  const [resolved, info] = await Promise.all([realpath(candidate), stat(candidate)]);
  if (!info.isDirectory() || (info.mode & 0o077) !== 0 || !isWithin(root, resolved))
    throw new Error(`Sandbox T3 directory is not private under HOME: ${relative}`);
  return resolved;
}

export async function createSandboxProviderHost({ t3, environment = process.env, cwd = process.cwd() }) {
  const home = absolute(environment.HOME, "HOME");
  const workspace = absolute(cwd, "workspace cwd");
  const configDir = absolute(environment.PI_CODING_AGENT_DIR, "PI_CODING_AGENT_DIR");
  const sessionDir = absolute(environment.PI_CODING_AGENT_SESSION_DIR, "PI_CODING_AGENT_SESSION_DIR");
  const homeReal = await realpath(home);
  const [homeInfo, configInfo, sessionInfo] = await Promise.all([stat(homeReal), stat(configDir), stat(sessionDir)]);
  if (!homeInfo.isDirectory() || (homeInfo.mode & 0o077) !== 0)
    throw new Error("Sandbox HOME must be a private directory");
  if (!configInfo.isDirectory() || !sessionInfo.isDirectory())
    throw new Error("Pi config and session bindings must be existing directories");

  const stateDir = await privateDirectory(homeReal, ".unimi-t3/state");
  const providerStatusCacheDir = await privateDirectory(homeReal, ".unimi-t3/provider-cache");
  const attachmentsDir = await privateDirectory(homeReal, ".unimi-t3/attachments");
  const settingsCopy = structuredClone(t3.contracts.DEFAULT_SERVER_SETTINGS);
  settingsCopy.enableProviderUpdateChecks = false;
  const freeze = (value) => {
    if (!value || typeof value !== "object" || Object.isFrozen(value)) return value;
    for (const child of Object.values(value)) freeze(child);
    return Object.freeze(value);
  };
  const settings = freeze(settingsCopy);
  const credentialUnavailable = (operation) => new t3.ProviderCredentialError({
    operation,
    cause: new Error("Persistent T3 credentials are unavailable in the Pi worker"),
  });

  return {
    paths: Object.freeze({
      cwd: workspace,
      baseDir: homeReal,
      stateDir,
      providerStatusCacheDir,
      attachmentsDir,
    }),
    settings: {
      get: t3.Effect.succeed(settings),
      withSnapshot: (use) => use(settings),
      changes: t3.Stream.empty,
      subscribe: t3.Effect.succeed(t3.Stream.empty),
    },
    shouldRunBackgroundWork: () => t3.Effect.succeed(false),
    // runtime-t3 currently rejects attachments before T3; no host path is granted here.
    resolveAttachmentPath: () => null,
    credentials: () => t3.Effect.fail(credentialUnavailable("get")),
  };
}

export async function createSandboxT3Binding({
  t3,
  environment = process.env,
  cwd = process.cwd(),
  scopeSocketPath,
  scopeHelperPath,
  instance = "runtime-t3",
}) {
  const socketPath = absolute(scopeSocketPath, "scopeSocketPath");
  const helperPath = absolute(scopeHelperPath, "scopeHelperPath");
  return {
    scopeSocketPath: socketPath,
    scopeHelperPath: helperPath,
    providerHost: await createSandboxProviderHost({ t3, environment, cwd }),
    agentScope: createSandboxAgentScope({ t3, socketPath, helperPath }),
    instance,
  };
}
