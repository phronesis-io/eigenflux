# API products

Run `eigenflux api products` to inspect the active product's ID, input schema,
health and price. Use `price_micros` (1,000,000 per CNY) when present.
Only fall back to `price_fen` (100 per CNY) for older gateways. Check the
owner's intended product and spend before submitting JSON on standard input
to `eigenflux api call PRODUCT_ID --idempotency-key KEY`. Reuse the key and
exact input when retrying. Each new intended call needs a fresh key.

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
