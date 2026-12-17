import { useEffect, useRef, useState } from "react";
import {
  Alert,
  App,
  Button,
  Checkbox,
  Divider,
  Form,
  Input,
  InputNumber,
  Modal,
  Select,
  Space,
  Steps,
  Typography,
} from "antd";
import {
  buildMap,
  configurationChange,
  fields,
  parseJSON,
  pretty,
  price,
  statuses,
  supportsBodyAuth,
  units,
  warning,
  yuan,
  type Change,
  type Connection,
  type Mapping,
  type Product,
  type Result,
} from "./model";

import { ConfirmChange } from "./confirm";
import type { ProductError, Submission } from "./api";

type Mode = "create" | "copy" | "prices" | "technical" | "validate" | "trial" | "credentials";
type Props = {
  mode: Mode;
  product?: Product;
  onDone: (result: Result) => void;
  onReload: () => void;
  onClose: () => void;
};
const titles = {
  create: "接入新 API",
  copy: "编辑文案",
  prices: "调整价格与限额",
  technical: "编辑接入配置",
  validate: "离线校验",
  trial: "试调一次",
  credentials: "登记凭证",
};
const auth = [
  { label: "无需鉴权", value: "none" },
  { label: "Bearer Token", value: "bearer" },
  { label: "请求头", value: "header" },
  { label: "查询参数", value: "query" },
  { label: "JSON 字段", value: "body" },
];
type Values = {
  title: string;
  description: string;
  price: string;
  cost: string;
  url_template: string;
  method: string;
  schema: string;
  statuses: string;
  query_map: Mapping[];
  header_map: Mapping[];
  body_map: Mapping[];
  response_map: string;
  auth_scheme: string;
  auth_param: string;
  timeout_ms: number;
  max_request_bytes: number;
  max_response_bytes: number;
  probe: boolean;
  interval_ms: number;
  allowed_cost_fen: number;
  probe_input: string;
  qps: number;
  burst: number;
  max_concurrency: number;
  max_account_share_bps: number;
  daily_call_cap: number;
  budget: string;
  input: string;
  response?: string;
  secret: string;
  retire?: string;
};

