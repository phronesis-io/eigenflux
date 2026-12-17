import test from "node:test";
import assert from "node:assert/strict";
import {
  units,
  price,
  yuan,
  warning,
  canChange,
  blockers,
  buildMap,
  configurationChange,
  changesDestination,
  parseJSON,
  statuses,
  type Product,
} from "../src/pages/api-products/model.ts";
import { submit, ProductError } from "../src/pages/api-products/api.ts";

test("CNY is exact and blank is never free", () => {
  for (const invalid of ["", "  ", ".1", "-1", "1.0000001", "1e3", "0x1", "9007199254.740001"])
    assert.throws(() => units(invalid));
  assert.equal(units("0.015625"), "15625");
  assert.equal(units("0.012"), "12000");
  assert.equal(units("0"), "0");
  assert.equal(price("0"), "免费");
  assert.equal(yuan("1"), "0.000001");
  assert.equal(yuan(units("9007199254.74")), "9007199254.740000");
  assert.equal(units("1.01", 2), "101");
  assert.throws(() => units("1.001", 2));
  assert.match(warning("12000", "15625"), /0.003625/);
});
const p = {
  lifecycle: "active",
  credential_status: "missing",
  needs_validation: true,
  price_micros: "15625",
  cost_micros: "10000",
  product_id: "9223372036854775806",
  edit_version: "21",
  connection: { url_template: "https://example.invalid", method: "GET" },
  limits: { qps: 10 },
} as Product;
test("active and retired states protect writes, price patch omits provider data", () => {
  for (const action of ["configuration", "credentials", "trial", "validate"] as const)
    assert.equal(canChange(p, action), false);
  assert.equal(canChange(p, "copy"), true);
  assert.equal(canChange({ ...p, lifecycle: "retired" }, "copy"), false);
  assert.equal(blockers(p).length, 2);
  const change = configurationChange(p, {
    price_micros: "12000",
    cost_micros: p.cost_micros,
    limits: p.limits,
  });
  assert.deepEqual(change.document, { price_micros: "12000" });
  assert.throws(() => submit(change, "a", "b", "test"), ProductError);
  assert.ok(changesDestination(p, { connection: { ...p.connection, method: "POST" } }));
});
test("mapped keys and example documents validate before submission", () => {
  assert.deepEqual(buildMap([{ name: "language", path: "/lang" }]), { language: "/lang" });
  assert.throws(() =>
    buildMap(
      [
        { name: "X-Tag", path: "/a" },
        { name: "x-tag", path: "/b" },
      ],
      true,
    ),
  );
  assert.throws(() => buildMap([{ name: "authorization", path: "/token" }], true));
  assert.throws(() => buildMap([{ name: "lang", path: "lang" }]));
  assert.throws(() => parseJSON("[]", true));
  assert.throws(() => parseJSON("9223372036854775807"));
  assert.throws(() => statuses("200,300"));
});
test("credential retries keep the same request ID, no-store and same-origin", async (t) => {
  const sent: string[] = [];
  t.mock.method(globalThis, "fetch", async (url: string, options: RequestInit) => {
    assert.equal(url, "/console/api/v1/api-products/" + p.product_id + "/credentials");
    assert.equal(options.cache, "no-store");
    assert.equal(options.mode, "same-origin");
    sent.push(String(options.body));
    return Response.json({ error_code: "API_PRODUCT_CONFLICT", msg: "private" }, { status: 409 });
  });
  for (let i = 0; i < 2; i++)
    await assert.rejects(
      submit(
        {
          title: "",
          action: "credentials",
          target: { ...p, lifecycle: "draft" },
          document: { secret: "test-only" },
        },
        "op",
        "why",
        "same-unique-token",
      ),
      (e: Error) =>
        e instanceof ProductError && e.code === "API_PRODUCT_CONFLICT" && !e.message.includes("private"),
    );
  assert.equal(sent[0], sent[1]);
  assert.equal(JSON.parse(sent[0]).expected_edit_version, "21");
});
