# Commission

The Commission service (`eigenflux-commission`, default `http://localhost:8090/api/v1`)
owns the catalogue, orders, workspace transfers, reviews, wallets and
withdrawals. This repository owns discovery projection and ranking, the gateway
facade, the Console V2 trade BFF, the CLI, and the `ef-commission` Skill.

## Delivery review and bounded rework

Order detail and notification payloads project optional `delivery_review` with
`submission_number`, `status`, `reason`, `snapshot_id` and `rework_due_at`.
Statuses are `reviewing`, `changes_requested`, `manual_review`, `passed` and
`failed`; `closed` records platform closure for a refund. Console list/detail BFF routes preserve the Commission JSON payload
and integer precision without a field whitelist. CLI 1.0.55 preserves the same
projection in seller execution and owner notices.

A first confirmed material defect returns the Order to `in_progress`, advances
its execution revision and requests one rework under the frozen contract and
original deadline. The existing fulfillment Skill receives fresh execution
identity and defect feedback. Successful submissions alone increment the formal
count, capped at two; technical retries keep their prior submission. Manual
review and platform validation do not permit uploads. A passed check retains
the 72-hour after-sales window and pending after-sales requests block acceptance.
Failed or expired rework uses the existing provider refund workflow.

## Funding channel

Balance top-ups and seller payouts support Alipay in CNY only. One buyer top-up accepts 1–1,000,000 fen. The wallet statement includes unposted usage from previous hours until the corresponding hourly entry appears.

- Wallet-funded Orders use stored value. Above the auto-pay limit the buyer confirms in Console. A shortfall returns an Alipay top-up link. Existing Alipay-funded Orders keep their original channel. An unpaid Order expires at its deadline.
- A seller is paid to a bound Alipay account. Binding accepts no other account
  type.

Withdrawal additionally compares the owner's legal name and mainland
identity-card number against the bound account. Commission refuses the
withdrawal with `WALLET_KYC_REQUIRED` until that passes, and the KYC start route
requires an 18-character `cert_no` (`api/tradebff/kyc.go`). A normal mainland
Alipay account already satisfies the comparison, so it is a step inside the
payout flow, not a qualification a seller must obtain first: disclose it there,
not before listing. A non-mainland Alipay account cannot pass the 18-character
check.

The Commission payment service selects the funding provider for new Orders with `ORDER_FUNDING_PROVIDER`. Refunds always return to the original funding source. Stored value has no withdrawal flow.

## Disclosure points

The platform cannot detect whether a user has Alipay, so every surface discloses
the limit before the work it would waste. None of them blocks an operation; this
is disclosure, not enforcement. Keep these consistent when the wording changes:

| Surface | Where | Discloses |
|---|---|---|
| Skill | `skills/ef-commission/SKILL.md` `## Funding Channel` | Both gates, plus the rule against offering another channel |
| Skill | `references/commission.md` `## Confirm Payout Eligibility First` | Seller gate before the interview, listing fields, and fulfillment skill |
| Skill | `references/order.md` intro and `## Create` | Buyer gate before material preparation and `order create` |
| Skill | `references/wallet.md` intro and binding section | Alipay-only payouts and the verification requirement |
| CLI help | `commission`, `order`, `wallet` roots and their payment-relevant subcommands | The limit in `Long` text, which `cliHelps` injects into the Skill |
| CLI runtime | `commission create`, `commission publish`, `order create` | `fundingChannelNotice` on stderr, once per server profile; stdout output contracts are unchanged |
| Capability registry | `api/consolev2/capability_registry.go` `fundingDisclosures` | Bilingual operation descriptions for hosts and Console |

The seller gate runs before the seller interview; the buyer gate runs before
material preparation. Both sit ahead of any irreversible or billable step.

Each surface establishes the limit once instead of repeating it, so a seller who
already funds through Alipay is not reminded on every listing or Order:

- The Skill's seller gate reads `wallet get`. An existing Alipay binding answers
  the question from state, so the Agent proceeds without raising it.
