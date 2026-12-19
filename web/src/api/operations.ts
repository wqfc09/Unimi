import { idempotencyKey, invoke } from "./client";
import type { OpRequest, OpResult } from "./contract";

export interface InputProperty {
  type?: string | string[];
  title?: string;
  description?: string;
  doc?: string;
  default?: unknown;
  enum?: unknown[];
  pattern?: string;
  minimum?: number;
  maximum?: number;
}

export interface InputSchema {
  type?: string;
  properties?: Record<string, InputProperty>;
  required?: string[];
}

export interface OperationDefinition {
  name: string;
  summary?: string;
  description?: string;
  doc?: string;
  risk?: string;
  mode?: string;
  input_schema?: InputSchema;
  schema?: InputSchema;
}

/** tools.search 的返回值在不同插件版本中可能包一层 data/results，统一在边界适配。 */
export function operationDefinitions(value: unknown): OperationDefinition[] {
  if (Array.isArray(value)) return value.filter(isDefinition);
  const root = value && typeof value === "object" ? value as Record<string, unknown> : {};
  const candidates = [root.operations, root.results, root.tools, root.data];
  for (const candidate of candidates) {
    if (candidate && typeof candidate === "object") {
      const nested = operationDefinitions(candidate);
      if (nested.length) return nested;
    }
  }
  return isDefinition(root) ? [root] : [];
}

function isDefinition(value: unknown): value is OperationDefinition {
  return !!value && typeof value === "object" && typeof (value as Record<string, unknown>).name === "string";
}

export function schemaOf(definition: OperationDefinition): InputSchema {
  return definition.input_schema ?? definition.schema ?? { type: "object", properties: {} };
}

export function isUnknownOutcome(result: OpResult | undefined): boolean {
  return result?.error?.code === "unknown_outcome";
}

export function isWriteOperation(name: string, risk?: string): boolean {
  if (risk) return risk !== "read";
  return !/^(?:hub\.overview|hub\.listeners|tools\.search|work\.(?:status|wait)|op\.trace|.*\.list|.*\.get|.*\.search)$/.test(name);
}

// 同一参数的重复提交沿用幂等键；用户变更参数时开始一次新的动作。
export function createActionInvoker() {
  let active: { fingerprint: string; key: string } | undefined;
  return async function invokeAction<T>(name: string, args: unknown, risk?: string): Promise<OpResult<T>> {
    const request: OpRequest = { name, args };
    if (isWriteOperation(name, risk)) {
      const fingerprint = JSON.stringify([name, args]);
      if (fingerprint !== active?.fingerprint) active = { fingerprint, key: idempotencyKey() };
      request.idempotency_key = active.key;
    }
    return invoke<T>(request);
  };
}
