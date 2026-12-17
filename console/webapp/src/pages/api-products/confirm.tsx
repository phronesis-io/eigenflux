import { useState } from "react";
import { Alert, Button, Form, Input, Modal, Space, Typography } from "antd";
import { beginSubmission, type Submission, ProductError, submit } from "./api";
import {
  changesDestination,
  price,
  warning,
  yuan,
  type Change,
  type Connection,
  type Result,
} from "./model";

export function ConfirmChange({
  change,
  onCancel,
  retry,
  onInvalid,
  onDone,
  onReload,
}: {
  change: Change;
  onCancel: (retry?: Submission) => void;
  retry?: Submission;
  onInvalid?: (e: ProductError) => void;
  onDone: (result: Result) => void;
  onReload: () => void;
}) {
  const { action, target, document } = change;
  const [submission, setSubmission] = useState(() => beginSubmission(change, retry));
  const { id, operator, reason } = submission;
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [locked, setLocked] = useState(!!retry);
  const [conflict, setConflict] = useState(false);
  const sale = String(document.price_micros ?? target?.price_micros ?? "0");
  const cost = String(document.cost_micros ?? target?.cost_micros ?? "0");
  const connection = (document.connection ?? target?.connection) as Connection;
  const suspend = action === "lifecycle" && document.lifecycle === "suspended";
  const impact = {
    create: "产品将保存为草稿。登记所需凭证并完成离线校验后，才可手动上架。",
    configuration: "保存后仍不对外提供服务。需另行确认上架，新版本生效后旧授权可能需要重新申请。",
    copy:
      target?.lifecycle === "active"
        ? "立即更新公开目录与搜索。已有授权和在途调用不受影响。"
        : "只更新产品名称和描述，保持当前状态。",
    credentials: "仅保留密钥的加密值，操作记录不含明文。停用后该凭证无法继续使用。",
    validate: "使用占位凭证检查输入和请求映射，有模拟响应时同时检查提取路径。不会向上游发出请求。",
    trial: "将向真实上游发送一次请求，可能产生费用或写入数据，占用产品额度，不扣客户余额。",
    lifecycle: suspend
      ? "立即从目录移除并停止新调用和自动探测。在途调用仍按原条件结算，历史数据保留。"
      : "将公开此产品并接受新调用。价格或调用版本已改变时，需要重新授权。部分已配置内置探测的上游会自动发出探测请求。",
  }[action];
  const danger = suspend || action === "trial" || !!document.retire_credential_id;
  const relisting = action === "lifecycle" && target?.lifecycle === "suspended";
  const previous = relisting ? target.last_listing : undefined;
  const delta = target ? BigInt(sale) - BigInt(previous?.price_micros ?? target.price_micros) : 0n;
  const back = () => onCancel(locked && action === "create" ? submission : undefined);
  const risk = warning(sale, cost);
  async function confirm() {
    if (busy || conflict) return;
    setBusy(true);
    setError("");
    try {
      onDone(await submit(change, operator, reason, id));
    } catch (e) {
      const known = e instanceof ProductError;
      if (
        known &&
        e.field &&
        onInvalid &&
        ["API_PRODUCT_INVALID", "API_PRODUCT_INCOMPLETE"].includes(e.code)
      ) {
        onInvalid(e);
        return;
      }
      const uncertain =
        !known || ["API_PRODUCT_UNAVAILABLE", "API_PRODUCT_TRIAL_PENDING", "INTERNAL"].includes(e.code);
      setError(uncertain ? "未能确认结果。请核对操作记录，或使用同一请求编号重试。编号 " + id : e.message);
      setConflict(known && ["API_PRODUCT_CONFLICT", "API_PRODUCT_STATE"].includes(e.code));
      setLocked(uncertain);
    } finally {
      setBusy(false);
    }
  }
  return (
    <Modal
      open
      centered
      styles={{ body: { maxHeight: "66dvh", overflowY: "auto" } }}
      width={600}
      title={"确认" + change.title}
      maskClosable={false}
      closable={!busy}
      keyboard={!busy}
      onCancel={back}
      footer={
        <Space>
          <Button disabled={busy} onClick={back}>
            返回
          </Button>
          {conflict && target ? (
            <Button type="primary" onClick={onReload}>
              放弃编辑并刷新
            </Button>
          ) : (
            <Button
              type="primary"
              danger={danger}
              disabled={conflict || !operator.trim() || !reason.trim()}
              loading={busy}
              onClick={confirm}
            >
              {locked ? "按原请求重试" : "确认" + change.title}
            </Button>
          )}
        </Space>
      }
    >
      <div className="ops-stack">
        <Alert message={impact} type={danger ? "warning" : "info"} showIcon />
        <div className="ops-preview">
          <div className="ops-line">
            <strong>{String(document.title ?? target?.title)}</strong>
            <strong>{price(sale)} / 次</strong>
          </div>
          <div>{String(document.description ?? target?.description ?? "")}</div>
          <Typography.Text type="secondary">
            {connection.method} {connection.url_template} · 成本 ¥{yuan(cost)} / 次
          </Typography.Text>
          {delta !== 0n && (
            <div>
              每次{delta > 0n ? "上调" : "下调"} ¥{yuan(String(delta > 0n ? delta : -delta))}
            </div>
          )}
        </div>
        {risk && !suspend && <Alert type="warning" message={risk} showIcon />}
        {connection.probe && !suspend && (
          <Alert
            type="warning"
            message={
              "自定义探测间隔 " +
              connection.probe.interval_ms / 1000 +
              " 秒，每次允许成本 " +
              connection.probe.allowed_cost_fen +
              " 分"
            }
          />
        )}
        {target && changesDestination(target, document) && (
          <Alert type="warning" message="将停用全部旧凭证。若上游需鉴权，请重新登记密钥。" />
        )}
        {!!document.retire_credential_id && (
          <div>
            将停用凭证{" "}
            {
              target?.credentials.find((c) => c.credential_id === document.retire_credential_id)
                ?.fingerprint
            }
          </div>
        )}
        {relisting &&
          (previous ? (
            <Typography.Text strong>
              与上次在售版本 v{previous.revision} 对比{change.differences?.length ? "" : "，价格和配置未变"}
            </Typography.Text>
          ) : (
            <Alert type="warning" message="缺少上次在售版本记录，请核对当前价格和配置后再上架。" />
          ))}
        {locked && retry && (
          <Alert showIcon type="warning" message={"上次提交结果未确认。将使用原请求编号重试 " + id} />
        )}
        {change.differences?.map((d) => (
          <div key={d.label}>
            <strong>{d.label}</strong>
            <div className="ops-grid ops-diff">
              <pre>原值 {d.before || "—"}</pre>
              <pre>新值 {d.after || "—"}</pre>
            </div>
          </div>
        ))}
        <Form layout="vertical" autoComplete="off" disabled={busy || locked || conflict}>
          <Form.Item required label="操作人（自报）">
            <Input
              maxLength={48}
              placeholder="填写姓名或工号"
              value={operator}
              onChange={(e) => setSubmission({ ...submission, operator: e.target.value })}
            />
          </Form.Item>
          <Form.Item required label="操作原因">
            <Input.TextArea
              rows={2}
              maxLength={500}
              placeholder="说明本次操作原因，请勿填写密钥"
              value={reason}
              onChange={(e) => setSubmission({ ...submission, reason: e.target.value })}
            />
          </Form.Item>
        </Form>
        {error && <Alert type="error" message={error} showIcon />}
      </div>
    </Modal>
  );
}