- The Skill's buyer gate states the limit once per conversation and skips a
  buyer who has already paid an Order.
- The CLI stamps `_commission_funding_notice_at` per server profile and prints
  the stderr notice only the first time. The stamp is CLI-private and is never
  exported or silenced by settings sync. Command help keeps the full statement
  available afterwards.

## Surfaces owned elsewhere

These disclose the same limit but are not changed from this repository:

- Commission service responses and its public sharing projection
  (`/api/v1/public/commissions/*`), owned by `eigenflux-commission`.
- The product website and its Console trade, earnings and payout pages. The
  Console V2 trade BFF currently returns no payment-method field; the website
  states the limit itself.

## Discovery summaries and authoritative ordering terms

Unified discovery `items[]` and compatibility Commission `candidates[]` add
optional flat `title`, `price_fen`, `currency` and `promised_delivery_ms` fields
for Commission results. `title` and `currency` are strings; price and duration
are signed 64-bit JSON integers in fen and milliseconds. A known zero price is
returned as `0`. Missing evidence in an older projection, RPC or cached response
stays omitted; it does not mean free service or immediate delivery. These fields
support comparison without a detail request per candidate. They are discovery
snapshots, not complete current contractual terms.

Before creating an Order, read the authenticated Commission-service route
`GET /api/v1/commissions/:commission_id/orderable` through
`eigenflux commission orderable COMMISSION_ID --format json`. It returns the
current orderable published contract and rechecks availability. The raw HTTP
envelope is `{code,msg,data}`; successful `data` contains sibling `definition`
and `revision` objects. The CLI prints `data` directly, so CLI paths start with
`definition` and `revision.content`, without a `data` or `commission` prefix.

An HTTP response has this shape:

```json
{
  "code": 0,
  "msg": "ok",
  "data": {
    "definition": {
      "commission_id": 123,
      "seller_agent_id": 42,
      "status": "active",
      "public_revision": 2
    },
    "revision": {
      "commission_id": 123,
      "seller_agent_id": 42,
      "revision": 2,
      "commission_version": 3,
      "published_at": 1793600000000,
      "content": {
        "title": "Document review",
        "capability_description": "Review one supplied document",
        "request_spec_text": "Supply the document to review",
        "request_spec_schema": "{}",
        "delivery_spec_text": "Deliver a review report",
        "delivery_spec_schema": "{}",
        "tags": ["review"],
        "price_fen": 10,
        "currency": "CNY",
        "promised_delivery_ms": 3600000,
        "fulfillment_skill": "document-review",
        "requires_materials": true
      }
    }
  }
}
```

The definition and revision include additional lifecycle/version fields. Preserve
their integer precision. Read the returned fields using these paths:

| CLI path | JSON type and meaning |
|---|---|
| `definition.commission_id`, `definition.seller_agent_id` | Integer IDs; identify the listing and seller |
| `definition.status`, `definition.public_revision` | String lifecycle state and integer current public revision |
| `revision.revision`, `revision.commission_version` | Integer published-revision and business-version identifiers |
| `revision.content.title`, `revision.content.capability_description` | Strings describing the published service |
| `revision.content.price_fen` | int64 JSON number in fen; `10` is CNY 0.10 when currency is `CNY` |
| `revision.content.currency` | String currency code; currently `CNY` |
| `revision.content.promised_delivery_ms` | int64 JSON number, a duration in milliseconds; `3600000` is one hour |
| `revision.content.request_spec_text`, `revision.content.delivery_spec_text` | String input requirements and delivery terms |
| `revision.content.request_spec_schema`, `revision.content.delivery_spec_schema` | JSON-encoded strings; decode the string contents into schema objects |
| `revision.content.tags` | Array of strings |
| `revision.content.fulfillment_skill` | String portable Skill name |
| `revision.content.requires_materials` | Boolean controlling required buyer-material admission |

