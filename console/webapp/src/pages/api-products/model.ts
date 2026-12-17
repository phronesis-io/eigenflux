export const states = {
  draft: "草稿",
  active: "已上架",
  suspended: "已下架",
  retired: "已退役",
} as const;
export type State = keyof typeof states;
export type Summary = {
  product_id: string;
  revision: string;
  edit_version: string;
  updated_at: number;
  title: string;
  description: string;
  lifecycle: State;
  needs_validation: boolean;
  price_micros: string;
  cost_micros: string;
  credential_status: "active" | "missing" | "none";
};
export type Limits = {
  qps: number;
  burst: number;
  max_concurrency: number;
  max_account_share_bps: number;
  daily_call_cap: number;
  monthly_budget_fen: number;
};
export type Connection = {
  method: string;
  url_template: string;
  input_schema: Record<string, unknown>;
  query_map: Record<string, string>;
  header_map: Record<string, string>;
  body_map: Record<string, string>;
  response_map: string;
  success_status: number[];
  timeout_ms: number;
  max_request_bytes: number;
  max_response_bytes: number;
  auth_scheme: string;
  auth_param: string;
  probe: null | { input: unknown; interval_ms: number; allowed_cost_fen: number };
};
export type Credential = {
  credential_id: string;
  fingerprint: string;
  status: string;
  rotated_at: number;
};
type Configuration = Pick<Summary, "price_micros" | "cost_micros"> & {
  connection: Connection;
  limits: Limits;
};
export type Product = Summary &
  Configuration & {
    last_listing?: Configuration & { revision: string; credential_ids: string[] };
    credentials: Credential[];
    trial_enabled: boolean;
  };
export type HistoryEntry = {
  event_id: string;
  dimension: string;
  from_state: string;
  to_state: string;
  reason: string;
  actor: string;
  created_at: number;
};
export type Page<T> = { items: T[]; next_cursor: string };
export type Result = Pick<Summary, "product_id" | "edit_version" | "revision" | "lifecycle"> & {
  check?: "request" | "request_response";
  trial?: {
    status: number;
    outcome: string;
    latency_ms: number;
    cost_micros: string;
    error_code?: string;
    shape?: string;
  };
};
export type Action =
  | "create"
  | "copy"
  | "configuration"
  | "credentials"
  | "validate"
  | "lifecycle"
  | "trial";
export type Change = {
  action: Action;
  title: string;
  document: Record<string, unknown>;
  target?: Product;
  differences?: { label: string; before: string; after: string }[];
};
export function units(value: string, places = 6): string {
  const match = /^(\d+)(?:\.(\d+))?$/.exec(value.trim());
  if (!match || (match[2]?.length ?? 0) > places) throw Error("请输入非负金额，最多 " + places + " 位小数");
  const amount = BigInt(match[1] + (match[2] ?? "").padEnd(places, "0"));
  if (amount > 900719925474n * 10n ** BigInt(places - 2)) throw Error("金额超出上限");
  return String(amount);
}
export function yuan(value: string | number, places = 6) {
  const n = String(value).padStart(places + 1, "0");
  return n.slice(0, -places) + "." + n.slice(-places);
}
export function price(value: string) {
  return value === "0" ? "免费" : "¥" + yuan(value);
}
export function warning(sale: string, cost: string) {
  const diff = BigInt(cost) - BigInt(sale);
  return [sale === "0" ? "免费开放" : "", diff > 0n ? "每次低于成本 ¥" + yuan(String(diff)) : ""]
    .filter(Boolean)
    .join("，");
}
export function blockers(p: Summary) {
  return [
    p.credential_status === "missing" ? "缺少有效凭证" : "",
    p.needs_validation ? "需离线校验" : "",
  ].filter(Boolean);
}
export function canConfigure(p: Summary) {
  return p.lifecycle === "draft" || p.lifecycle === "suspended";
}
export function canChange(p: Summary, action: Action) {
  if (p.lifecycle === "retired" || action === "create") return false;
  return action === "copy" || action === "lifecycle" || canConfigure(p);
}

export type Mapping = { name: string; path: string };
export function buildMap(rows: Mapping[] = [], header = false) {
  const keys = new Set<string>();
  return Object.fromEntries(
    rows.map(({ name, path }) => {
      const key = name?.trim();
      const identity = header ? key?.toLowerCase() : key;
      if (!key || keys.has(identity)) throw Error("映射名不能为空或重复");
      if (
        header &&
        (!/^[a-z0-9_-]+$/i.test(key) ||
          /^(host|authorization|cookie|connection|content-length|transfer-encoding|upgrade|keep-alive|te|trailer|idempotency-key|proxy-.*)$/i.test(
            key,
          ))
      )
        throw Error("请求头名称无效，鉴权请单独设置");
      const pointer = path?.trim() ?? "";
      if (pointer && !pointer.startsWith("/")) throw Error("映射路径需要以 / 开头");
      keys.add(identity);
      return [key, pointer];
    }),
  );
}

