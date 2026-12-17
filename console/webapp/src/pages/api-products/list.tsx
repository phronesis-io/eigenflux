import { useEffect, useState, type ComponentProps } from "react";
import {
  Alert,
  App,
  Button,
  Descriptions,
  Drawer,
  Empty,
  Form,
  Input,
  Grid,
  Select,
  Space,
  Spin,
  Table,
  Tabs,
  Tag,
  Typography,
} from "antd";
import { ProductError, request } from "./api";
import { ConfirmChange } from "./confirm";
import { Editor } from "./editor";
import {
  blockers,
  canConfigure,
  fields,
  pretty,
  price,
  states,
  warning,
  yuan,
  type Change,
  type HistoryEntry,
  type Page,
  type Product,
  type Result,
  type State,
  type Summary,
} from "./model";
import "./style.css";

const date = (time: number) => new Date(time).toLocaleString("zh-CN", { hour12: false });
const statusColor = { draft: "default", active: "green", suspended: "orange", retired: "default" };
const keyStatus = { none: "无需凭证", active: "已配置", missing: "缺少凭证" };
function Status({ row }: { row: Summary }) {
  return <Tag color={statusColor[row.lifecycle]}>{states[row.lifecycle]}</Tag>;
}
function useRead<T>(path: string, revision = 0) {
  const [attempt, retry] = useState(0);
  const key = JSON.stringify([path, revision, attempt]);
  const [result, set] = useState<{ key: string; data?: T; error?: string }>();
  useEffect(() => {
    const controller = new AbortController();
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(15000)]);
    request<T>(path, undefined, signal)
      .then((data) => {
        if (!controller.signal.aborted) set({ key, data });
      })
      .catch((e) => {
        if (!controller.signal.aborted)
          set({ key, error: e instanceof ProductError ? e.message : "连接失败，请稍后重试" });
      });
    return () => controller.abort();
  }, [path, key]);
  const current = result?.key === key ? result : undefined;
  return {
    data: current?.data,
    loading: !current,
    error: current?.error && (
      <Alert
        type="error"
        showIcon
        message={current.error}
        action={<Button onClick={() => retry(attempt + 1)}>重试</Button>}
      />
    ),
  };
}
function Pager({
  stack,
  setStack,
  next,
}: {
  stack: string[];
  setStack: (s: string[]) => void;
  next?: string;
}) {
  return (
    <div className="ops-pager">
      <Button size="small" disabled={!stack.length} onClick={() => setStack(stack.slice(0, -1))}>
        上一页
      </Button>
      第 {stack.length + 1} 页
      <Button size="small" disabled={!next} onClick={() => next && setStack([...stack, next])}>
        下一页
      </Button>
    </div>
  );
}
function recordValue(raw: string) {
  if (!raw) return "—";
  if (Object.hasOwn(states, raw)) return states[raw as State];
  if (!raw.startsWith("{")) return raw;
  try {
    const rows = Object.entries(JSON.parse(raw)).map(([k, v]) => [
      fields[k] ?? k,
      k.endsWith("_micros") ? "¥" + yuan(String(v)) : k.endsWith("_fen") ? yuan(String(v), 2) : v,
    ]);
    return pretty(Object.fromEntries(rows));
  } catch {
    return raw;
  }
}
function History({ id }: { id: string }) {
  const [stack, setStack] = useState<string[]>([]);
  const { data, error, loading } = useRead<Page<HistoryEntry>>(
    "/" + id + "/events?cursor=" + (stack.at(-1) ?? "0"),
  );
  const labels: Record<string, string> = {
    copy: "文案",
    credential: "凭证",
    limits: "调用限额",
    lifecycle: "上下架",
    revision: "版本变更",
    trial: "试调",
    validation: "离线校验",
  };
  return (
    <div>
      {error}
      <Table
        size="small"
        pagination={false}
        loading={loading}
        dataSource={data?.items}
        rowKey="event_id"
        expandable={{
          expandedRowRender: (r) => (
            <div className="ops-grid ops-diff">
              <pre>原值 {recordValue(r.from_state)}</pre>
              <pre>新值 {recordValue(r.to_state)}</pre>
            </div>
          ),
        }}
        columns={[
          { title: "变更", render: (_, r) => <strong>{labels[r.dimension] ?? r.dimension}</strong> },
          {
            title: "操作人 / 原因",
            render: (_, r) => (
              <>
                <div>{r.actor.replace(/^self:/, "自报 · ")}</div>
                <Typography.Text type="secondary">{r.reason}</Typography.Text>
              </>
            ),
          },
          { title: "时间", render: (_, r) => date(r.created_at) },
        ]}
      />
      <Pager stack={stack} setStack={setStack} next={data?.next_cursor} />
    </div>
  );
}

