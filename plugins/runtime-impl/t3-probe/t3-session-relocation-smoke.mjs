import { spawnSync } from "node:child_process";
import path from "node:path";
import { fileURLToPath } from "node:url";

const probeRoot = path.dirname(fileURLToPath(import.meta.url));
const innerScript = path.join(
  probeRoot,
  ".work/packages/t3-pi-probe/t3-session-relocation-smoke.mjs",
);
if (process.version !== "v26.12.1") {
  throw new Error(`Use local Node v26.12.1; received ${process.version}.`);
}
const childEnv = {
  TMPDIR: "/tmp",
  PATH: [path.dirname(process.execPath), "/usr/bin", "/bin", "/usr/sbin", "/sbin"].join(
    path.delimiter,
  ),
  ...(process.env.MAGPIE_API_KEY ? { MAGPIE_API_KEY: process.env.MAGPIE_API_KEY } : {}),
};
const child = spawnSync(process.execPath, [innerScript, ...process.argv.slice(2)], {
  env: childEnv,
  encoding: "utf8",
  timeout: 110_000,
});
const secret = process.env.MAGPIE_API_KEY;
const redact = (text) => (secret ? text.replaceAll(secret, "[redacted]") : text);
if (child.stdout) process.stdout.write(redact(child.stdout));
if (child.stderr) process.stderr.write(redact(child.stderr));
if (child.error) {
  console.error(child.error.message);
  process.exitCode = 1;
} else {
  process.exitCode = child.status ?? 1;
}