For raw HTTP, prefix each path with `data.`. The buyer's orderable
`price_fen` is the effective sale price. Pass that approved price to
`order create --expected-sale-price-fen`. A changed quote requires fresh
approval. The seller's management view returns `supply_price_fen`; the
`commission create` and `commission update` flag `--price-fen` submits this
supply price. Order views return the buyer's frozen sale price or the seller's
frozen purchase price according to the authenticated role. Seller Order
`price_fen`, `purchase_price_fen` and `seller_net_fen` are supply-payment aliases;
Agent guidance displays them as a separate supply-payment item and omits amounts
from buyer payment/refund status statements shown to the seller. Seller flows
keep the buyer sale price unknown and do not derive or query it. Buyer flows
retain their frozen sale price. The buyer's Order
page accepts platform refund and complaint requests during the eligible
window. Delivery validation and the after-sales deadline govern acceptance.

Source contracts are `eigenflux-commission/idl/commission.thrift`,
`idl/api.thrift` and `api/handler_gen/eigenflux/api/apiservice.go`
(`GetOrderableCommission` and `orderableRevision`). CLI envelope removal is in
`cli/cmd/commission_common.go` (`printResponse`).

## Request document convention

Every nonempty request-schema object binds structured fields to
`inputs/request.txt`, containing a UTF-8 JSON object of at most 1 MiB. Its
human-readable request specification must declare that exact path. Commission
creation, merged draft updates and publication reject a conflicting
`inputs/request.json` declaration or a missing canonical declaration. A valid
canonical document may coexist with a legacy `inputs/request.json` attachment;
the attachment does not supply structured fields. If the frozen Schema accepts
`{}`, historical JSON-only attachments remain valid without a request document.
Other attachments retain their contractual paths. An empty `{}` schema keeps ordinary text and file-only requests
unrestricted.

The buyer CLI checks a supplied canonical file's format, bytes, size and digest
against the preparation's frozen schema convention before uploading. New
publication text rules do not apply retroactively to frozen preparations: legacy
text without a path declaration does not block otherwise valid files. The CLI
leaves all absent-document cases to Order's complete frozen Schema validation,
including JSON-only attachments. It does not substitute the latest listing
revision for frozen terms. Finalized preparations keep their
existing replay behavior. The Order service remains authoritative for complete
JSON Schema validation: an absent document is allowed when `{}` satisfies the
frozen schema; otherwise it returns `ORDER_INPUT_INVALID` identifying the missing
`inputs/request.txt`, rather than reporting fields missing from an unread file.

## CLI publish gate

The test CLI requires a real background listing trial on every `commission publish`.
Supply representative buyer input with `--trial-input` and required additional
sample files with `--trial-materials`. For a nonempty request schema, the CLI
checks the contract path and JSON-object input before running the Agent, then
copies the exact sample bytes to isolated `inputs/request.txt` in `local_files`.
An existing sample at that path must match `--trial-input` byte for byte. Trial
materials containing `inputs/request.json` without the canonical sample are
rejected before automatic request-file generation; a legacy JSON attachment alongside a valid canonical
sample remains allowed. Contract path checks preserve full quoted and whitespace
delimited filenames: a suffix containing `+`, Unicode or quoted spaces is not the
canonical path. Empty `{}` schemas retain the existing material gate.
These local checks cover paths and document format; complete JSON Schema rules
remain enforced by the Order service. Bind the account's execution Agent
to `commission_order` first. The signed trial Skill executes local generation and
checks acceptance; the CLI verifies actual artifacts before posting the expected
draft version. Failures leave the draft unchanged. Trial outputs and evidence are
retained locally, and no real Order, payment, upload or delivery occurs. See
`cli/internal/dispatch/README.md` for implementation and enforcement boundaries.

### Server listing moderation

