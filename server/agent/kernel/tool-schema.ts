// 统一 Agent 内核的工具参数校验：只认 JSON Schema 的常用子集，不依赖任何业务模块。
// 业务方通过 AgentToolSpec.parameters 声明，内核在调用 handler 之前拒绝未知/缺参/类型不符。

export interface KernelToolSpec {
  name: string;
  description?: string;
  parameters: Record<string, unknown>;
  /**
   * 严格模式：内核按 parameters 校验必填/类型/多余字段后才会调用 handler。
   * 存量提交工具默认不严格——它们的业务校验（冻结证据、阶段、范围）在 handler/领域服务里，
   * 内核不越位，避免把"证据不在冻结事实里"这类可纠正原因压成通用参数错误。
   */
  strictArgs?: boolean;
}

export type ToolArgumentErrorCode =
  | "TOOL_ARGS_NOT_OBJECT" | "REQUIRED" | "TYPE" | "ENUM" | "UNKNOWN_PROPERTY" | "TOO_MANY_ITEMS";

export interface ToolArgumentError {
  path: string;
  code: ToolArgumentErrorCode;
  message: string;
}

const ARRAY_LIMIT = 200;

function typeOf(value: unknown): string {
  if (value === null) return "null";
  if (Array.isArray(value)) return "array";
  return typeof value;
}

function matchesType(value: unknown, expected: string): boolean {
  switch (expected) {
    case "string": return typeof value === "string";
    case "number": return typeof value === "number" && Number.isFinite(value);
    case "integer": return typeof value === "number" && Number.isInteger(value);
    case "boolean": return typeof value === "boolean";
    case "array": return Array.isArray(value);
    case "object": return value !== null && typeof value === "object" && !Array.isArray(value);
    case "null": return value === null;
    default: return true; // 未识别的类型由业务方自己校验，内核不假装懂
  }
}

function validateValue(
  schema: Record<string, unknown>,
  value: unknown,
  path: string,
  errors: ToolArgumentError[],
): void {
  const declared = schema.type;
  if (typeof declared === "string" || Array.isArray(declared)) {
    const candidates = Array.isArray(declared) ? declared.map(String) : [declared];
    if (!candidates.some((type) => matchesType(value, type))) {
      errors.push({ path, code: "TYPE", message: `${path} 应为 ${candidates.join("|")}，实际 ${typeOf(value)}` });
      return;
    }
  }
  if (Array.isArray(schema.enum) && !schema.enum.some((item) => item === value)) {
    errors.push({ path, code: "ENUM", message: `${path} 不在允许取值内` });
  }
  if (typeof value === "string" && typeof schema.maxLength === "number" && value.length > schema.maxLength) {
    errors.push({ path, code: "TOO_MANY_ITEMS", message: `${path} 超过 ${schema.maxLength} 字符` });
  }
  if (Array.isArray(value)) {
    const limit = typeof schema.maxItems === "number" ? schema.maxItems : ARRAY_LIMIT;
    if (value.length > limit) {
      errors.push({ path, code: "TOO_MANY_ITEMS", message: `${path} 最多 ${limit} 项` });
    }
    const items = schema.items;
    if (items && typeof items === "object" && !Array.isArray(items)) {
      value.forEach((item, index) => validateValue(items as Record<string, unknown>, item, `${path}[${index}]`, errors));
    }
  }
  if (value && typeof value === "object" && !Array.isArray(value)) {
    validateObject(schema, value as Record<string, unknown>, path, errors);
  }
}

function validateObject(
  schema: Record<string, unknown>,
  value: Record<string, unknown>,
  path: string,
  errors: ToolArgumentError[],
): void {
  const properties = (schema.properties ?? {}) as Record<string, Record<string, unknown>>;
  const required = Array.isArray(schema.required) ? schema.required.map(String) : [];
  for (const key of required) {
    if (value[key] === undefined || value[key] === null) {
      errors.push({ path: `${path}.${key}`, code: "REQUIRED", message: `缺少必填字段 ${key}` });
    }
  }
  for (const [key, item] of Object.entries(value)) {
    const property = properties[key];
    if (!property) {
      // 只有显式声明 additionalProperties:false 才拒绝多余字段；否则保持向后兼容
      if (schema.additionalProperties === false) {
        errors.push({ path: `${path}.${key}`, code: "UNKNOWN_PROPERTY", message: `不允许的字段 ${key}` });
      }
      continue;
    }
    if (item === undefined) continue;
    validateValue(property, item, `${path}.${key}`, errors);
  }
}

/** 返回空数组表示通过；错误按字段路径给出，便于回喂模型就地改正。 */
export function validateToolArguments(
  spec: KernelToolSpec,
  args: unknown,
): ToolArgumentError[] {
  const errors: ToolArgumentError[] = [];
  if (args === undefined || args === null) return errors; // 空参由 required 校验兜底
  if (typeof args !== "object" || Array.isArray(args)) {
    return [{ path: "$", code: "TOOL_ARGS_NOT_OBJECT", message: "工具参数必须是对象" }];
  }
  // 存量工具只在 handler/领域服务里校验业务字段；内核只保证参数信封是对象。
  if (spec.strictArgs !== true) return errors;
  const parameters = spec.parameters ?? {};
  if (parameters.type !== undefined && parameters.type !== "object") return errors;
  validateObject(parameters, args as Record<string, unknown>, "$", errors);
  return errors;
}