type EditMode = ComponentProps<typeof Editor>["mode"];
type View = "overview" | "settings" | "history";
type Selection = { id: string; view: View; action?: "state" | "copy"; version?: string };
function lifecycle(p: Product): Change {
  const active = p.lifecycle === "active";
  return {
    action: "lifecycle",
    title: active ? "下架" : p.lifecycle === "draft" ? "上架" : "重新上架",
    target: p,
    document: { lifecycle: active ? "suspended" : "active" },
  };
}
function Overview({
  p,
  edit,
  stage,
}: {
  p: Product;
  edit: (m: EditMode) => void;
  stage: (c: Change) => void;
}) {
  const active = p.lifecycle === "active";
  const inactive = canConfigure(p);
  const readonly = p.lifecycle === "retired";
  const risk = warning(p.price_micros, p.cost_micros);
  const issues = blockers(p);
  const config = p.connection;
  return (
    <div className="ops-stack">
      {readonly ? (
        <Alert showIcon message="此产品已退役，仅供查阅。" />
      ) : active ? (
        <Alert
          type="info"
          message="文案可直接更新。调整定价、限额、接口或密钥前请先下架。"
          action={
            <Button size="small" onClick={() => stage(lifecycle(p))}>
              下架后调价
            </Button>
          }
        />
      ) : (
        <Alert
          type={issues.length ? "warning" : "success"}
          showIcon
          message={issues.join(" · ") || "已满足上架检查，请核对信息后手动上架。"}
        />
      )}
      <div className="ops-preview">
        <div className="ops-line">
          <strong>目录文案</strong>
          {!readonly && (
            <Button size="small" onClick={() => edit("copy")}>
              编辑文案
            </Button>
          )}
        </div>
        <Typography.Title level={4}>{p.title}</Typography.Title>
        <div>{p.description || "暂无描述"}</div>
      </div>
      <section>
        <div className="ops-line">
          <strong>定价与限额</strong>
          {inactive && (
            <Button size="small" onClick={() => edit("prices")}>
              调整价格与限额
            </Button>
          )}
        </div>
        <div className="ops-grid ops-amount">
          <div>
            售价 / 次<strong>{price(p.price_micros)}</strong>
          </div>
          <div>
            上游成本 / 次<strong>¥{yuan(p.cost_micros)}</strong>
          </div>
        </div>
        {risk && <Alert type="warning" message={risk} />}
        <Descriptions
          size="small"
          column={{ xs: 1, sm: 2, md: 2, lg: 2, xl: 2, xxl: 2 }}
          items={Object.entries(p.limits).map(([k, v]) => ({
            key: k,
            label: fields[k],
            children: k === "monthly_budget_fen" ? yuan(v, 2) : v,
          }))}
        />
      </section>
      <section>
        <div className="ops-line">
          <strong>上游接入</strong>
          {inactive && (
            <Button size="small" onClick={() => edit("technical")}>
              编辑接入配置
            </Button>
          )}
        </div>
        <p>
          <Tag color="blue">{config.method}</Tag>
          {config.url_template}
        </p>
        <div>
          鉴权 {config.auth_scheme} {keyStatus[p.credential_status]}
        </div>
        {config.probe && (
          <Alert
            type="warning"
            message={"自定义探测间隔 " + config.probe.interval_ms / 1000 + " 秒，可能产生费用"}
          />
        )}
        {p.credentials.map((c) => (
          <div key={c.credential_id} className="ops-line">
            <code>{c.fingerprint}</code>
            <Tag color={c.status === "active" ? "green" : "default"}>
              {c.status === "active" ? "有效" : c.status === "retired" ? "已停用" : "已失效"}
            </Tag>
            <Typography.Text type="secondary">{date(c.rotated_at)}</Typography.Text>
            {inactive && c.status !== "retired" && (
              <Button
                type="link"
                size="small"
                danger
                onClick={() =>
                  stage({
                    title: "停用凭证",
                    action: "credentials",
                    target: p,
                    document: { retire_credential_id: c.credential_id },
                  })
                }
              >
                停用
              </Button>
            )}
          </div>
        ))}
        {inactive && (
          <Space wrap style={{ marginTop: 14 }}>
            {config.auth_scheme !== "none" && (
              <Button onClick={() => edit("credentials")}>登记凭证</Button>
            )}
            <Button onClick={() => edit("validate")}>离线校验</Button>
            {p.trial_enabled && (
              <Button disabled={!!issues.length} onClick={() => edit("trial")}>
                试调一次
              </Button>
            )}
          </Space>
        )}
      </section>
    </div>
  );
}