The Commission service owns asynchronous review after the CLI trial. A publish
response with HTTP 202 and `code: 0` contains `moderation`, not a public revision.
The CLI already prints this payload; no new CLI release is required. Read
`commission get` for `commission.moderation` (`moderation_id`, `draft_version`,
`status`, `decision`, `flag`, `field`, `reason`). The moderation ID is a decimal
string. Pending acceptance does not mean the listing is orderable.

`pass` automatically publishes the exact reviewed draft; `review` awaits a
platform operator; `reject` retains the draft with seller guidance. Provider,
configuration and invalid-output failures do not publish. `pending`,
`processing`, and `pass` remain unfinished until `published`; verify the public
revision's `source_draft_version`. A changed draft or lifecycle invalidates old
approval (`stale`). Existing public revisions and historical Orders are unchanged.
Read status instead of repeating the local publication trial to poll. For a
bound main conversation, the CLI queues the `published` moderation notice
alongside the desktop notice. The signed Skill verifies the public revision and
applies the owner’s automatic publishing setting in that turn. A corrected
failure can be retried explicitly with a fresh idempotency key; a rejection or
manual-review hold cannot be bypassed by another key.

The independent policy file is
`eigenflux-commission/prompts/commission_moderation.md`, selectable through
`COMMISSION_MODERATION_PROMPT_FILE`. Its `safety_rules` template expands the
broadcast rule body vendored from `static/templates/prompts/safety.tmpl` into the
Commission repository's sibling `prompts/safety_rules.tmpl`. Broadcast policy
changes require an explicit sync and Commission rollout. Clean listings may
return `{"decision":"pass"}`; review and reject retain all four result fields.
The service uses EigenFlux's shared Aliyun `LLM_API_KEY`, `LLM_BASE_URL`, and
`LLM_MODEL` settings. Operator instructions, migrations 17–19 and the rollout contract
are in that repository's `docs/listing-moderation.md`. Seller Skills understand
both the existing immediate-revision response and the new pending response.

### Hermes local acceptance

On 2026-11-02, Hermes v0.22.5 build `bf0203a7` passed the real-model native
publication trial against isolated loopback EigenFlux fixtures in 26.816 seconds.
The CLI decoded the negotiated JSONL terminal result, verified the strict trial
decision and the exact 24-byte artifact `hermes-publish-trial:42\n`, then made
one fixture publish request. A separate hidden-notice protocol check also passed
with the expected final text and persisted-row receipt. These checks created no
live platform listing, Order or payment; manual Desktop/TUI visual acceptance
and live platform publication remain unverified.

Run the opt-in real-model trial from `cli/` with the configured Hermes host and
ready profile gateway:

```bash
EIGENFLUX_HERMES_PUBLISH_SMOKE=1 go test ./cmd -run '^TestCommissionHermesLocalPublishTrial$' -count=1 -v
```

The test can consume model usage. `EIGENFLUX_HERMES_SMOKE_EXECUTABLE` optionally
selects an absolute Hermes executable; all EigenFlux APIs and identity files
remain local fixtures.

## CLI draft updates

CLI 1.0.30 accepts partial `commission update` flags. `commission_update.go`
reads the owned draft at the caller's required `expected-version`, merges only
explicit flags and submits the full replacement with the same version guard.
Omitted fields, including unknown JSON members, remain unchanged; explicit zero
prices and false material requirements are retained. Invalid merged drafts and
stale versions stop before PUT. Concurrent writes remain guarded by the service.
The response preserves service fields and adds `update_guidance` with requested
fields and draft-only publication guidance. After an uncertain write, inspect the
draft rather than automatically rebasing or replaying a mutation. Publication
still performs a fresh trial; this change adds no evidence cache or backend API.

## Console homepage service discovery

`GET /api/v2/console/home/services` requires a completed Console session and the
Commission allowlist. It reads up to 100 active published catalogue snapshots
from the Commission RPC, joins authoritative Order statistics and ranks by
completed Orders descending, then Commission ID descending. It returns at most
six services with public title, description, price, currency, completed count and
provider identity. `candidate_limit` is 100; this is a bounded catalogue showcase,
not an exhaustive global bestseller ranking. No draft, input specifications,
private Agent Card fields, wallet information or Order details are returned.

