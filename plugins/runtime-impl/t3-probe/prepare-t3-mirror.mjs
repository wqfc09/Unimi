import { cp, mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { spawnSync } from "node:child_process";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const expectedNode = "v26.12.1";
const expectedPnpm = "12.14.0";
const upstreamCommit = "a09aef3287d29f74e2270fae05ab0cef8202cfa1";
const probeDir = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(probeDir, "../../..");
const upstreamDir = path.join(repoRoot, ".dependencies/t3code");
const workDir = path.join(probeDir, ".work");
const markerPath = path.join(workDir, ".unimi-t3-probe-owner");
const lockPath = path.join(probeDir, "t3-pi-pnpm-lock.yaml");
const pnpmEntry = path.join(
  repoRoot,
  ".tools/t3-runtime/pnpm/node_modules/pnpm/bin/pnpm.mjs",
);

if (process.version !== expectedNode) {
  throw new Error(`Use Node ${expectedNode}; received ${process.version}.`);
}

const checkedOutCommit = spawnSync("git", ["-C", upstreamDir, "rev-parse", "HEAD"], {
  encoding: "utf8",
});
if (checkedOutCommit.status !== 0 || checkedOutCommit.stdout.trim() !== upstreamCommit) {
  throw new Error(`T3 source must be commit ${upstreamCommit}.`);
}

const pnpmVersion = spawnSync(process.execPath, [pnpmEntry, "--version"], {
  encoding: "utf8",
  timeout: 10_000,
});
if (pnpmVersion.status !== 0 || pnpmVersion.stdout.trim() !== expectedPnpm) {
  throw new Error(`Use the local pnpm ${expectedPnpm} install under .tools/t3-runtime.`);
}

const rebuild = process.argv.includes("--rebuild");
const updateLock = process.argv.includes("--update-lock");
try {
  const existingMarker = await readFile(markerPath, "utf8");
  if (!existingMarker.includes(upstreamCommit)) {
    throw new Error("Refusing to replace a .work directory owned by another task.");
  }
  if (!rebuild) {
    console.log("T3 Pi probe mirror already exists; pass --rebuild to recreate it.");
    process.exit(0);
  }
  await rm(workDir, { recursive: true, force: true });
} catch (error) {
  if (error.code !== "ENOENT") throw error;
  try {
    await readFile(path.join(workDir, "package.json"), "utf8");
    throw new Error("Refusing to replace an unmarked .work directory.");
  } catch (innerError) {
    if (innerError.code !== "ENOENT") throw innerError;
  }
}

await mkdir(workDir, { recursive: true });
await writeFile(markerPath, `${upstreamCommit}\npreparing\n`);
await cp(path.join(upstreamDir, "package.json"), path.join(workDir, "package.json"));
const rootManifestPath = path.join(workDir, "package.json");
const rootManifest = JSON.parse(await readFile(rootManifestPath, "utf8"));
delete rootManifest.packageManager;
await writeFile(rootManifestPath, `${JSON.stringify(rootManifest, null, 2)}\n`);
const workspaceYamlPath = path.join(workDir, "pnpm-workspace.yaml");
let workspaceYaml = await readFile(path.join(upstreamDir, "pnpm-workspace.yaml"), "utf8");
const patchStart = workspaceYaml.indexOf("patchedDependencies:\n");
const patchEnd = workspaceYaml.indexOf("\n# Unmet peers fail resolution", patchStart);
if (patchStart < 0 || patchEnd < 0) {
  throw new Error("Could not find the locked T3 workspace patch section.");
}
const probePatches = [
  ["mdast-util-math@3.0.0", "patches/mdast-util-math@3.0.0.patch"],
  ["micromark-extension-llm-math@3.1.0", "patches/micromark-extension-llm-math@3.1.0.patch"],
  ["micromark-extension-gfm-table@2.1.1", "patches/micromark-extension-gfm-table@2.1.1.patch"],
  ["micromark@4.0.2", "patches/micromark@4.0.2.patch"],
  ["mdast-util-to-hast@13.2.1", "patches/mdast-util-to-hast@13.2.1.patch"],
  ["@effect/vitest@4.1.2", "patches/@effect__vitest@4.1.2.patch"],
];
workspaceYaml = `${workspaceYaml.slice(0, patchStart)}patchedDependencies:\n${probePatches
  .map(([name, file]) => `  "${name}": ${file}`)
  .join("\n")}\n${workspaceYaml.slice(patchEnd)}`;
await writeFile(workspaceYamlPath, workspaceYaml);
await mkdir(path.join(workDir, "patches"), { recursive: true });
for (const [, file] of probePatches) {
  await cp(path.join(upstreamDir, file), path.join(workDir, file));
}
if (updateLock) {
  const upstreamLock = await readFile(path.join(upstreamDir, "pnpm-lock.yaml"), "utf8");
  const lockDocuments = upstreamLock.split(/^---\s*$/m).filter((document) => document.trim());
  if (lockDocuments.length !== 2) {
    throw new Error(`Expected two documents in the locked upstream pnpm lock, got ${lockDocuments.length}.`);
  }
  await writeFile(path.join(workDir, "pnpm-lock.yaml"), `---\n${lockDocuments[1]}`);
} else {
  await cp(lockPath, path.join(workDir, "pnpm-lock.yaml"));
}

const packageDirs = ["contracts", "provider-core", "shared", "provider-pi"];
for (const packageName of packageDirs) {
  const source = path.join(upstreamDir, "packages", packageName);
  const destination = path.join(workDir, "packages", packageName);
  await cp(source, destination, { recursive: true });
}

const piManifestPath = path.join(workDir, "packages/provider-pi/package.json");
const piManifest = JSON.parse(await readFile(piManifestPath, "utf8"));
delete piManifest.devDependencies;
await writeFile(piManifestPath, `${JSON.stringify(piManifest, null, 2)}\n`);

const probePackageDir = path.join(workDir, "packages/t3-pi-probe");
await mkdir(probePackageDir, { recursive: true });
await writeFile(
  path.join(probePackageDir, "package.json"),
  `${JSON.stringify(
    {
      name: "@unimi/t3-pi-probe",
      private: true,
      type: "module",
      version: "0.0.0",
      dependencies: {
        "@effect/platform-node": "4.1.2",
        "@t3tools/contracts": "workspace:*",
        "@t3tools/provider-core": "workspace:*",
        "@t3tools/provider-pi": "workspace:*",
        "@t3tools/shared": "workspace:*",
        effect: "4.1.2",
      },
    },
    null,
    2,
  )}\n`,
);
await cp(path.join(probeDir, "src/no-model-adapter.mjs"), path.join(probePackageDir, "no-model.mjs"));
await cp(
  path.join(probeDir, "src/t3-adapter-smoke.mjs"),
  path.join(probePackageDir, "t3-adapter-smoke.mjs"),
);
await cp(
  path.join(probeDir, "src/t3-session-relocation-smoke.mjs"),
  path.join(probePackageDir, "t3-session-relocation-smoke.mjs"),
);

const userConfigPath = path.join(workDir, ".npm-user-empty.rc");
const globalConfigPath = path.join(workDir, ".npm-global-empty.rc");
await writeFile(userConfigPath, "");
await writeFile(globalConfigPath, "");
const env = {
  HOME: os.homedir(),
  PATH: [path.dirname(process.execPath), "/usr/bin", "/bin", "/usr/sbin", "/sbin"].join(
    path.delimiter,
  ),
  TMPDIR: os.tmpdir(),
  npm_config_userconfig: userConfigPath,
  npm_config_globalconfig: globalConfigPath,
  npm_config_cache: path.join(workDir, ".npm-cache"),
};
if (updateLock) {
  const lockGeneration = spawnSync(
    process.execPath,
    [pnpmEntry, "install", "--no-frozen-lockfile", "--ignore-scripts", "--prod"],
    { cwd: workDir, env, stdio: "inherit", timeout: 300_000 },
  );
  if (lockGeneration.error) throw lockGeneration.error;
  if (lockGeneration.status !== 0) {
    throw new Error(`Filtered T3 dependency and lock generation failed with ${lockGeneration.status}.`);
  }
  const filteredLock = await readFile(path.join(workDir, "pnpm-lock.yaml"), "utf8");
  await writeFile(
    lockPath,
    `# Filtered production lock from .dependencies/t3code commit ${upstreamCommit}.\n# Regenerate with prepare-t3-mirror.mjs --update-lock after reviewing upstream changes.\n${filteredLock}`,
  );
}
const install = spawnSync(
  process.execPath,
  [pnpmEntry, "install", "--frozen-lockfile", "--ignore-scripts", "--prod"],
  { cwd: workDir, env, stdio: "inherit", timeout: 300_000 },
);
if (install.error) throw install.error;
if (install.status !== 0) throw new Error(`Filtered T3 install failed with ${install.status}.`);
await writeFile(markerPath, `${upstreamCommit}\ncomplete\n`);
console.log("Prepared four-package T3 Pi production mirror in t3-probe/.work.");
