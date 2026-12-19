import { cp, mkdir, readFile, writeFile } from "node:fs/promises";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import path from "node:path";
import os from "node:os";
import { T3_COMMIT } from "./bridge.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));
const root = path.resolve(here, "../../..");
const upstream = path.join(root, ".dependencies/t3code");
const work = path.join(here, ".work");
const marker = path.join(work, ".unimi-t3-bridge-owner");
const pnpm = path.join(root, ".tools/t3-runtime/pnpm/node_modules/pnpm/bin/pnpm.mjs");
if (process.version !== "v26.12.1") throw new Error("Use the project-local Node v26.12.1");
const commit = spawnSync("git", ["-C", upstream, "rev-parse", "HEAD"], { encoding: "utf8" });
if (commit.status !== 0 || commit.stdout.trim() !== T3_COMMIT) throw new Error("T3 commit mismatch");
const version = spawnSync(process.execPath, [pnpm, "--version"], { encoding: "utf8" });
if (version.status !== 0 || version.stdout.trim() !== "12.14.0") throw new Error("Use project-local pnpm 12.14.0");
try {
  const previous = await readFile(marker, "utf8");
  if (previous === `${T3_COMMIT}\ncomplete\n`) { console.log("Locked bridge mirror already prepared"); process.exit(0); }
  throw new Error("Incomplete mirror exists; inspect it before preparing again");
} catch (error) { if (error.code !== "ENOENT") throw error; }
try { await readFile(path.join(work, "package.json")); throw new Error("Refusing an unowned mirror"); }
catch (error) { if (error.code !== "ENOENT") throw error; }
await mkdir(work, { recursive: true });
await writeFile(marker, `${T3_COMMIT}\npreparing\n`);
const manifest = JSON.parse(await readFile(path.join(upstream, "package.json"), "utf8"));
delete manifest.packageManager;
await writeFile(path.join(work, "package.json"), JSON.stringify(manifest, null, 2) + "\n");
let workspace = await readFile(path.join(upstream, "pnpm-workspace.yaml"), "utf8");
const start = workspace.indexOf("patchedDependencies:\n");
const end = workspace.indexOf("\n# Unmet peers fail resolution", start);
if (start < 0 || end < 0) throw new Error("Locked workspace patch section missing");
const patches = [
  ["mdast-util-math@3.0.0", "mdast-util-math@3.0.0.patch"],
  ["micromark-extension-llm-math@3.1.0", "micromark-extension-llm-math@3.1.0.patch"],
  ["micromark-extension-gfm-table@2.1.1", "micromark-extension-gfm-table@2.1.1.patch"],
  ["micromark@4.0.2", "micromark@4.0.2.patch"],
  ["mdast-util-to-hast@13.2.1", "mdast-util-to-hast@13.2.1.patch"],
  ["@effect/vitest@4.1.2", "@effect__vitest@4.1.2.patch"],
];
workspace = workspace.slice(0, start) + "patchedDependencies:\n" + patches.map(([name, file]) => `  "${name}": patches/${file}`).join("\n") + "\n" + workspace.slice(end);
await writeFile(path.join(work, "pnpm-workspace.yaml"), workspace);
await mkdir(path.join(work, "patches"));
for (const [, file] of patches) await cp(path.join(upstream, "patches", file), path.join(work, "patches", file));
for (const name of ["contracts", "provider-core", "shared", "provider-pi"])
  await cp(path.join(upstream, "packages", name), path.join(work, "packages", name), { recursive: true });
const providerManifest = path.join(work, "packages/provider-pi/package.json");
const provider = JSON.parse(await readFile(providerManifest, "utf8")); delete provider.devDependencies;
await writeFile(providerManifest, JSON.stringify(provider, null, 2) + "\n");
await cp(path.join(upstream, "LICENSE"), path.join(work, "LICENSE"));
// 复用已审计的 frozen lock，保留 importer 路径以避免重新解析依赖。
await cp(path.join(here, "../t3-probe/t3-pi-pnpm-lock.yaml"), path.join(work, "pnpm-lock.yaml"));
const packageDir = path.join(work, "packages/t3-pi-probe");
await mkdir(packageDir, { recursive: true });
await writeFile(path.join(packageDir, "package.json"), JSON.stringify({ name: "@unimi/t3-pi-probe", private: true, type: "module", version: "0.0.0",
  dependencies: { "@effect/platform-node": "4.1.2", "@t3tools/contracts": "workspace:*", "@t3tools/provider-core": "workspace:*", "@t3tools/provider-pi": "workspace:*", "@t3tools/shared": "workspace:*", effect: "4.1.2" } }, null, 2) + "\n");
for (const file of [".npm-user-empty.rc", ".npm-global-empty.rc"]) await writeFile(path.join(work, file), "");
const install = spawnSync(process.execPath, [pnpm, "install", "--frozen-lockfile", "--ignore-scripts", "--prod"], {
  cwd: work, stdio: "inherit", timeout: 300_000,
  env: { HOME: os.homedir(), PATH: [path.dirname(process.execPath), "/usr/bin", "/bin"].join(path.delimiter), TMPDIR: os.tmpdir(),
    npm_config_userconfig: path.join(work, ".npm-user-empty.rc"), npm_config_globalconfig: path.join(work, ".npm-global-empty.rc"), npm_config_cache: path.join(work, ".npm-cache") },
});
if (install.error) throw install.error;
if (install.status !== 0) throw new Error(`Frozen install failed with ${install.status}`);
await writeFile(marker, `${T3_COMMIT}\ncomplete\n`);
console.log("Prepared locked four-package bridge mirror");