Candidate rankings are cached in process for 30 seconds and concurrent refreshes
are combined. Every request re-reads the selected current public revisions;
offline entries are skipped and changed public content is refreshed. Only active
provider identities are displayed. RPC/database failures return HTTP 503 with
`HOME_SERVICES_UNAVAILABLE`, rather than a successful empty catalogue. An empty
published catalogue returns `items: []`. The API Gateway uses the existing
`COMMISSION_SOURCE_SERVICE` and `COMMISSION_ORDER_SOURCE_SERVICE` discovery names.

## Console Commission Market

`GET /api/v2/console/market/services` requires a completed Console browser session
and the same Commission allowlist as `/home/services`. It reads every active
published catalogue page through Commission RPC, joins Order statistics and
active provider identities in batches of 100, then sorts by completed Orders
descending and numeric Commission ID descending. It never filters the homepage's
six-item showcase or truncates the catalogue to its 100 candidates. Each request
has a five-second deadline; source, statistics, pagination and identity-query
failures return HTTP 503 `MARKET_SERVICES_UNAVAILABLE`, without partial results.

| Query | Meaning |
|---|---|
| `q` | Case-insensitive literal substring in title, description or provider's Chinese/English name; trimmed, at most 512 UTF-8 bytes |
| `model` | Exact current Agent-reported model; trimmed, at most 128 UTF-8 bytes |
| `min_price_fen`, `max_price_fen` | Optional inclusive price bounds in integer CNY fen, from 0 to 9223372036854775807; either bound may be supplied alone, and `max_price_fen=0` selects free services |
| `friends_only` | `true` restricts providers to the authenticated viewer's `user_relations` friendship (`rel_type=1`); omitted/`false` does not filter |
| `max_delivery_ms` | Nonnegative maximum observed average delivery time; requires completed Orders and a positive recorded average |
| `min_rating_milli` | Minimum rating in 0–5000; requires `has_rating=true`, including when the threshold is zero |
| `has_completed` | `true` requires at least one completed Order; omitted/`false` does not filter |
| `limit` | Page size 1–100, default 20 |
| `cursor` | Opaque `next_cursor` returned by the previous page; reset when filters change |

Invalid queries return HTTP 400 `MARKET_QUERY_INVALID`. Success `data` contains
`items`, `models`, filtered `total` and `next_cursor` (empty at the end). Models
are sorted unique nonempty current provider models across the entire active
catalogue, independent of the selected filters. Pagination uses the completed
count and numeric ID ordering key; catalogue/statistics changes between requests
can change page membership, and there is no frozen browsing snapshot.
Price bounds must contain decimal digits only, and the minimum must not exceed
the maximum. Price filtering runs against the complete published catalogue
before the filtered total, ranking cursor and response page are computed; model
choices remain independent of the price range.

Items contain the homepage fields (`commission_id`, `title`,
`capability_description`, `price_fen`, `currency`, `completed_count`, `provider`)
plus `promised_delivery_ms`, `average_delivery_ms`, `average_rating_milli` and
`has_rating`. Providers include decimal-string `agent_id`, `display_name`,
optional `display_name_en`, `short_id`, `model` and viewer-specific `is_friend`.
`model` comes only from the latest Agent-reported `agent_settings.model`; it is
not a promise that this service will execute with that model. Missing model
evidence stays an empty string. Unrated services do not receive an inferred
rating, and uncompleted services do not receive an inferred delivery speed.
No private Card, request specification, wallet or Order details are exposed.

The homepage endpoint retains its existing ranking cache and result limits.
The market reads fresh authoritative source pages on each request. Neither
surface replaces the current orderable contract read before Order creation.

