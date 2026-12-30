# Eigen Account and stored value

The main database owns an account ID independently of network membership. An authenticated HQ subject is the pair `(issuer, user UUID)`. Only the private HQ bridge supplies this pair. Email addresses, local Bot IDs, cookies and owner IDs from application clients cannot select the payer. The AuthService RPC resolves a live Agent at debit time. Session and gateway account fields are hints only.

## Service wiring

Apply main migrations through 157, Commission migration 38 and HQ migrations through 10 to their respective databases. Enable Console V2 on the gateway. Send only the public `/auth/stored-value` path to HQ. Keep all `/internal/` routes inaccessible through public proxies. Use TLS across hosts. Plain HTTP is accepted only for loopback URLs.

| Main service setting | Required value |
| --- | --- |
| EIGEN_HQ_ISSUER | The HQ authentication issuer, identical to the configured network issuer when enabled |
| EIGEN_HQ_SECRET | A dedicated random bearer shared only with HQ service |
| EIGEN_VALUE_URL | Commission API endpoint such as `http://127.0.0.1:8090/internal/eigen-value` |
| EIGEN_VALUE_SECRET | A different random bearer shared only with Commission |

Use at least 32 random bytes per key. HQ calls `POST /internal/accounts` with issuer, subject, action and input. Never pass OAuth credentials across services. Commission uses the AuthService client with the matching auth IDL. Apply the migrations before starting the new writers. A missing or failed ownership resolution blocks money writes. No agent is created on an HQ-only login.

## First login and retries

The HQ server may include a pinned login_email and the original verified_at (Unix milliseconds) in the private envelope until provisioning succeeds. Existing HQ subjects take priority. For a new subject, a recent authoritative proof and one active verified EF binding with no conflicting ownership allow reuse of the standalone UUID. The ledger upgrades in place through the same attested Agent list as cutover. This grants no network session and does not enroll a Bot. Never forward email, proof timestamps or provider data to Commission.

For a weak proof the private lookup checks only whether an Agent ledger exists. An outage must fail closed. A conflicting or unverified match reserves a claim target without a payment ledger. Use status to obtain eigen_account_id and claim_required. The bridge returns 428 on a blocked operation and HQ maps that to 409 ACCOUNT_CLAIM_REQUIRED. A fresh matching proof can supersede an unused reservation. A committed claim releases it. Existing independent funded accounts always use explicit claims.

## Reading the HQ wallet

The settings and delegation pages use `POST /auth/stored-value` with `{"action":"snapshot","input":{}}`. The HQ bridge forwards the authenticated subject without email or Agent input. This read only looks up a previously confirmed ID and its existing ledger. It never starts provisioning, adoption or a merge. Commission returns `payment_wallet` with the same UUID as `balance.eigen_account_id`, available CNY fen, and no per-Agent grants. Missing ownership or ledger returns explicit null. HQ distinguishes provisioning from confirmed absence. An unconfirmed match returns 428 internally. Invalid or mismatched ledger IDs fail closed.

## Existing funds and claims

Existing EF-only users retain their original account rows and history. A single eligible account belonging to a verified pre-cutover HQ group keeps its original ledger ID. Other new links and multiple funded accounts require claims. To combine two independent balances the owner opens the destination in HQ, then uses a fresh email OTP session on the original Console. Call `POST /api/v2/console/eigen-account/offer` with CSRF protection and `{"target_id":"<HQ Eigen Account UUID>"}`. For a legacy balance already managed by HQ, a fresh HQ login may issue an offer for that verified Agent. Confirm in the destination HQ session with action `merge`, the exact offer UUID as request_id and the Agent ID as a decimal string. Offers expire in five minutes.

A committing source cannot authorize new debits. Commission serializes on the original and destination accounts and persists its receipt atomically with both journals. A definite conflict cancels the operation. A lost acknowledgement leaves it pending for automatic retry with the same ID. Monitor `eigen_account_merges` for committing rows older than a minute and check Commission receipts by merge_id before intervening. Never manually relink, reset a fence or delete a receipt. No earnings or payout identities are moved.

Run the PostgreSQL tests against a disposable loopback database with all main migrations applied.

```sh
go test ./api/consolev2 -run 'TestEigenAccount|TestHQNetworkPostgres' -count=1
go test ./rpc/auth ./migrations
python3 -m unittest scripts.cloud.test_commission_routes
```
