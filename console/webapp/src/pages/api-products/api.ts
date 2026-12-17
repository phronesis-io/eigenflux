import { fields, canChange, type Change, type Result } from "./model.ts";

const base = "/console/api/v1/api-products";
const errors: Record<string, string> = {
  API_PRODUCT_INVALID: "输入无效，请检查必填项和字段格式",
  API_PRODUCT_FORBIDDEN: "请通过受信任的内网入口访问",
  API_PRODUCT_NOT_FOUND: "未找到该产品",
  API_PRODUCT_STATE: "当前状态不允许此操作，请刷新详情",
  API_PRODUCT_CONFLICT: "内容已变化或操作重复，请刷新详情后核对",
  API_PRODUCT_TRIAL_PENDING: "试调结果待确认，请查看记录，避免重复发起",
  API_PRODUCT_INCOMPLETE: "接入配置未通过检查，请核对映射、鉴权、限额与样例",
  API_PRODUCT_UNAVAILABLE: "产品服务暂不可用，请稍后重试",
  INTERNAL: "服务处理失败，请检查操作记录",
};
export class ProductError extends Error {
  code: string;
  field?: string;
  constructor(code: string, field?: string) {
    super(
      (field && fields[field] ? fields[field] + " · " : "") +
        (errors[code] ?? errors.API_PRODUCT_UNAVAILABLE),
    );
    this.code = code;
    this.field = field;
  }
}
export async function request<T>(path: string, body?: string, signal?: AbortSignal): Promise<T> {
  const response = await fetch(base + path, {
    method: body ? "POST" : "GET",
    body,
    signal: signal ?? AbortSignal.timeout(30000),
    mode: "same-origin",
    redirect: "error",
    cache: "no-store",
    headers: {
      "X-Console-Request": "api-products",
      ...(body ? { "Content-Type": "application/json" } : {}),
    },
  });
  if (!response.headers.get("content-type")?.includes("application/json"))
    throw new ProductError("API_PRODUCT_UNAVAILABLE");
  const data = await response.json();
  if (!response.ok) throw new ProductError(data?.error_code ?? "API_PRODUCT_UNAVAILABLE", data?.field);
  if (data?.code !== 0 || !data.data || typeof data.data !== "object" || Array.isArray(data.data))
    throw new ProductError("API_PRODUCT_UNAVAILABLE");
  return data.data;
}
export type Submission = { id: string; operator: string; reason: string; change: Change };

export function beginSubmission(change: Change, retry?: Submission): Submission {
  return retry ?? { id: crypto.randomUUID(), operator: "", reason: "", change };
}

export function submit(change: Change, operator: string, reason: string, id: string) {
  const { action, target, document } = change;
  if (target ? !canChange(target, action) : action !== "create")
    throw new ProductError("API_PRODUCT_STATE");
  const path = target ? "/" + target.product_id + "/" + action : "";
  return request<Result>(
    path,
    JSON.stringify({
      operator: operator.trim(),
      reason: reason.trim(),
      expected_edit_version: target?.edit_version ?? "0",
      request_id: id,
      document,
    }),
  );
}