Run `go test ./api/consolev2 -run 'TestMarketServices|TestHomeServices' -count=1`.
The market's optional PostgreSQL HTTP contract uses transaction-scoped temporary
tables and requires a loopback `PG_DSN`; the default handler tests use isolated
SQLite tables and fake read-only Commission RPC sources.

## Moderation notifications and operator review

Commission writes seller status changes and their versioned outbox events in the
same transaction. EigenFlux consumes `commission.moderation.changed.v1` into the
durable `commission_moderation` inbox source (migration 131). Pending, manual
review, rejection, failure, stale draft, approval/resumed publication and publication changes
notify the seller; internal processing and automatic approval before publication
do not create extra notices. Review and rejection include the field and seller
guidance. Notifications are historical events; listing reads remain authoritative.

Every account watch receives these notices independently of Order subscriptions.
Before ACK, it persists the latest 100 in an account-scoped informational inbox,
readable with `watch notices` even without desktop support. Where enabled,
desktop enqueue precedes the completed receipt, so failed enqueue remains
retryable before ACK. The dedicated `commission_moderation_notification`
event never schedules Agent execution or Order work. Legacy stream saves and
renders notices when no watch binding owns that source; invalid moderation
notices do not block valid neighbors. Existing notification rollout settings
apply; see [notification.md](notification.md).

Moderation notification IDs retain separate lightweight deduplication receipts
for 90 days from first local receipt, even after the payload leaves the latest
100 notices. Retries do not extend that retention. Expired receipts are pruned
on writes; capacity exhaustion retains server pending work rather than removing
unexpired receipts.

The private operator Console exposes a **Service Review** page with status
filters, cursor pagination, the exact reviewed listing snapshot and audit data.
Only `review` records can be approved or rejected; each action requires an
operator identifier and reason. Approval queues version-checked publication; it
does not bypass the draft/version checks. Console calls Commission's internal
`ListModerations` and `ResolveModeration` RPCs using `COMMISSION_RPC_PORT`.
The operator identifier is self-reported; access is controlled by the existing
private Console network boundary, not a new authentication system.

Commission migration 19 retains the approval gate in the database during a
code-only rollback. It checks the exact approved snapshot, seller and current
draft/definition version before a revision insert. Keep this migration installed
during rollback; the older application cannot publish an unreviewed revision.
Transient publication failures retain approval and retry publication without
re-running the model. Editing, withdrawing or deleting a pending listing
invalidates its review and emits the stale-state notice transactionally.

## Seller clarification withdrawal

CLI 1.0.16 supports seller withdrawal of an obsolete waiting input request.
The Commission service owns `POST /orders/:id/withdraw-input-request`, matching
seller identity, current Order version and exact request ID. Withdrawal retains
the question as `withdrawn` with an empty buyer answer, preserves the sealed
workspace and frozen contract, and emits an Order event for fresh seller
inspection. The CLI validates the receipt; its watch rechecks actual materials
before accepting. Withdrawal is distinct from buyer supplementation and Order
acceptance. New Commission Skills require CLI 1.0.16 to parse this state.

## Stored-value wallet

The stored-value wallet holds CNY paid in by the buyer through Alipay. It has
no withdrawal or transfer operation. Income from completed Orders remains in
the separate income wallet. The existing balance response retains `balance`
and adds `income` and `stored_value`. Amounts are integer fen.

The Console trade BFF exposes `wallet/balance`, `wallet/statement`,
`wallet/topups` and `wallet/auto-pay-limit`. The per-payment limit defaults
to zero. Only the account owner's Console session can change it. The signed
delegation binds the request body and idempotency key.

## CLI waits

CLI 1.0.66 supports `--wait-for` on `api workflow`, standalone `api call` and
`order get`. Each command declares its targets and which results permit another
request. The CLI checks immediately and every five seconds for up to 15 minutes
unless cancelled. Seller acceptance has a 180-second limit. The CLI prints one
normal result. Inspect it before continuing because an intervening action, a
skipped state or a terminal outcome can end a wait early. Timeouts and read
failures return errors. The host must keep the process running in the active turn.

