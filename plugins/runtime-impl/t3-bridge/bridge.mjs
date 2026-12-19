import { randomUUID } from "node:crypto";

export const T3_COMMIT = "a09aef3287d29f74e2270fae05ab0cef8202cfa1";
export const VERSION = "0.1.0";
export const fault = (code, reason, message) => Object.assign(new Error(message), { code, reason, bridgeError: true });

const diagnosticText = (value) => String(value ?? "")
  .replace(/Bearer\s+\S+/gi, "Bearer [redacted]")
  .replace(/Basic\s+\S+/gi, "Basic [redacted]")
  .replace(/(?:https?|wss?):\/\/[^\s"'`]+/gi, "[endpoint redacted]")
  .replace(/((?:token|api[-_ ]?key|secret|password|authorization|cookie)\s*[:=]\s*)[^\s,;}&]+/gi, "$1[redacted]");

function diagnosticKind(error) {
  if (!error || typeof error !== "object") return "unknown";
  if (error.bridgeError === true && typeof error.reason === "string") return `bridge:${error.reason}`;
  if (typeof error.code === "string" && error.code.length > 0) return `code:${error.code}`;
  if (typeof error.name === "string" && error.name.length > 0) return error.name;
  return "error";
}

function diagnosticCauses(error) {
  const result = [];
  const seen = new Set();
  let current = error;
  for (let depth = 0; current && depth < 8 && !seen.has(current); depth += 1) {
    seen.add(current);
    result.push({
      kind: diagnosticKind(current),
      name: diagnosticText(current.name || "Error"),
      message: diagnosticText(current.message || current),
    });
    current = current.cause;
  }
  return result;
}

// 仅记录阶段、请求名和脱敏 cause 链；绝不记录请求参数、令牌或端点。
export function providerDiagnostic({ phase, provider = "pi", op = "", request = "", error }) {
  return {
    event: "t3.provider.error",
    phase: diagnosticText(phase || "unknown"),
    provider: diagnosticText(provider || "unknown"),
    op: diagnosticText(op || "unknown"),
    request: diagnosticText(request || op || "unknown"),
    causes: diagnosticCauses(error),
  };
}

export function writeProviderDiagnostic(details) {
  if (process.env.T3_DIAGNOSTICS !== "1") return;
  try {
    process.stderr.write(`[t3-diagnostic] ${JSON.stringify(providerDiagnostic(details))}\n`);
  } catch {
    // 诊断失败不能影响 provider 结果。
  }
}

export function publicError(error, write = false) {
  const own = error.bridgeError === true;
  return { code: own ? error.code : write ? "unknown_outcome" : "unavailable", reason: own ? error.reason : "provider_operation_failed",
    message: own ? error.message : "T3 provider operation failed", op: "", target: "",
    retryable: own && error.code === "unavailable", side_effect: own ? error.sideEffect ?? "none" : write ? "possible" : "none",
    // Keep the stable public error code while preserving the sanitized cause
    // chain needed to distinguish Pi config EROFS/EACCES from model failures.
    details: own ? {} : { causes: diagnosticCauses(error) }, next_actions: [] };
}
export function caps(providerCapabilities, modes = [], { backgroundWork = false } = {}) {
  const enforcement = { "client-boundary": "provider", native: "sdk" }[providerCapabilities?.runtimePolicy?.enforcement] ?? "";
  return { threads: { read: false, fork: false, fork_from_turn: false, rollback: false, multiple_per_process: false },
    turns: { steer: false, queue_while_busy: false, background_work: backgroundWork === true },
    approvals: { native_modes: enforcement ? [...modes] : [], enforcement, questions: false, survive_restart: false }, subagents: { supported: false },
    hooks: { tool_result_note: false }, sessions: { export: false, import: false, path_bound: false },
    usage: { reports_served_model: false, reports_tokens: false } };
}
const threadStates = { not_loaded: "idle", idle: "idle", active: "running", archived: "ended", closed: "ended", error: "broken" };
const itemKinds = { user_message: "message", assistant_message: "message", reasoning: "reasoning", command_execution: "command",
  file_change: "file_change", tool_call: "tool_call", dynamic_tool: "tool_call", mcp_tool_call: "tool_call", proposed_plan: "plan", todo_list: "plan" };
const failureKinds = { usage_limit: "usage_limit", provider_error: "provider_error", transport_error: "provider_error",
  permission_error: "auth", validation_error: "internal", unknown: "internal" };
const terminalStates = new Set(["completed", "interrupted", "cancelled", "failed"]);
const refNative = (native) => native == null ? "" : JSON.stringify(native);
const id = (prefix) => `${prefix}:${randomUUID()}`;

// T3 是唯一 provider 边界；工厂的 open 必须返回真实 SessionRuntime 的薄包装。
export class Bridge {
  constructor({ instance = "runtime-t3", factory = null } = {}) {
    this.instance = instance;
    this.factory = factory;
    this.threads = new Map();
    this.info = { name: "runtime-t3", version: VERSION, caps: factory?.caps ?? caps() };
  }
  handshake() {
    const metadata = this.factory?.metadata;
    const drivers = metadata ? { [metadata.driver]: { sdk_version: metadata.sdk_version, caps: this.info.caps } } : {};
    return { manifest: { id: "runtime-t3", version: VERSION, contract: "1", kind: "external", external: null,
      provides: { "agent.runtime": "1" } }, operations: [],
      bridge: { version: VERSION, t3_commit: T3_COMMIT, drivers } };
  }
  probe() {
    return { ready: this.factory?.ready === true, reason: this.factory?.ready === true ? "" : "sandbox_runtime_not_connected" };
  }
  thread(ref) {
    const t = this.threads.get(ref?.id);
    if (!t || ref.instance !== this.instance || ref.native_id !== t.ref.native_id)
      throw fault("not_found", "thread_not_found", "T3 thread reference is not owned by this worker");
    return t;
  }
  turn(ref) {
    const t = this.thread(ref?.thread);
    const p = t.turns.get(ref.id);
    if (!p || ref.native_id !== t.turnRefs.get(p.id).native_id)
      throw fault("not_found", "turn_not_found", "T3 turn reference is not owned by this thread");
    return [t, p];
  }
  turnRef(t, p) { return t.turnRefs.get(p.id); }
  push(t, event) {
    const e = { ...event, cursor: id("event"), at: new Date().toISOString(), thread: t.ref };
    t.events.push(e);
    if (t.events.length > 4096) t.events.shift();
    for (const wake of t.waiters) wake();
    return e;
  }
  // 回放游标只做相等查找；worker 重启后旧游标明确失效。
  events(ref, cursor) {
    const t = this.thread(ref);
    const index = cursor ? t.events.findIndex((event) => event.cursor === cursor) : -1;
    if (cursor && index < 0) throw fault("precondition", "cursor_unavailable", "T3 worker does not retain this cursor");
    return t.events.slice(index + 1, index + 129);
  }
  async waitEvents(ref, cursor, signal, timeout) {
    const t = this.thread(ref);
    if (signal.aborted || this.events(ref, cursor).length) return;
    await new Promise((resolve) => {
      const finish = () => { clearTimeout(timer); t.waiters.delete(finish); signal.removeEventListener("abort", finish); resolve(); };
      const timer = setTimeout(finish, timeout);
      t.waiters.add(finish);
      signal.addEventListener("abort", finish, { once: true });
    });
  }
  updateState(t, force = false) {
    const waiting = [...t.requests.values()].some((request) => request.opened && !request.resolved);
    const state = !t.alive || t.disposition === "broken" ? "broken" : waiting ? "waiting" :
      t.active || t.startPending ? "running" : t.background ? "waiting" : t.providerState;
    if (force || t.state !== state) {
      t.state = state;
      this.push(t, { type: "thread.updated", state });
    }
  }
  emitRequest(t, key) {
    const pending = t.requests.get(key);
    if (!pending?.runtime || !pending?.item || pending.opened) return;
    const { runtime: request, item } = pending;
    if (request.status !== "pending") return;
    let prompt, options;
    if (item.type === "approval_request") {
      prompt = item.prompt ?? item.reason ?? item.title ?? "Approval required";
      options = (item.options ?? []).map((option) => ({ id: option.decision, label: option.label }));
    } else {
      // 多字段问题由 Answer.Fields 原样按 question.id 回传。
      prompt = item.questions.map((question) => question.question).join("\n");
      options = item.questions.length === 1 ? item.questions[0].options.map((option) =>
        ({ id: option.value ?? option.label, label: option.label })) : [];
    }
    pending.request = { ref: { thread: t.ref, id: key }, kind: item.type === "approval_request" ? "approval" : "question", prompt, options };
    pending.opened = true;
    this.push(t, { type: "request.opened", request: pending.request,
      ...(request.providerTurnId && t.turns.has(request.providerTurnId) ? { turn: this.turnRef(t, t.turns.get(request.providerTurnId)) } : {}) });
    this.updateState(t);
  }
  ingest(t, event) {
    if (t.state === "ended") return;
    switch (event.type) {
      case "provider_thread.updated":
        // provider 更新可以补齐 native ref；已发出的引用保持稳定，新的线程需确保后再对外返回。
        t.providerThread = event.providerThread;
        t.providerState = threadStates[event.providerThread.status];
        if (event.pendingBackgroundWork !== undefined) {
          t.background = event.pendingBackgroundWork;
          this.push(t, { type: "background.updated", pending: t.background });
        }
        this.updateState(t);
        break;
      case "provider_turn.updated": {
        const p = event.providerTurn;
        const previous = t.turns.get(p.id);
        t.turns.set(p.id, p);
        if (!t.turnRefs.has(p.id)) t.turnRefs.set(p.id, { thread: t.ref, id: p.id, native_id: refNative(p.nativeTurnRef) });
        if (p.status === "running") {
          t.active = p.id;
          if (previous?.status !== "running") this.push(t, { type: "turn.started", turn: this.turnRef(t, p), state: "running" });
          this.updateState(t);
          t.starting?.resolve({ ref: this.turnRef(t, p) });
          t.starting = null;
          if (t.cancelBeforeStart) {
            t.cancelBeforeStart = false;
            // 停止确认只来自后续 terminal；错误交给事件流故障路径。
            t.session.call("interruptTurn", { providerThread: t.providerThread, providerTurnId: p.id }).catch(() => this.streamLost(t));
          }
        }
        break;
      }
      case "turn.terminal": {
        const p = t.turns.get(event.providerTurnId);
        if (!p) throw fault("precondition", "turn_event_unmapped", "Terminal arrived before its provider turn");
        if (!terminalStates.has(event.status)) throw fault("invalid_input", "terminal_invalid", "Unknown provider terminal");
        if (t.terminal.has(p.id)) break;
        t.terminal.add(p.id);
        p.status = event.status;
        if (t.active === p.id) t.active = null;
        t.disposition = event.threadDisposition;
        t.providerState = "idle";
        t.startPending = false;
        this.push(t, { type: "turn.terminal", turn: this.turnRef(t, p), state: event.status,
          ...(event.failure ? { failure: { kind: failureKinds[event.failure.class], message: event.failure.message,
            ...(event.failure.resetAt ? { reset_at: event.failure.resetAt } : {}) } } : {}) });
        this.updateState(t, true);
        break;
      }
      case "turn_item.updated": {
        const item = event.turnItem;
        if (["approval_request", "user_input_request"].includes(item.type)) {
          const pending = t.requests.get(item.requestId) ?? {};
          pending.item = item;
          t.requests.set(item.requestId, pending);
          this.emitRequest(t, item.requestId);
          break;
        }
        const p = t.turns.get(item.providerTurnId);
        const kind = itemKinds[item.type];
        if (!p || !kind) break;
        if (item.streaming || ["pending", "running"].includes(item.status)) {
          const text = item.text ?? item.output ?? item.markdown;
          if (typeof text === "string") {
            const previous = t.text.get(item.id) ?? "";
            if (text.startsWith(previous) && text.length > previous.length)
              this.push(t, { type: "turn.delta", turn: this.turnRef(t, p), delta: text.slice(previous.length) });
            t.text.set(item.id, text);
          }
          break;
        }
        if (t.items.has(item.id)) break;
        const text = item.text ?? item.output ?? item.markdown;
        const mapped = { id: item.id, kind, text: typeof text === "string" ? text : "",
          data: { ...item } };
        t.items.set(item.id, { turn: p.id, item: mapped });
        this.push(t, { type: "turn.item", turn: this.turnRef(t, p), item: mapped });
        break;
      }
      case "runtime_request.updated": {
        const request = event.runtimeRequest;
        const pending = t.requests.get(request.id) ?? {};
        pending.runtime = request;
        t.requests.set(request.id, pending);
        if (request.status === "pending") this.emitRequest(t, request.id);
        else if (pending.opened && !pending.resolved) {
          pending.resolved = true;
          this.push(t, { type: "request.resolved", state: request.status, request: pending.request });
          this.updateState(t);
        }
        break;
      }
      case "background_work.updated":
        t.background = event.pending;
        this.push(t, { type: "background.updated", pending: event.pending });
        this.updateState(t);
        break;
      case "command_output.delta":
        if (t.active) this.push(t, { type: "turn.delta", turn: this.turnRef(t, t.turns.get(t.active)), delta: event.chunk });
        break;
    }
  }
  streamLost(t) {
    if (t.state === "ended") return;
    t.alive = false;
    if (t.starting) {
      const error = fault("unknown_outcome", "provider_stream_lost", "T3 stream disconnected after the turn was submitted");
      error.sideEffect = "possible";
      writeProviderDiagnostic({ phase: "streamLost", op: "runtime.start_turn", request: "provider stream", error });
      t.starting.resolve({ error });
    }
    t.starting = null;
    // 失联不能证明回合已停止；保留 active，绝不合成 terminal。
    this.updateState(t);
  }
  async startThread(spec) {
    if (!this.probe().ready) throw fault("unavailable", "sandbox_runtime_not_connected", "Sandbox T3 worker is not connected");
    if (!this.info.caps.approvals.native_modes.includes(spec.policy.mode))
      throw fault("precondition", "native_mode_unsupported", "Runtime does not advertise this native permission mode");
    if (!["seatbelt", "bwrap", "container"].includes(spec.policy.sandbox))
      throw fault("precondition", "sandbox_required", "A native sandbox is required");
    if (!spec.model.route || spec.model.route === "default" || spec.model.model === "default")
      throw fault("precondition", "model_unresolved", "Resolve the model route before opening a provider session");
    const t = { appId: id("thread"), ref: null, turns: new Map(), turnRefs: new Map(), requests: new Map(), items: new Map(), text: new Map(),
      terminal: new Set(), waiters: new Set(), events: [], state: "idle", providerState: "idle", active: null, alive: true, background: false, ordinal: 0, starting: null, cancelBeforeStart: false };
    // openSession 可能先发会话事件；等 ensureThread 完成后再映射已缓冲事件。
    const buffered = [];
    try {
      t.session = await this.factory.open(spec, t.appId, (event) => t.ref ? this.ingest(t, event) : buffered.push(event), () => t.ref && this.streamLost(t));
    } catch (error) {
      writeProviderDiagnostic({ phase: "openSession", op: "runtime.start_thread", request: "openSession", error });
      throw error;
    }
    try {
      t.providerThread = await t.session.call("ensureThread", { threadId: t.appId,
        modelSelection: t.session.modelSelection, runtimePolicy: t.session.runtimePolicy });
      t.ref = { instance: this.instance, id: t.providerThread.id, native_id: refNative(t.providerThread.nativeThreadRef) };
      this.threads.set(t.ref.id, t);
      for (const event of buffered) this.ingest(t, event);
      return t.ref;
    } catch (error) {
      writeProviderDiagnostic({ phase: "ensureThread", op: "runtime.start_thread", request: "ensureThread", error });
      await t.session.close();
      throw error;
    }
  }
  async startTurn(ref, input) {
    const t = this.thread(ref);
    if (!t.alive) throw fault("unavailable", "provider_stream_lost", "T3 provider is disconnected");
    if (t.active || t.starting || t.startPending) throw fault("precondition", "thread_busy", "T3 thread is already busy");
    if (input.attachments?.length || input.context?.length)
      throw fault("precondition", "turn_context_unmapped", "Attachment and context mapping is not connected yet");
    if (input.message.role !== "user") throw fault("invalid_input", "message_role_invalid", "Turn input must use the user role");
    t.ordinal++;
    const runId = id("run");
    t.startPending = true;
    const started = new Promise((resolve) => { t.starting = { resolve }; });
    try {
      await t.session.call("startTurn", { appThread: t.session.appThread, threadId: t.appId, runId,
        runOrdinal: t.ordinal, providerTurnOrdinal: t.ordinal, attemptId: id("attempt"), rootNodeId: id("node"),
        providerThread: t.providerThread, message: { messageId: id("message"), text: input.message.text, attachments: [], createdBy: "user", creationSource: "web" },
        modelSelection: t.session.modelSelection, runtimePolicy: t.session.runtimePolicy });
    } catch (error) {
      writeProviderDiagnostic({ phase: "startTurn.call", op: "runtime.start_turn", request: "startTurn", error });
      t.starting = null;
      t.startPending = false;
      throw error;
    }
    try {
      const outcome = await started;
      if (outcome.error) {
        writeProviderDiagnostic({ phase: "startTurn.stream", op: "runtime.start_turn", request: "provider stream", error: outcome.error });
        throw outcome.error;
      }
      return outcome.ref;
    } finally { t.startPending = false; }
  }
  async interrupt(ref) {
    const [t, p] = this.turn(ref);
    if (t.terminal.has(p.id)) return {};
    await t.session.call("interruptTurn", { providerThread: t.providerThread, providerTurnId: p.id });
    return {};
  }
  async cancelStart(ref) {
    const t = this.thread(ref);
    if (t.active) return this.interrupt(this.turnRef(t, t.turns.get(t.active)));
    if (t.startPending) t.cancelBeforeStart = true;
    return {};
  }
  async dispatch(name, args) {
    switch (name) {
      case "runtime.info": return this.info;
      case "runtime.probe": return this.probe();
      case "runtime.start_thread": return this.startThread(args.spec);
      case "runtime.resume_thread": {
        const t = this.thread(args.ref);
        if (!t.alive || t.state === "ended") throw fault("unavailable", "resume_failed", "T3 worker cannot resume this session");
        t.providerThread = await t.session.call("resumeThread", { providerThread: t.providerThread });
        return t.ref;
      }
      case "runtime.read_thread":
        throw fault("unavailable", "thread_history_unmapped", "T3 snapshot lacks stable turn/message associations");
      case "runtime.end_thread": {
        const t = this.thread(args.ref);
        if (t.active || t.startPending) throw fault("precondition", "thread_busy", "Interrupt and observe terminal before ending the thread");
        await t.session.close(); t.alive = false; t.background = false; t.state = "ended";
        this.push(t, { type: "thread.updated", state: "ended" }); return {};
      }
      case "runtime.start_turn": return this.startTurn(args.ref, args.input);
      case "runtime.interrupt_turn": return this.interrupt(args.turn);
      case "runtime.respond": {
        const t = this.thread(args.request.thread), pending = t.requests.get(args.request.id);
        if (!pending?.opened || pending.resolved || pending.runtime.status !== "pending")
          throw fault("precondition", "request_not_pending", "T3 request is no longer pending");
        const answer = args.answer;
        if (pending.item.type === "approval_request" && !answer.option_id)
          throw fault("invalid_input", "option_required", "Approval requires the original option ID");
        if (pending.item.type === "user_input_request" && pending.item.questions.length === 0)
          throw fault("precondition", "questions_missing", "T3 request did not provide its questions");
        if (answer.option_id && !pending.request.options.some((option) => option.id === answer.option_id))
          throw fault("invalid_input", "option_unknown", "Answer must preserve the provider option ID");
        const response = { requestId: args.request.id };
        if (pending.item.type === "approval_request") response.decision = answer.option_id;
        else response.answers = Object.keys(answer.fields ?? {}).length ? answer.fields : {
          [pending.item.questions[0].id]: answer.option_id || answer.text };
        if (answer.text) response.feedback = answer.text;
        await t.session.call("respondToRuntimeRequest", response); return {};
      }
      case "runtime.events": return this.events(args.ref, args.cursor);
      case "runtime.inspect": {
        const t = this.thread(args.ref);
        return { alive: t.alive, state: t.state, ...(t.active ? { turn: this.turnRef(t, t.turns.get(t.active)) } : {}), background_pending: t.background };
      }
      case "runtime.rollback_thread": throw fault("precondition", "rollback_unsupported", "Rollback mapping is not enabled");
      case "runtime.fork_thread": case "runtime.steer_turn": case "runtime.export_session": case "runtime.import_session":
        throw fault("unavailable", "capability_unavailable", "This T3 mapping is not enabled");
      default: throw fault("not_found", "method_unknown", "Unknown runtime bridge operation");
    }
  }
}
