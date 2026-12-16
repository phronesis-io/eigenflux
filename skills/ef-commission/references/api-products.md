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

If the state is `pending`, share its one `confirmation_url` and maximum cost, then repeat
the identical plan and key to read the decision. Only proceed on `approved`.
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

For `AUTO_PAY_LIMIT_EXCEEDED` with a `confirmation_url`, send the owner the
single-call confirmation page and the quoted price. Wait for approval. For
`INSUFFICIENT_BALANCE`, send the `topup_url` and wait for the credit. Resume
either purchase with the original product ID, exact stdin bytes and idempotency
key. The CLI creates a fresh signature. Close expired or cancelled attempts;
obtain the owner's instruction before starting another purchase.