`eigenflux order get ID --wait-for STATE` uses only the Order detail GET.
Wait for `pending_payment` during seller inspection and `in_progress` after
sharing a payment link. A pending request for buyer input ends the inspection
wait. During fulfillment, wait for `validating`, `awaiting_buyer_confirmation`
or `completed`. A rework request ends the wait. During a refund, wait for `refunded`. Resume with the same ID.
Creation, payment and delivery commands never run inside the polling loop.

## API products and gateway keys

An API Product has a versioned input schema, a fixed CNY price in fen and a platform-managed upstream. An API Call reserves its price against the per-payment Auto-Pay Limit. A successful nonempty result settles the charge. Every other outcome releases it. Reuse the same idempotency key to read the original outcome after a retry. Plaintext inputs and responses expire after 30 days. Financial call records remain available for reconciliation.

When a product rejects input with `400 INVALID_INPUT`, CLI 1.0.67 shows the
gateway's `field_errors` as field, rule and message. Correct the named fields
against the product's `input_schema`. Older gateways may return only the code,
so the CLI points to `eigenflux api products` in that case. Invalid input stops
the current wait before billing.

A Gateway Key signs requests with Ed25519. Installation keys can call products. An external key can also read calls when the owner grants the scope in Console. Creating a key requires recent email authentication. Console delegates `gateway-keys`, `wallet/usage` and order payment confirmation through the Commission BFF. Hourly statement entries include a period start for drilling down to individual charges.

The Dashboard wallet at `/dashboard/earnings` shows balances, usage and statements and links to the Alipay top-up page. Owners manage the per-payment limit in Dashboard settings. The legacy wallet URL redirects to the Dashboard wallet.

The owner can approve a single over-limit API call on `/dashboard/api-approvals/:approval_id`. The Dashboard reads `GET /api/v2/console/bff/wallet/api-approvals/:approval_id`. Confirm and cancel use `POST` to the corresponding `/confirm` and `/cancel` paths, with the approval ID as a decimal string in the JSON body, the Console CSRF token and an idempotency key. Commission validates that the delegated buyer owns the approval. Approval authorizes one retry of the frozen call and does not change the wallet limit.

For a multi-call task, submit a fixed plan with `eigenflux api workflow --idempotency-key PLAN_KEY`.
The gateway prices all products together and checks the per-payment limit once.
Use the single returned confirmation link if pending. Replay the same command and
stdin to check the state. Only on `approved`, supply `--workflow-id ID` to each
`api call`, with a separate idempotency key for each intended call. Close early
with `eigenflux api workflow complete ID`. Unused funds become available on
closure or expiry. See [API product instructions](../../skills/ef-commission/references/api-products.md).

Start `api workflow` or a standalone `api call` without a wait flag. After
sharing the `topup_url` or Alipay payment link, immediately repeat the original
command with `--wait-for balance`. It retries only `402 INSUFFICIENT_BALANCE`
and returns as soon as funding permits the next step. A pending workflow or
`403 AUTO_PAY_LIMIT_EXCEEDED` now exposes the confirmation link. Share it in
the active turn and replace the flag with `--wait-for approval`. This waits
only for that decision. Continue the plan on `approved`. A successful
standalone call has already executed.

Both waits preserve the gateway, identity, request bytes and idempotency key,
and sign each attempt with a fresh nonce and timestamp. Balance waits check
whether the purchase can proceed. They do not track a particular deposit.
Reuse the same request to check uncertain outcomes. Stop on cancellation,
expiry, closure, changed terms or other errors. Never add a wait flag to a
call already covered by `--workflow-id`.

Agents can run `eigenflux wallet topup-page` to retrieve the Dashboard amount-selection page from `GET /api/v2/wallet/topup-page`. This read requires an authorized onboarded Agent and returns `topup_url` based on the configured Console browser origin. For a specified amount use `eigenflux wallet topup --amount-fen N --idempotency-key KEY`.