function defaults(p?: Product) {
  const c = p?.connection;
  function rows(map?: Record<string, string>) {
    return Object.entries(map ?? {}).map(([name, path]) => ({ name, path }));
  }
  return {
    title: p?.title,
    description: p?.description ?? "",
    price: p ? yuan(p.price_micros) : "",
    cost: p ? yuan(p.cost_micros) : "",
    url_template: c?.url_template,
    method: c?.method ?? "GET",
    schema: pretty(c?.input_schema ?? { type: "object" }),
    statuses: c?.success_status.join(", ") ?? "200",
    query_map: rows(c?.query_map),
    header_map: rows(c?.header_map),
    body_map: rows(c?.body_map),
    response_map: c?.response_map ?? "",
    auth_scheme: c?.auth_scheme ?? "none",
    auth_param: c?.auth_param ?? "",
    timeout_ms: c?.timeout_ms ?? 10000,
    max_request_bytes: c?.max_request_bytes ?? 65536,
    max_response_bytes: c?.max_response_bytes ?? 1048576,
    probe: !!c?.probe,
    interval_ms: c?.probe?.interval_ms ?? 60000,
    allowed_cost_fen: c?.probe?.allowed_cost_fen ?? 0,
    probe_input: pretty(c?.probe?.input ?? {}),
    qps: 10,
    burst: 10,
    max_concurrency: 5,
    max_account_share_bps: 10000,
    daily_call_cap: 1000,
    ...p?.limits,
    budget: p ? yuan(p.limits.monthly_budget_fen, 2) : "100.00",
    input: "{}",
  };
}
function connection(v: Values): Connection {
  return {
    url_template: v.url_template.trim(),
    method: v.method,
    input_schema: parseJSON(v.schema, true),
    success_status: statuses(v.statuses),
    query_map: buildMap(v.query_map),
    header_map: buildMap(v.header_map, true),
    body_map: buildMap(v.body_map),
    response_map: v.response_map.trim(),
    auth_scheme: v.auth_scheme,
    auth_param: ["none", "bearer"].includes(v.auth_scheme) ? "" : v.auth_param.trim(),
    timeout_ms: v.timeout_ms,
    max_request_bytes: v.max_request_bytes,
    max_response_bytes: v.max_response_bytes,
    probe: v.probe
      ? {
          input: parseJSON(v.probe_input),
          interval_ms: v.interval_ms,
          allowed_cost_fen: v.allowed_cost_fen,
        }
      : null,
  };
}
function pricing(v: Values) {
  const { qps, burst, max_concurrency, max_account_share_bps, daily_call_cap } = v;
  return {
    price_micros: units(v.price),
    cost_micros: units(v.cost),
    limits: {
      qps,
      burst,
      max_concurrency,
      max_account_share_bps,
      daily_call_cap,
      monthly_budget_fen: Number(units(v.budget, 2)),
    },
  };
}
function buildChange(mode: Mode, v: Values, p?: Product): Change {
  const title = titles[mode];
  if (mode === "create")
    return {
      action: "create",
      title: "保存草稿",
      document: {
        title: v.title.trim(),
        description: v.description,
        ...pricing(v),
        connection: connection(v),
      },
    };
  if (!p) throw Error("请重新打开产品");
  const target = p;
  switch (mode) {
    case "copy": {
      const document = { title: v.title.trim(), description: v.description };
      if (p.title === document.title && p.description === document.description) throw Error("文案没有变化");
      return {
        action: "copy",
        title: "保存文案",
        target,
        document,
        differences: [
          { label: "产品名称", before: p.title, after: document.title },
          { label: "产品描述", before: p.description, after: document.description },
        ],
      };
    }
    case "technical":
      return configurationChange(p, { connection: connection(v) });
    case "prices":
      return configurationChange(p, pricing(v));
    case "credentials":
      return {
        action: mode,
        title: v.retire ? "轮换凭证" : title,
        target,
        document: { secret: v.secret, retire_credential_id: v.retire },
      };
    case "validate":
      return {
        action: mode,
        title,
        target,
        document: {
          input: parseJSON(v.input),
          response: v.response?.trim() ? parseJSON(v.response) : undefined,
        },
      };
    case "trial":
      return {
        action: mode,
        title,
        target,
        document: { input: parseJSON(v.input), confirmed: true, cost_micros: p.cost_micros },
      };
  }
}
const required = { required: true, whitespace: true, message: "请填写此项" };
const validate = (check: (v: string) => unknown) => ({
  validator: async (_: unknown, v: string) => {
    check(v ?? "");
  },
});
const money = validate((v) => units(v));
function integer(name: string, min: number, max: number, label = fields[name]) {
  return (
    <Form.Item
      label={label}
      name={name}
      rules={[
        {
          required: true,
          type: "integer",
          min,
          max,
          message: "请输入 " + min + " 至 " + max + " 的整数",
        },
      ]}
    >
      <InputNumber style={{ width: "100%" }} min={min} max={max} />
    </Form.Item>
  );
}
function MappingRows({ name }: { name: "query_map" | "header_map" | "body_map" }) {
  return (
    <Form.List
      name={name}
      rules={[
        {
          validator: async (_, rows) => {
            buildMap(
              (rows as Mapping[]).filter((row) => row?.name?.trim()),
              name === "header_map",
            );
          },
        },
      ]}
    >
      {(rows, { add, remove }, { errors }) => (
        <div className="ops-mapping">
          <div className="ops-line">
            <strong>{fields[name]}</strong>
            <Button
              size="small"
              type="link"
              aria-label={"添加" + fields[name] + "映射"}
              onClick={() => add({ name: "", path: "" })}
            >
              ＋ 添加映射
            </Button>
          </div>
          {rows.map((row) => (
            <div key={row.key} className="ops-row">
              <Form.Item name={[row.name, "name"]} rules={[required]}>
                <Input aria-label="上游参数名" placeholder="参数名，如 language" />
              </Form.Item>
              <span>←</span>
              <Form.Item name={[row.name, "path"]}>
                <Input aria-label="输入路径" placeholder="/lang" />
              </Form.Item>
              <Button danger type="text" onClick={() => remove(row.name)}>
                移除
              </Button>
            </div>
          ))}
          <Form.ErrorList errors={errors} />
        </div>
      )}
    </Form.List>
  );
}

