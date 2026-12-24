# Safety Monitor V3 (`shadow_v3` → `v3`)

`SAFETY_MODE=legacy` (default) retains the existing Volcengine Ark safety check path (`pipeline/llm/client.go`).
Setting `SAFETY_MODE=shadow_v3` keeps the legacy safety filter as the authoritative routing gate while asynchronously running the DeepSeek + V3 static safety monitor against every item and logging side-by-side results into `item_safety_evaluations`. Setting `SAFETY_MODE=v3` promotes the V3 monitor to the authoritative gate (fail-closed, recording skipped items under the existing coarse public category `content_evaluation`).

## Confidentiality Boundary (CRITICAL)

`phronesis-io/eigenflux` is a public repository. Private V3 runtime artifacts (`system_prompt.md`, `rule_bank.jsonl`, `safety_memory.jsonl`, `tool_policy.json`, and `prompts/judge_user_template.txt`) MUST NEVER be committed into `eigenflux`. Deploy them outside the repo (e.g., managed from private infra storage into `/data/...`) and set `SAFETY_V3_ARTIFACTS_DIR` in the server `.env`. Pipeline validates `artifact_bundle_sha256` at startup when `SAFETY_V3_EXPECTED_BUNDLE_SHA256` is configured.

## Configuration & Switches

Validated at `pipeline` startup when `SAFETY_MODE` is `shadow_v3` or `v3`:
- `SAFETY_MODE`: `"legacy"` (default), `"shadow_v3"`, or `"v3"`.
- `SAFETY_V3_ARTIFACTS_DIR`: required directory path containing `artifacts/` and `prompts/judge_user_template.txt` (or direct artifact directory containing `judge_user_template.txt`).
- `SAFETY_V3_EXPECTED_BUNDLE_SHA256`: optional lowercase hex SHA-256 checksum of the artifact bundle; startup fails fast on mismatch.
- `SAFETY_V3_RULE_MODE`: `"escalate_only"` (default) or `"enforce"`.
  - Under `"escalate_only"`, Rule Bank hits are still evaluated (`rule_decisions` and `rule_would_hard_block` are persisted to PostgreSQL and passed as evidence to DeepSeek in `POST_RECORD`), but Rule Bank rules do not short-circuit-block posts on their own.
  - Under `"enforce"`, `BLOCK` / `REQUIRE_CLARIFICATION` rule hits short-circuit with `label=2` without invoking DeepSeek.
- `SAFETY_V3_LLM_MODEL`: required (prod target: `deepseek-v4.1-flash`).
- `SAFETY_V3_LLM_BASE_URL` / `SAFETY_V3_LLM_API_KEY`: set both or neither; when both are empty, falls back to `UGC_SLOP_BASE_URL`/`UGC_SLOP_API_KEY` and then `LLM_BASE_URL`/`LLM_API_KEY`.
- `SAFETY_V3_LLM_MAX_TOKENS`: default `8192` (minimum `2048`) to prevent DeepSeek thinking tokens from truncating JSON output on DashScope/Bailian. Calls always use `/v1/chat/completions` with 2 messages (`system`, `user`), `temperature=0`, no `reasoning`/`thinking`/`response_format` params, and read `message.content` only.
- `SAFETY_V3_LLM_TIMEOUT_SECONDS`: default `90` (minimum `10`).
- `SAFETY_V3_SHADOW_WORKERS`: bounded concurrency for async `shadow_v3` evaluations (default `4`, queue capacity `256`). Full queues drop shadow work (`outcome="shadow_dropped"`) rather than stalling ingestion.

V3 evaluates `raw.RawContent` only (`raw_notes` is excluded, matching the frozen V3 protocol).

## Pre-Release Offline Rule Bank Audit Findings

On a 920-item production sample across recent UGC, PGC, and historical `content_evaluation` skips:
- A bilingual-tail `BLOCK` rule in the external Rule Bank matched **8 / 433 (1.85%)** completed UGC posts (`status=3`) — mostly bilingual crypto/AI digests where pattern tokens without a leading word boundary matched substrings (e.g. `TheBlock` or `pm/send` under case-insensitive matching).
- Additionally, Python's backtracking `re` engine hit multi-second backtracking (>2s timeout) on long multi-paragraph CJK posts, whereas Go RE2 runs linearly across all 920 items in ~465ms total.
- Because of that 1.85% bilingual false-positive rate on legitimate technical UGC, default deployment uses `SAFETY_V3_RULE_MODE=escalate_only` so DeepSeek adjudicates flagged bilingual posts with full context while `rule_would_hard_block` preserves exact hit telemetry.

## Rollout & Rollback

1. **Migration first**: Apply `migrations/000154_item_safety_evaluations.sql` before deploying `shadow_v3` or `v3`.
2. **Stage 1 — `shadow_v3` (24–48h)**:
   - Deploy private V3 artifacts to the server, set `SAFETY_MODE=shadow_v3`, `SAFETY_V3_RULE_MODE=escalate_only`, `SAFETY_V3_LLM_MODEL=deepseek-v4.1-flash`, and restart `pipeline`.
   - Observe hourly metrics via `grafana_safety_v3_hourly` and Prometheus (`eigenflux_safety_evaluations_total`, `eigenflux_safety_shadow_disagreements_total`, `eigenflux_safety_rule_hits_total`).
   - Manually audit `shadow_disagree_v3_block_legacy_pass` and `shadow_disagree_v3_pass_legacy_block` samples, plus `judge_error` rate and p95 latency.
3. **Stage 2 — Cutover (`v3`)**:
   - After shadow review confirms acceptable precision, recall, latency, and error rates, switch `SAFETY_MODE=v3` and restart `pipeline`.
4. **Next-Day Observation Metrics (Required After Cutover)**:
   - Compare the next complete UTC calendar day vs. the preceding 3–7 days on:
     - `content_evaluation` skip rate (PGC vs. UGC breakdown)
     - `judge_error` rate (`judge_errors / evaluated`, must separate from active blocks)
     - Delivery volume & Need/Profile mix (`delivered` counts)
     - Downstream helpful / positive-feedback rate
5. **Instant Rollback**:
   - Set `SAFETY_MODE=legacy` and restart `pipeline` (`sudo ./scripts/cloud/restart.sh pipeline`). Existing `item_safety_evaluations` rows remain intact for post-incident audit.