export const pretty = (v: unknown) => JSON.stringify(v, null, 2);
export function parseJSON(value: string, objectOnly = false) {
  let data;
  try {
    data = JSON.parse(value, (_, v) => {
      if (
        typeof v === "number" &&
        (!Number.isFinite(v) || (Number.isInteger(v) && !Number.isSafeInteger(v)))
      )
        throw Error();
      return v;
    });
  } catch {
    throw Error("请填写有效 JSON，超长数字请用字符串");
  }
  if (objectOnly && (!data || typeof data !== "object" || Array.isArray(data)))
    throw Error("需要 JSON 对象");
  return data;
}
export function statuses(value: string) {
  const codes = value.split(",").map((v) => v.trim());
  if (!codes.every((v) => /^2\d\d$/.test(v))) throw Error("请填写 200 至 299 的状态码，用英文逗号分隔");
  return codes.map(Number);
}

export const fields: Record<string, string> = {
  title: "产品名称",
  description: "产品描述",
  price_micros: "售价",
  cost_micros: "上游成本",
  limits: "限额",
  connection: "接入配置",
  url_template: "上游地址",
  method: "请求方法",
  input_schema: "输入 JSON Schema",
  request_map: "请求参数映射",
  query_map: "查询参数",
  header_map: "请求头",
  body_map: "JSON 请求体",
  response_map: "响应提取路径",
  success_status: "成功状态码",
  timeout_ms: "超时（毫秒）",
  max_request_bytes: "请求上限（字节）",
  max_response_bytes: "响应上限（字节）",
  auth_scheme: "鉴权方式",
  auth_param: "鉴权参数名",
  probe: "定时探测",
  qps: "每秒请求数",
  burst: "突发请求数",
  max_concurrency: "最大并发数",
  max_account_share_bps: "单账户上限（基点）",
  daily_call_cap: "日调用上限",
  monthly_budget_fen: "月预算（元）",
  input: "样例输入",
};
export function formatField(key: string, value: unknown) {
  if (key.endsWith("_micros")) return "¥" + yuan(String(value));
  if (key.endsWith("_fen")) return "¥" + yuan(String(value), 2);
  return typeof value === "object" ? pretty(value) : String(value) || "—";
}

export function supportsBodyAuth(method: string) {
  return ["POST", "PUT", "PATCH"].includes(method);
}

// PostgreSQL JSONB can reorder object keys. Array order remains significant.
function comparable(value: unknown) {
  return JSON.stringify(value, (_, v) =>
    v && typeof v === "object" && !Array.isArray(v)
      ? Object.fromEntries(
          Object.keys(v)
            .sort()
            .map((k) => [k, v[k]]),
        )
      : v,
  );
}

function compareConfiguration(target: Configuration, values: Partial<Configuration>) {
  const document: Record<string, unknown> = {};
  const differences: NonNullable<Change["differences"]> = [];
  function compare(key: string, before: unknown, after: unknown) {
    const label = fields[key] ?? key;
    if (comparable(before) !== comparable(after)) {
      differences.push({ label, before: formatField(key, before), after: formatField(key, after) });
    }
  }
  for (const k of Object.keys(values) as (keyof typeof values)[]) {
    const value = values[k];
    const n = differences.length;
    if (value && typeof value === "object") {
      const before: Record<string, unknown> = { ...(target[k] as Connection | Limits) };
      for (const [key, v] of Object.entries(value)) compare(key, before[key], v);
    } else compare(k, target[k], value);
    if (n !== differences.length) document[k] = value;
  }
  return { document, differences };
}
export function configurationChange(target: Product, values: Partial<Configuration>): Change {
  const { document, differences } = compareConfiguration(target, values);
  if (!differences.length) throw Error("配置没有变化");
  return { action: "configuration", title: "保存配置", target, document, differences };
}
export function lifecycle(p: Product): Change {
  const active = p.lifecycle === "active";
  const change: Change = {
    action: "lifecycle",
    title: active ? "下架" : p.lifecycle === "draft" ? "上架" : "重新上架",
    target: p,
    document: { lifecycle: active ? "suspended" : "active" },
  };
  const previous = p.last_listing;
  if (p.lifecycle === "suspended" && previous) {
    const { price_micros, cost_micros, connection, limits } = p;
    const { differences } = compareConfiguration(previous, {
      price_micros,
      cost_micros,
      connection,
      limits,
    });
    const current = p.credentials.filter((c) => c.status === "active").map((c) => c.credential_id);
    const describe = (ids: string[]) =>
      ids
        .slice()
        .sort()
        .map((id) => "#" + id)
        .join("、") || "无";
    const before = describe(previous.credential_ids);
    const after = describe(current);
    if (before !== after) differences.push({ label: "有效凭证编号", before, after });
    change.differences = differences;
  }
  return change;
}

export function changesDestination(p: Product, doc: Change["document"]) {
  const next = doc.connection as Connection | undefined;
  return (
    !!next &&
    (["url_template", "auth_scheme", "auth_param", "method"] as const).some(
      (k) => p.connection[k] !== next[k],
    )
  );
}