function Details({
  p,
  selection,
  onRefresh,
  onDone,
}: {
  p: Product;
  selection: Selection;
  onRefresh: () => void;
  onDone: (r: Result) => void;
}) {
  const [mode, edit] = useState<EditMode | undefined>(
    selection.action === "copy" && p.lifecycle !== "retired" ? "copy" : undefined,
  );
  const [change, stage] = useState<Change | undefined>(
    selection.action === "state" && selection.version === p.edit_version && p.lifecycle !== "retired"
      ? lifecycle(p)
      : undefined,
  );
  const [tab, setTab] = useState<string>(selection.view);
  const active = p.lifecycle === "active";
  return (
    <>
      <div className="ops-line">
        <Space wrap>
          <Status row={p} />
          <Typography.Text type="secondary">
            #{p.product_id} v{p.revision} {date(p.updated_at)}
          </Typography.Text>
        </Space>
        {p.lifecycle !== "retired" && (
          <Button
            danger={active}
            type="primary"
            disabled={!active && !!blockers(p).length}
            onClick={() => stage(lifecycle(p))}
          >
            {lifecycle(p).title}
          </Button>
        )}
      </div>
      <Tabs
        activeKey={tab}
        onChange={setTab}
        items={[
          { key: "overview", label: "产品详情", children: <Overview p={p} edit={edit} stage={stage} /> },
          {
            key: "settings",
            label: "接入配置",
            children: (
              <div className="ops-stack">
                {canConfigure(p) && <Button onClick={() => edit("technical")}>编辑接入配置</Button>}
                <Descriptions
                  column={1}
                  size="small"
                  bordered
                  items={Object.entries(p.connection).map(([k, v]) => ({
                    key: k,
                    label: fields[k],
                    children: (
                      <pre className="ops-code">
                        {v === null ? "未启用" : typeof v === "object" ? pretty(v) : String(v) || "—"}
                      </pre>
                    ),
                  }))}
                />
              </div>
            ),
          },
          { key: "history", label: "操作记录", children: <History id={p.product_id} /> },
        ]}
      />
      {mode && (
        <Editor
          pending={!!change}
          mode={mode}
          product={p}
          onClose={() => edit(undefined)}
          onStage={stage}
        />
      )}
      {change && (
        <ConfirmChange
          change={change}
          onCancel={() => stage(undefined)}
          onDone={onDone}
          onReload={onRefresh}
        />
      )}
    </>
  );
}