function fieldLocation(field: string, mode: Mode): { step: number; name: keyof Values } {
  if (mode === "validate" || mode === "trial")
    return { step: 0, name: field === "response_map" ? "response" : "input" };
  const aliases: Record<string, keyof Values> = {
    auth_scheme: "auth_scheme",
    auth_param: "auth_param",
    url_template: "url_template",
    query_map: "query_map",
    header_map: "header_map",
    body_map: "body_map",
    response_map: "response_map",
    input_schema: "schema",
    price_micros: "price",
    cost_micros: "cost",
    limits: "qps",
    connection: "url_template",
    request_map: "url_template",
    probe: "probe_input",
  };
  const step = field.startsWith("auth_")
    ? 3
    : ["price_micros", "cost_micros", "limits"].includes(field)
      ? 2
      : 1;
  return { step, name: aliases[field] ?? "url_template" };
}

export function Editor({ mode, product, onDone, onClose, onReload }: Props) {
  const [change, stage] = useState<Change>();
  const [retry, setRetry] = useState<Submission>();
  const invalid = useRef<ProductError | undefined>(undefined);
  const pane = useRef<HTMLDivElement>(null);
  const [step, setStep] = useState(0);
  const [error, setError] = useState("");
  const [form] = Form.useForm<Values>();
  const { modal } = App.useApp();
  const creating = mode === "create";

  function showFieldError(e: ProductError) {
    invalid.current = e;
    setError(e.message);
    if (mode === "create" && e.field) setStep(fieldLocation(e.field, mode).step);
    setRetry(undefined);
    stage(undefined);
  }
  function focusField(open: boolean) {
    const issue = invalid.current;
    if (!open || !issue?.field) return;
    invalid.current = undefined;
    const { name } = fieldLocation(issue.field, mode);
    const path: keyof Values | ["header_map" | "query_map" | "body_map", number, "name"] =
      name === "header_map" || name === "query_map" || name === "body_map" ? [name, 0, "name"] : name;
    form.setFields([{ name: path, errors: [issue.message] }]);
    form.scrollToField(path, { focus: true });
  }

  const watch = { form, preserve: true };
  const method = Form.useWatch("method", watch);
  const scheme = Form.useWatch("auth_scheme", watch);
  const probe = Form.useWatch("probe", watch);
  const name = Form.useWatch("title", watch);
  const desc = Form.useWatch("description", watch);
  const sale = Form.useWatch("price", watch);
  const cost = Form.useWatch("cost", watch);
  const page = creating ? ["copy", "technical", "prices", "auth"][step] : mode;
  const final = !creating || step === 3;
  useEffect(() => {
    pane.current?.scrollTo(0, 0);
  }, [step]);
  useEffect(() => {
    const guard = (event: BeforeUnloadEvent) => {
      if (form.isFieldsTouched() || step > 0) {
        event.preventDefault();
        event.returnValue = true;
      }
    };
    window.addEventListener("beforeunload", guard);
    return () => window.removeEventListener("beforeunload", guard);
  }, [form, step]);
  const close = () => {
    if (form.isFieldsTouched() || step > 0)
      modal.confirm({
        title: retry ? "草稿可能已创建，确认放弃本次重试？" : "放弃未保存的内容？",
        content: retry ? "请先在列表核对结果，避免重复创建。" : undefined,
        okText: "放弃",
        cancelText: "继续编辑",
        onOk: onClose,
      });
    else onClose();
  };
  function finish() {
    setError("");
    if (!final) {
      setStep(step + 1);
      return;
    }
    try {
      stage(buildChange(mode, form.getFieldsValue(true), product));
    } catch (e) {
      setError((e as Error).message);
    }
  }
  let hint = "";
  try {
    hint = warning(units(sale ?? ""), units(cost ?? ""));
  } catch {
    /* Field rules give the detailed error. */
  }
  return (
    <>
      <Modal
        open={!change}
        afterOpenChange={focusField}
        centered
        title={titles[mode]}
        width={720}
        maskClosable={false}
        onCancel={close}
        footer={
          <Space>
            <Button onClick={close}>取消</Button>
            {creating && step > 0 && !retry && (
              <Button
                onClick={() => {
                  setStep(step - 1);
                  setError("");
                }}
              >
                上一步
              </Button>
            )}
            <Button type="primary" onClick={() => (retry ? stage(retry.change) : form.submit())}>
              {final ? "核对并继续" : "下一步"}
            </Button>
          </Space>
        }
      >
        <div className="ops-editor" ref={pane}>
          {creating && (
            <Steps
              size="small"
              current={step}
              items={["基本信息", "请求与响应", "成本与限额", "鉴权"].map((title) => ({ title }))}
            />
          )}
          {retry && (
            <Alert
              type="warning"
              showIcon
              message="草稿创建结果未确认，已保留原表单。核对后可按原请求重试。"
            />
          )}
          <Form
            form={form}
            disabled={!!retry}
            layout="vertical"
            initialValues={defaults(product)}
            onFinish={finish}
            autoComplete="off"
            scrollToFirstError={{ focus: true }}
            onValuesChange={(changed) => {
              setError("");
              for (const name of ["header_map", "query_map", "body_map"] as const) {
                if (name in changed) form.setFields([{ name, errors: [] }]);
              }
            }}
          >
            {page === "copy" && (
              <>
                <Form.Item
                  label="产品名称"
                  name="title"
                  rules={[
                    required,
                    validate((v) => {
                      if (new TextEncoder().encode(v).length > 512) throw Error("名称需在 512 字节以内");
                    }),
                  ]}
                >
                  <Input placeholder="如 城市地址解析" maxLength={512} />
                </Form.Item>
                <Form.Item
                  label="产品描述"
                  name="description"
                  rules={[
                    validate((v) => {
                      if (new TextEncoder().encode(v).length > 16000)
                        throw Error("描述需在 16000 字节以内");
                    }),
                  ]}
                >
                  <Input.TextArea rows={4} placeholder="说明功能、输入及返回内容" />
                </Form.Item>
                <div className="ops-preview">
                  <Typography.Text type="secondary">目录预览</Typography.Text>
                  <div className="ops-line">
                    <strong>{name || "产品名称"}</strong>
                    {product && price(product.price_micros)}
                  </div>
                  <div>{desc || "暂无描述"}</div>
                </div>
              </>
            )}
            {page === "technical" && (
              <>
                <div className="ops-url">
                  <Form.Item label="方法" name="method">
                    <Select
                      options={["GET", "POST", "PUT", "PATCH", "DELETE"].map((value) => ({ value }))}
                    />
                  </Form.Item>
                  <Form.Item
                    label="HTTPS 上游地址"
                    name="url_template"
                    rules={[
                      required,
                      validate((v) => {
                        let url: URL;
                        try {
                          url = new URL(v);
                        } catch {
                          throw Error("请输入完整 HTTPS 地址");
                        }
                        if (
                          url.protocol !== "https:" ||
                          url.username ||
                          url.password ||
                          /[?#]/.test(v) ||
                          /[{}]/.test(url.host) ||
                          !url.hostname.includes(".")
                        )
                          throw Error("仅支持公网 HTTPS 地址，请移除查询串、凭证和片段");
                      }),
                    ]}
                  >
                    <Input placeholder="https://api.example.invalid/places/{city}" />
                  </Form.Item>
                </div>
                <Form.Item
                  label="输入 JSON Schema"
                  name="schema"
                  rules={[required, validate((v) => parseJSON(v, true))]}
                  extra="路径占位符 {city} 读取输入中的 city 字段。请勿填写密钥。"
                >
                  <Input.TextArea className="ops-code" autoSize={{ minRows: 3, maxRows: 10 }} />
                </Form.Item>
                <Typography.Text type="secondary">
                  用 JSON Pointer 指定参数来源，例如 /lang。留空表示完整输入。
                </Typography.Text>
                <MappingRows name="query_map" />
                <MappingRows name="header_map" />
                <MappingRows name="body_map" />
                <div className="ops-grid">
                  <Form.Item
                    label="响应提取路径"
                    name="response_map"
                    rules={[{ pattern: /^\//, message: "路径应以 / 开头" }]}
                  >
                    <Input placeholder="如 /data/items，留空返回全部" />
                  </Form.Item>
                  <Form.Item label="成功状态码" name="statuses" rules={[required, validate(statuses)]}>
                    <Input placeholder="200, 201" />
                  </Form.Item>
                </div>
                <Divider plain>请求限制</Divider>
                <div className="ops-grid">
                  {integer("timeout_ms", 1, 120000)}
                  {integer("max_request_bytes", 1, 1048576)}
                  {integer("max_response_bytes", 1, 16777216)}
                </div>
                <Form.Item name="probe" valuePropName="checked">
                  <Checkbox>启用自定义探测（会产生真实请求与上游成本）</Checkbox>
                </Form.Item>
                {probe && (
                  <>
                    <div className="ops-grid">
                      {integer("interval_ms", 5000, Number.MAX_SAFE_INTEGER, "探测间隔（毫秒）")}
                      {integer("allowed_cost_fen", 0, 900719925474, "单次允许成本（分）")}
                    </div>
                    <Form.Item
                      label="探测输入 JSON"
                      name="probe_input"
                      rules={[required, validate((v) => parseJSON(v))]}
                    >
                      <Input.TextArea rows={3} className="ops-code" />
                    </Form.Item>
                  </>
                )}
              </>
            )}
            {page === "prices" && (
              <>
                <div className="ops-grid">
                  <Form.Item
                    label="售价（元 / 次）"
                    name="price"
                    rules={[required, money]}
                    extra="最多六位小数，填 0 表示免费"
                  >
                    <Input inputMode="decimal" prefix="¥" placeholder="0.015625" />
                  </Form.Item>
                  <Form.Item label="上游成本（元 / 次）" name="cost" rules={[required, money]}>
                    <Input inputMode="decimal" prefix="¥" placeholder="0.010000" />
                  </Form.Item>
                </div>
                {hint && <Alert type="warning" showIcon message={hint} />}
                <Divider plain>调用限额</Divider>
                <div className="ops-grid">
                  {integer("qps", 1, 2147483647)}
                  {integer("burst", 1, 2147483647)}
                  {integer("max_concurrency", 1, 2147483647)}
                  {integer("max_account_share_bps", 1, 10000, "单账户上限（10000 基点为 100%）")}
                  {integer("daily_call_cap", 1, Number.MAX_SAFE_INTEGER)}
                  <Form.Item
                    label="月预算（元）"
                    name="budget"
                    rules={[
                      required,
                      validate((v) => {
                        if (units(v, 2) === "0") throw Error("预算必须大于 0");
                      }),
                    ]}
                  >
                    <Input prefix="¥" inputMode="decimal" />
                  </Form.Item>
                </div>
              </>
            )}
            {(page === "auth" || mode === "technical") && (
              <>
                <Form.Item
                  name="auth_scheme"
                  label="鉴权方式"
                  extra={
                    supportsBodyAuth(method) ? undefined : "JSON 字段鉴权仅适用于 POST、PUT 和 PATCH。"
                  }
                  dependencies={["method"]}
                  rules={[
                    validate((v) => {
                      if (v === "body" && !supportsBodyAuth(form.getFieldValue("method")))
                        throw Error("请更换鉴权方式，或将请求方法改为 POST、PUT 或 PATCH");
                    }),
                  ]}
                >
                  <Select
                    options={auth.map((item) => ({
                      ...item,
                      disabled: item.value === "body" && !supportsBodyAuth(method),
                    }))}
                  />
                </Form.Item>
                {scheme && !["none", "bearer"].includes(scheme) && (
                  <Form.Item
                    name="auth_param"
                    label="鉴权参数名"
                    rules={[
                      required,
                      { pattern: /^[a-zA-Z0-9_-]+$/, message: "仅支持字母、数字、横线与下划线" },
                      validate((v) => {
                        const map =
                          scheme === "body" ? "body_map" : scheme === "header" ? "header_map" : "query_map";
                        const rows: Mapping[] = form.getFieldValue(map) ?? [];
                        if (
                          rows.some((row) =>
                            scheme === "query"
                              ? row.name?.trim() === v.trim()
                              : row.name?.trim().toLowerCase() === v.trim().toLowerCase(),
                          )
                        )
                          throw Error("鉴权参数与请求映射重名，请修改参数名");
                      }),
                    ]}
                  >
                    <Input placeholder={scheme === "header" ? "X-API-Key" : "api_key"} />
                  </Form.Item>
                )}
                <Alert
                  showIcon
                  type="info"
                  message={
                    creating
                      ? "保存草稿后再登记密钥并离线校验。产品需要手动上架。"
                      : "更换请求方法、地址或鉴权配置会停用现有凭证。修改接入配置后需重新校验。"
                  }
                />
              </>
            )}
            {page === "credentials" && product && (
              <>
                <Form.Item label="同时停用旧凭证" name="retire">
                  <Select
                    allowClear
                    placeholder="仅新增，保留现有凭证"
                    options={product.credentials
                      .filter((c) => c.status !== "retired")
                      .map((c) => ({ value: c.credential_id, label: c.fingerprint + " · " + c.status }))}
                  />
                </Form.Item>
                <Form.Item
                  label="新密钥"
                  name="secret"
                  extra="密钥只写入一次，保存后无法查看。请勿粘贴到备注、文案或样例。"
                  rules={[
                    required,
                    validate((v) => {
                      if (/[\r\n]/.test(v) || new TextEncoder().encode(v).length > 8192)
                        throw Error("密钥只允许单行且不超过 8192 字节");
                    }),
                  ]}
                >
                  <Input.Password autoComplete="new-password" visibilityToggle={false} />
                </Form.Item>
              </>
            )}
            {(page === "validate" || page === "trial") && (
              <>
                <Alert
                  showIcon
                  type={page === "trial" ? "warning" : "info"}
                  message={
                    page === "trial"
                      ? "将请求真实上游，可能产生费用和写入。"
                      : "仅校验约束与映射，不会请求真实上游。样例中请勿填入密钥。"
                  }
                />
                <Form.Item
                  label="样例输入 JSON"
                  name="input"
                  rules={[required, validate((v) => parseJSON(v))]}
                >
                  <Input.TextArea rows={5} className="ops-code" />
                </Form.Item>
                {page === "validate" && (
                  <Form.Item
                    label="模拟响应 JSON（选填）"
                    name="response"
                    rules={[
                      validate((v) => {
                        if (v.trim()) parseJSON(v);
                      }),
                    ]}
                  >
                    <Input.TextArea
                      rows={4}
                      className="ops-code"
                      placeholder="填写后同时检查响应提取路径"
                    />
                  </Form.Item>
                )}
              </>
            )}
            {error && <Alert type="error" message={error} showIcon />}
          </Form>
        </div>
      </Modal>
      {change && (
        <ConfirmChange
          change={change}
          retry={retry}
          onInvalid={showFieldError}
          onCancel={(pending) => {
            setRetry(pending);
            stage(undefined);
          }}
          onDone={onDone}
          onReload={onReload}
        />
      )}
    </>
  );
}
