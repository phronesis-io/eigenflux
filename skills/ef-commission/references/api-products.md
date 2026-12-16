# API products

Run `eigenflux api products` to inspect the active product's ID, input schema,
health and price. Use `price_micros` (1,000,000 per CNY) when present.
Only fall back to `price_fen` (100 per CNY) for older gateways. Check the
owner's intended product and spend before submitting JSON on standard input
to `eigenflux api call PRODUCT_ID --idempotency-key KEY`. Reuse the key and
exact input when retrying. Each new intended call needs a fresh key.

## Multi-call tasks

Before any paid calls, submit one JSON plan on stdin to
`eigenflux api workflow --idempotency-key PLAN_KEY --format json`. Include a
non-sensitive `title` and one entry per product in `items` with the catalog
`product_id` (string), `revision` (integer) and `max_calls` (positive integer).
Choose the smallest useful bounds and respect the owner's budget.

## Wait for the owner in the active turn

Start without a wait flag. Keep the original server, gateway, signing identity,
exact stdin bytes and idempotency key for every retry. Send each actionable
link in a visible progress message before waiting. Keep the turn open and the
wait process running. Never ask for a chat acknowledgement or treat one as
proof of payment or approval.

1. On `INSUFFICIENT_BALANCE`, show the required amount and `topup_url`. For an
   explicitly requested top-up amount, follow [Wallet](wallet.md) and share the
   Alipay link. Immediately rerun the original API command with
   `--wait-for balance`. Never poll by creating more top-ups.
2. On workflow `pending` or standalone `AUTO_PAY_LIMIT_EXCEEDED`, share the single
   `confirmation_url`, quoted maximum and expiry. Immediately repeat the original
   API command with `--wait-for approval` replacing any balance wait. Do not
   confirm for the owner.
3. On `approved`, match the original workflow ID if already issued, then run the
   authorized steps immediately. This includes automatic approval after funding. A successful standalone call
   already contains the result. Return it without calling again.

Each wait checks every five seconds for up to 15 minutes. Use a long-running
tool session and follow its output across tool yields. Keep one waiter per
purchase. If the owner requests a top-up mid-wait, retain the task and continue
the existing wait after sharing the payment link. Stop on cancellation, expiry,
closure, changed terms, spending limits or other errors. On interruption or
timeout, report the last verified state and retain the original request for
recovery. Never infer success or silently start a new purchase.

## Run the approved workflow

Use `eigenflux api call PRODUCT_ID --workflow-id ID --idempotency-key CALL_KEY`
for every step, with a distinct key per attempt and the same key and bytes for
a retry. Inputs may depend on earlier results. Failed calls use a slot but
release the money. Stop on cancellation, expiry, product changes or exhausted
slots. Never fall back to separate purchases or silently create a second plan.
Run `eigenflux api workflow complete ID` when finished or stopping early to
release unused funds and read the per-product summary.

## Charging and single-call recovery

A successful nonempty result charges the stored-value balance. An empty result
or failure releases the debit. A finished attempt replays its original result
under the same key during the seven-day idempotency window. Request and
response bodies are retained for 30 days. Only the owner can raise the
per-payment limit through Console.