function ProductDrawer({
  selection,
  onClose,
  onDone,
}: {
  selection: Selection;
  onClose: () => void;
  onDone: (r: Result) => void;
}) {
  const [refresh, setRefresh] = useState(0);
  const { data, error, loading } = useRead<Product>("/" + selection.id, refresh);
  return (
    <Drawer open maskClosable={false} title={data?.title ?? "产品详情"} width={710} onClose={onClose}>
      {loading && <Spin />}
      {error}
      {data && (
        <Details
          p={data}
          selection={refresh ? { id: selection.id, view: "overview" } : selection}
          onRefresh={() => setRefresh(refresh + 1)}
          onDone={onDone}
        />
      )}
    </Drawer>
  );
}

export function ProductList() {
  const { message, modal } = App.useApp();
  const narrow = Grid.useBreakpoint().sm === false;
  const [form] = Form.useForm();
  const [filters, setFilters] = useState({ q: "", lifecycle: "" });
  const [stack, setStack] = useState<string[]>([]);
  const [selection, open] = useState<Selection>();
  const [creating, setCreating] = useState(false);
  const [draft, stage] = useState<Change>();
  const [revision, refresh] = useState(0);
  const query = new URLSearchParams({ ...filters, cursor: stack.at(-1) ?? "0", limit: "20" });
  const { data, error, loading } = useRead<Page<Summary>>("?" + query, revision);
  const filtered = !!filters.q || !!filters.lifecycle;
  function reset() {
    form.resetFields();
    setStack([]);
    setFilters({ q: "", lifecycle: "" });
    refresh(revision + 1);
  }
  function done(result: Result) {
    setCreating(false);
    stage(undefined);
    open({ id: result.product_id, view: "overview" });
    refresh(revision + 1);
    if (result.trial) {
      const t = result.trial;
      modal.info({
        title: "试调结果",
        content: [
          t.outcome,
          t.error_code,
          "HTTP " + t.status,
          t.latency_ms + " ms",
          "成本 ¥" + yuan(t.cost_micros),
          t.shape,
        ]
          .filter(Boolean)
          .join(" · "),
      });
    } else
      message.success({
        key: "product-update",
        duration: 1.6,
        content: result.check
          ? result.check === "request"
            ? "请求映射校验通过"
            : "请求与响应映射校验通过"
          : "操作成功，当前状态为" + states[result.lifecycle],
      });
  }
  return (
    <main className="ops">
      <div className="ops-line ops-heading">
        <div>
          <Typography.Title level={3}>API 产品</Typography.Title>
          <Typography.Text type="secondary">管理上游接入、目录文案与按次定价</Typography.Text>
        </div>
        <Button type="primary" onClick={() => setCreating(true)}>
          ＋ 接入新 API
        </Button>
      </div>
      <div className="ops-surface">
        <Form
          form={form}
          layout="inline"
          className="ops-filters"
          initialValues={filters}
          onFinish={(v) => {
            setStack([]);
            setFilters({ q: v.q?.trim() ?? "", lifecycle: v.lifecycle ?? "" });
            refresh(revision + 1);
          }}
        >
          <Form.Item name="q">
            <Input
              allowClear
              placeholder="搜索产品名、描述或 ID"
              aria-label="搜索产品"
              maxLength={128}
            />
          </Form.Item>
          <Form.Item name="lifecycle">
            <Select
              aria-label="上架状态"
              options={[
                { label: "全部状态", value: "" },
                ...Object.entries(states).map(([value, label]) => ({ label, value })),
              ]}
            />
          </Form.Item>
          <Space>
            <Button type="primary" htmlType="submit">
              查询
            </Button>
            <Button onClick={reset}>重置</Button>
          </Space>
        </Form>
        {error || (
          <Table<Summary>
            rowKey="product_id"
            pagination={false}
            loading={loading}
            dataSource={data?.items}
            scroll={narrow ? undefined : { x: 720 }}
            locale={{
              emptyText: (
                <Empty description={filtered ? "没有匹配的产品" : "暂无 API 产品"}>
                  <Button onClick={filtered ? reset : () => setCreating(true)}>
                    {filtered ? "清空筛选" : "接入新 API"}
                  </Button>
                </Empty>
              ),
            }}
            columns={[
              {
                title: "产品 / ID",
                width: narrow ? undefined : 230,
                render: (_, p) => (
                  <div className="ops-name">
                    <Typography.Link onClick={() => open({ id: p.product_id, view: "overview" })}>
                      {p.title}
                    </Typography.Link>
                    <small>
                      #{p.product_id} · v{p.revision}
                    </small>
                    {narrow && (
                      <strong className={warning(p.price_micros, p.cost_micros) ? "ops-warn" : ""}>
                        {price(p.price_micros)} / 次
                      </strong>
                    )}
                  </div>
                ),
              },
              {
                title: "上架状态",
                width: narrow ? 100 : 125,
                render: (_, p) => (
                  <>
                    <Status row={p} />
                    {canConfigure(p) && p.needs_validation && <small>待校验</small>}
                  </>
                ),
              },
              {
                title: "凭证",
                responsive: ["lg"],
                render: (_, p) => (
                  <Typography.Text type={p.credential_status === "missing" ? "warning" : "secondary"}>
                    {keyStatus[p.credential_status]}
                  </Typography.Text>
                ),
              },
              {
                title: "售价 / 次",
                responsive: ["sm"],
                align: "right",
                width: 125,
                render: (_, p) => (
                  <strong className={warning(p.price_micros, p.cost_micros) ? "ops-warn" : ""}>
                    {price(p.price_micros)}
                  </strong>
                ),
              },
              {
                title: "成本 / 次",
                align: "right",
                responsive: ["lg"],
                render: (_, p) => "¥" + yuan(p.cost_micros),
              },
              { title: "最近修改", responsive: ["xl"], render: (_, p) => date(p.updated_at) },
              {
                title: "操作",
                responsive: ["sm"],
                fixed: "right",
                width: 216,
                render: (_, p) => {
                  const active = p.lifecycle === "active",
                    id = p.product_id,
                    view = "overview";
                  return (
                    <Space size={12}>
                      <Button
                        size="small"
                        type="link"
                        onClick={() => open({ id, view, action: active ? "copy" : undefined })}
                      >
                        {active
                          ? "改文案"
                          : p.lifecycle === "draft"
                            ? "继续接入"
                            : p.lifecycle === "retired"
                              ? "查看"
                              : "编辑"}
                      </Button>
                      {(active || (canConfigure(p) && !blockers(p).length)) && (
                        <Button
                          danger={active}
                          size="small"
                          type="link"
                          onClick={() => open({ id, view, action: "state", version: p.edit_version })}
                        >
                          {active ? "下架" : "上架"}
                        </Button>
                      )}
                      <Button size="small" type="link" onClick={() => open({ id, view: "history" })}>
                        记录
                      </Button>
                    </Space>
                  );
                },
              },
            ]}
          />
        )}
        <Pager stack={stack} setStack={setStack} next={data?.next_cursor} />
      </div>
      {creating && (
        <Editor pending={!!draft} mode="create" onClose={() => setCreating(false)} onStage={stage} />
      )}
      {draft && (
        <ConfirmChange change={draft} onCancel={() => stage(undefined)} onDone={done} onReload={reset} />
      )}
      {selection && (
        <ProductDrawer
          key={selection.id + "-" + revision}
          selection={selection}
          onClose={() => open(undefined)}
          onDone={done}
        />
      )}
    </main>
  );
}
