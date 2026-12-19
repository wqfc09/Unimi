import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import test from "node:test";

import {
	AgentSessionRuntime,
	createEventBus,
	createExtensionRuntime,
	ExtensionRunner,
	SessionManager,
	VERSION,
} from "../t3-probe/node_modules/@earendil-works/pi-coding-agent/dist/index.js";
import { loadExtensionFromFactory } from "../t3-probe/node_modules/@earendil-works/pi-coding-agent/dist/core/extensions/loader.js";
import { exportSessionToJsonl } from "../t3-probe/node_modules/@earendil-works/pi-coding-agent/dist/core/session-export.js";
import { createPathHintExtension } from "./path-hint-extension.mjs";

assert.equal(process.version, "v26.12.1");
assert.equal(VERSION, "1.4.0");

async function temporaryRoot(t) {
	const root = await mkdtemp(path.join(os.tmpdir(), "unimi-pi-capabilities-"));
	t.after(() => rm(root, { recursive: true, force: true }));
	return root;
}

test("real Pi ExtensionRunner appends a path hint without changing file bytes", async (t) => {
	const root = await temporaryRoot(t);
	const filePath = path.join(root, "fixture.txt");
	await writeFile(filePath, "fixture bytes remain unchanged\n");
	const before = await readFile(filePath);
	const bus = createEventBus();
	const extensionRuntime = createExtensionRuntime();
	const extension = await loadExtensionFromFactory(
		createPathHintExtension((target) => `PATH_HINT: checked ${target}`),
		root,
		bus,
		extensionRuntime,
		"pi-capabilities-fixture",
	);
	const runner = new ExtensionRunner([extension], extensionRuntime, root, undefined, undefined);
	const event = {
		type: "tool_result",
		toolCallId: "fixture-write-1",
		toolName: "write",
		input: { path: filePath, content: "not executed" },
		content: [{ type: "text", text: "synthetic write result" }],
		structuredContent: { path: filePath, status: "fixture" },
		details: undefined,
		isError: false,
	};

	const result = await runner.emitToolResult(event);

	assert.deepEqual(result.content, [
		{ type: "text", text: "synthetic write result" },
		{ type: "text", text: `PATH_HINT: checked ${filePath}` },
	]);
	assert.deepEqual(event.content, [{ type: "text", text: "synthetic write result" }]);
	assert.deepEqual(result.structuredContent, { path: filePath, status: "fixture" });
	assert.deepEqual(await readFile(filePath), before);
	assert.equal(runner.hasHandlers("tool_result"), true);
});

function fakeSession(sessionManager) {
	return {
		sessionManager,
		sessionFile: sessionManager.getSessionFile(),
		extensionRunner: { hasHandlers: () => false },
		abort: async () => {},
		dispose: () => {},
	};
}

function makeNoModelRuntime(sessionManager, cwd, sessionDir) {
	const services = { cwd, agentDir: sessionDir };
	return new AgentSessionRuntime(fakeSession(sessionManager), services, async ({ cwd: nextCwd, sessionManager: nextManager }) => ({
		session: fakeSession(nextManager),
		services: { cwd: nextCwd, agentDir: sessionDir },
		diagnostics: [],
	}));
}

test("Pi SDK exports and imports a SessionManager JSONL fixture", async (t) => {
	const root = await temporaryRoot(t);
	const cwd = path.join(root, "workspace");
	const sourceDir = path.join(root, "source-sessions");
	const importDir = path.join(root, "import-sessions");
	await Promise.all([cwd, sourceDir, importDir].map((dir) => mkdir(dir, { recursive: true })));

	const source = SessionManager.create(cwd, sourceDir);
	source.appendMessage({ role: "user", content: "offline session fixture", timestamp: Date.now() });
	const sourcePath = source.getSessionFile();
	assert.ok(sourcePath);
	const exportedPath = path.join(root, "exported.jsonl");
	assert.equal(exportSessionToJsonl(source, exportedPath), exportedPath);

	const initial = SessionManager.create(cwd, importDir);
	initial.appendMessage({ role: "user", content: "initial session", timestamp: Date.now() });
	const runtime = makeNoModelRuntime(initial, cwd, importDir);
	const imported = await runtime.importFromJsonl(exportedPath);

	assert.deepEqual(imported, { cancelled: false });
	assert.equal(runtime.session.sessionManager.getCwd(), cwd);
	assert.equal(runtime.session.sessionManager.getEntries().length, 1);
	assert.equal(runtime.session.sessionManager.getEntries()[0].message.content, "offline session fixture");
	assert.equal(runtime.session.sessionManager.getSessionFile(), path.join(importDir, "exported.jsonl"));
	await runtime.dispose();
});

test("Pi session import honors an explicit cwd override after path relocation", async (t) => {
	const root = await temporaryRoot(t);
	const originalCwd = path.join(root, "original-workspace");
	const relocatedCwd = path.join(root, "relocated-workspace");
	const sourceDir = path.join(root, "source-sessions");
	const importDir = path.join(root, "relocated-sessions");
	await Promise.all([originalCwd, relocatedCwd, sourceDir, importDir].map((dir) => mkdir(dir, { recursive: true })));

	const source = SessionManager.create(originalCwd, sourceDir);
	source.appendMessage({ role: "user", content: "cwd override fixture", timestamp: Date.now() });
	const exportedPath = path.join(root, "portable.jsonl");
	exportSessionToJsonl(source, exportedPath);

	const initial = SessionManager.create(relocatedCwd, importDir);
	const runtime = makeNoModelRuntime(initial, relocatedCwd, importDir);
	await runtime.importFromJsonl(exportedPath, relocatedCwd);
	const importedManager = runtime.session.sessionManager;

	assert.equal(importedManager.getCwd(), relocatedCwd);
	assert.equal(importedManager.getEntries()[0].message.content, "cwd override fixture");
	assert.ok(importedManager.getSessionFile().startsWith(importDir + path.sep));
	await runtime.dispose();
});
