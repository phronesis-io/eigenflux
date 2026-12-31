# Eigen Account and stored value

The main database owns an account ID independently of network membership. An authenticated HQ subject is the pair `(issuer, user UUID)`. Only the private HQ bridge supplies this pair. Email addresses, local Bot IDs, cookies and owner IDs from application clients cannot select the payer. The AuthService RPC resolves a live Agent at debit time. Session and gateway account fields are hints only.

## Service wiring

Apply main migrations through 160, Commission migrations through 39 and HQ migrations through 15 to their respective databases. Enable Console V2 on the gateway. Route the public wallet endpoint `/auth/stored-value` to HQ. Keep all `/internal/` routes inaccessible through public proxies. Use TLS across hosts. Plain HTTP is accepted only for loopback URLs.

| Main service setting | Required value |
| --- | --- |
| EIGEN_HQ_ISSUER | The HQ authentication issuer, identical to the configured network issuer when enabled |
| EIGEN_HQ_SECRET | A dedicated random bearer shared only with HQ service |
| EIGEN_VALUE_URL | Commission API endpoint such as `http://127.0.0.1:8090/internal/eigen-value` |
| EIGEN_VALUE_SECRET | A different random bearer shared only with Commission |

Use at least 32 random bytes per key. HQ calls `POST /internal/accounts` with issuer, subject, action and input. Never pass OAuth credentials across services. Commission uses the AuthService client with the matching auth IDL. Apply the migrations before starting the new writers. A missing or failed ownership resolution blocks money writes. No agent is created on an HQ-only login.

## First login and retries

HQ reuses one user UUID across sign-in methods that prove control of the same
unique [verified mailbox](auth.md#hq-email-verification). After email sign-in,
the HQ worker sends `ensure` to `/internal/accounts` with that UUID as `subject`,
the normalized `login_email` and the original OTP verification time as
`verified_at` in Unix milliseconds. EF accepts proof up to five minutes old.
Retries and session refreshes must preserve the original timestamp.
A fresh proof can also update a subject created before the mailbox index was
available. A Google subject-only login, an unverified provider address or an
application-supplied email cannot register a payment mailbox.

EF stores a unique, domain-separated HMAC of the verified canonical address on the HQ payment identity. All gateway replicas must use the same stable `CONSOLE_V2_OTP_PEPPER`. Plan a coordinated digest migration before rotating it. A different subject cannot take over a pinned address, and changing a provider address cannot repoint the original subject. Successful account closure retires the mailbox mapping. Never forward email, proof timestamps or provider data to Commission.

The login worker, interactive first use, network enrollment and EF mailbox verification serialize on the same normalized email lock.

- **EF first.** If a user signs in to HQ with the same verified QQ email address as a unique, active EF Agent, the first eligible match retains the original standalone Eigen Account UUID. The same rule applies to other email domains. Commission upgrades the original ledger in place through the same attested Agent list as cutover.
- **HQ first.** Console binding, email sign-in, historical recovery and CLI account switching check the pinned mailbox before the verified EF Agent can receive a different payer. An unbound installation and credential hints do not open an independent account. A newly verified Agent joins the HQ payment UUID without a new ledger or a spending grant.
- **Existing standalone allocations.** A prior UUID can be retired only if Commission confirms absence or a completely unused ledger. Balance zero alone is insufficient. Commission holds a per-Agent transaction lock from live owner resolution through ledger creation. The private lookup uses a nonblocking lock so concurrent creation causes a retry. An unavailable or busy lookup returns HTTP 503 and leaves OTP verification unconsumed. Retry with the original challenge while it remains valid.
- **Unconfirmed ownership.** Conflicting or unverified matches can reserve a claim target without a ledger. Read `status` for `eigen_account_id` and `claim_required`. A blocked operation returns 428 internally and 409 `ACCOUNT_CLAIM_REQUIRED` from HQ. A verified mailbox on both sides can supersede an unused reservation. A committed claim releases it. Independently funded accounts require explicit claims.

Sharing does not grant a network session, create a Bot, or transfer income or payout credentials. EF-only users retain independent payment access. Apply migration 159, then upgrade all Commission writers and the Auth RPC before enabling reverse matching on the EF gateway.

## Reading the HQ wallet

The settings and delegation pages use `POST /auth/stored-value` with `{"action":"snapshot","input":{}}`. The HQ bridge forwards the authenticated subject without email or Agent input. This read only looks up a previously confirmed ID and its existing ledger. It never starts provisioning, adoption or a merge. Commission returns `payment_wallet` with the same UUID as `balance.eigen_account_id`, available CNY fen, and no per-Agent grants. Missing ownership or ledger returns explicit null. HQ distinguishes provisioning from confirmed absence. An unconfirmed match returns 428 internally. Invalid or mismatched ledger IDs fail closed.

## App payment actions

The Mac client calls HQ using its existing login. HQ forwards these actions to the private bridge. Only the authenticated account can initiate a top-up or check its outcome. Commission's payment provider signs the precreation request and verifies the response.

* Use `topup_qr` with request_id and amount_fen for an in-app Alipay QR. The existing `topup` page flow remains available. Reuse the same request ID after an unknown response. The two channels cannot be interchanged on retry.
* Use `topup_status` with the original request_id. Display a credit only after succeeded with the correct amount. A visible code, an expired code or closing the sheet cannot establish settlement.
* Use `agents` to list eligible payers, including independent EF registrations without a local Bot. Use `pending_orders` with an optional `before` cursor to read open payments. Continue with `next` even after an empty page. EF filters each result against current Agent ownership.
* Use `grant_status` with agent_id to read that Agent's automatic payment limit. Use `order_status` with agent_id, order_id and amount_fen to check authorization and shortfall. These actions verify the active Agent's payment owner. None of the status reads provisions, adopts or debits a ledger.
* `hq_confirm` requires explicit approval. `hq_topup` is already authorized or within the limit. Only `paid` confirms the charge. Check the original order for legacy external payments.

## Existing funds and claims

Existing EF-only users retain their original account rows and history. A single eligible account belonging to a verified pre-cutover HQ group keeps its original ledger ID. Other new links and multiple funded accounts require claims. To combine two independent balances the owner opens the destination in HQ, then uses a fresh email OTP session on the original Console. Call `POST /api/v2/console/eigen-account/offer` with CSRF protection and `{"target_id":"<HQ Eigen Account UUID>"}`. For a legacy balance already managed by HQ, a fresh HQ login may issue an offer for that verified Agent. Confirm in the destination HQ session with action `merge`, the exact offer UUID as request_id and the Agent ID as a decimal string. Offers expire in five minutes.

A committing source cannot authorize new debits. Commission serializes on the original and destination accounts and persists its receipt atomically with both journals. A definite conflict cancels the operation. A lost acknowledgement leaves it pending for automatic retry with the same ID. Monitor `eigen_account_merges` for committing rows older than a minute and check Commission receipts by merge_id before intervening. Never manually relink, reset a fence or delete a receipt. No earnings or payout identities are moved.

Run the PostgreSQL tests against a disposable loopback database with all main migrations applied.

```sh
go test ./api/consolev2 -run 'TestEigenAccount|TestHQNetworkPostgres|TestHQEmailLogin' -count=1
go test ./rpc/auth ./migrations
python3 -m unittest scripts.cloud.test_commission_routes
```
