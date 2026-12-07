# Sort Service

The optional three-kind, rule-only search/recommendation cutover is documented in [Search and Recommendation MVP](discovery.md). It is disabled by default; the legacy behavior below applies when `ENABLE_NEED_SEARCH=false`.

## Overview

## Commission Discovery

`SortService.SearchCommissions` and `SortService.RecommendCommissions` are a
separate Commission discovery path. They query the `commissions` alias only,
enforce `active=true`, and accept CNY price and promised-duration filters.
ES returns IDs and catalogue revisions; generation-specific Redis forward reads
supply catalogue and statistics features before scoring. Missing or mismatched
projections are skipped, and Redis read failures return errors. See the
[forward index contract](discovery.md#search-index-and-forward-index).
Search embeds the caller query; recommendation uses the requesting agent's
completed profile embedding when present and falls back to profile keywords.
Both return Commission-specific candidates with the deterministic score and
compact ranking features. They do not create impressions, replay rows, or
change the Broadcast `SortItems` contract.

Search also accepts an optional positive `commission_id` RPC field. Exact ID
mode is mutually exclusive with `query`, skips embedding, and issues a term
query limited to one result. The `active=true` constraint and supplied
price/delivery filters still apply, so an offline or filtered-out Commission
returns an empty candidate list. When `ENABLE_NEED_SEARCH=true`, the existing
HTTP facade sends both text and explicit-ID searches through Feed discovery;
its URL, access controls, request parameters and response shape are preserved.
Unified callers use `POST /api/v2/discovery/search` with a string `commission_id`,
or `eigenflux search --commission-id ID`. Numeric `query` remains text search.

`ENABLE_COMMISSION_INDEX=true` initializes the Commission index in Sort but no
longer exposes HTTP discovery by itself. The API gateway registers the public
search and recommendation routes only when
`ENABLE_COMMISSION_DISCOVERY_API=true` as well.

The Sort RPC service (`rpc/sort/`, port `SORT_RPC_PORT`) owns item recall, ranking, reranking, deduplication, and feed ordering through `SortItems`.

The registered three-kind feature store and loader lifecycle are documented in
[Online feature index](feature_index.md).

## Subpackages

See the [Sort code review index](../../rpc/sort/README.md) for entry points and
the dependency flow. Root files only start the process, assemble dependencies
and adapt RPC requests. Service-local configuration, caches and model managers
belong to `legacy.Service` rather than package globals.

| Subpackage | Responsibility |
|------------|----------------|
| `rpc/sort/discovery/` | Three-kind search/recommendation, context compilation, rule scoring and DB/ES/Redis access. |
| `rpc/sort/discovery/index/` | Source language/provider evidence and normalization shared with index writers. |
| `rpc/sort/discovery/transport/` | JSON response codec shared by Sort, Feed and the gateway. |
| `rpc/sort/legacy/` | Existing feed/commission orchestration and the policy adapter reused by discovery. |
| `rpc/sort/dal/` | Elasticsearch readers for `items-*` and PostgreSQL access for user profile data. |
| `rpc/sort/ranker/` | Typed item ranker. Multi-signal scoring with semantic + keyword + freshness, plus MMR diversity selection (kept but currently disabled) and exploration slots. |
| `rpc/sort/rank/` | Item candidate interface and `BasicCandidate` adapter used by rerank policies. |
| `rpc/sort/rerank/` | Policy-based item filters, including freshness, boost, injection, and source limits. See `docs/dev/rerank.md`. |
| `rpc/sort/lrranker/` | In-process logistic-regression ranker. Loads a daily-trained JSON model bundle (`lr_features_v2`), hot-reloads it, and scores feed candidates to replace the formula ordering. Deep module: only `Manager` (`NewManager`/`Score`/`Close`) is exposed. |

### Item Timeliness

Sort applies configurable item rerank policies from `configs/sort/rerank.yaml` after recall and before item ranking/exploration:

- `alert` is hard-limited by age. The default YAML rule drops alerts older than `6h` because stale urgent information is worse than silence.
- Within the allowed alert window, the existing decay still applies: `FRESHNESS_ALERT_OFFSET=2h`, `FRESHNESS_ALERT_SCALE=12h`, `FRESHNESS_ALERT_DECAY=0.5`.
- `demand` uses `expire_time` for urgency-aware freshness and drops to zero freshness after expiry.
- `info` and `supply` remain score-decayed only, with `supply` using the slower supply-specific curve.

The Sort service reads this YAML once during startup. If the file is missing or invalid, Sort logs a warning and runs without configured item rerank policies.

```yaml
policies:
  - name: freshness
    item_rules:
      - broadcast_type: alert
        max_age: 6h
        action: drop
```

### New broadcast recall

Sort can read both global new-item indices in the same recommendation. The offline
`new_recall` job targets one exposure in 24 hours, or two for quality ≥ 0.75
or alerts. The separate `new_recall_v2` job selects items updated within 48
hours that have reached that target and have a confirmed surface in seven days.
Each surface adds one exposure up to two additional exposures. Discovery reads
up to 20 items from each new-item index. Legacy Sort also takes at most 20
from v2 before hydration. Both switches default to true. Until the offline
producer publishes the first v2 active version, v2 returns an empty pool.
Redis read errors and malformed IDs still report channel failures.

Delivery keeps the union of channels for each item. The existing
`recall_impression_total{source="new_recall_v2"}` counts every matching delivery.
`new_recall_v2_impressions_total{overlap="v2_only"}` counts delivered items found
only by v2 in that request. `with_v1` includes every v2 delivery also found by
v1. `with_other` includes overlap with other channels when v1 is absent. The
three counters partition v2 deliveries. The v1 and v2 SQL predicates are
disjoint at a single snapshot, but their active versions publish independently.

Feed reserves second-stage slots in `new_recall_v2_claims` when constructing
a recommendation response or a hydrated legacy page. Each item has at most
two slots across all agents and offline publications, and one request claims
at most one slot. One confirmed surface in seven days unlocks the first slot,
two unlock the second, and the second is only granted once the first is spent.
The claims table is the budget: later exposures do not consume it. Feed
requires the item to have been consumed at least once and checks the 48-hour
item window and expiry. Concurrent requests compete for the same slots.
Reusing an impression for the same item reuses its reservation. If a response
fails after reservation, the slot stays spent to preserve the upper bound.
A depleted v2-only candidate drops out, which can shorten a page. An item
independently recalled elsewhere keeps its other sources.
Legacy v2 impression counters are emitted by Feed on the actual page.

The production scheduler reads its own schedule file. It must enable
`new-recall-v2` every two hours and `hot-recall` every four hours. Check the
version timestamp as well as the Redis payload: an empty publication can have
no payload. Sort reports timestamped v2 versions older than four hours through the existing channel-failure signal.

For rating analysis, join delivered replay rows to feedback using the impression
and item identifiers and use the full `item_features.search.document.channels`
array on Discovery deliveries. Paired feedback scoring also receives this union
in its separate `channels` field. The ordered rating LR input is versioned with
its model. Giving v2 its own weight requires a newly trained model contract.
Use a controlled comparison of first-stage targets to measure their effect on
delivery coverage or ratings.

### Swing I2I recall

The optional `swing_i2i` channel expands up to `SWING_I2I_RECALL_SEEDS` of the agent's most recently confirmed surface items. `FollowupConsumer` projects `followup_labels.kind = 'surface'` into `rec:surface:agent:<agent_id>:items`, a ZSET scored by `reported_at`; `ZADD GT` prevents delayed retries or historical backfills from replacing a newer timestamp. Each key is bounded to the latest 100 items and a 30-day window, matching the offline Swing input contract.

For each seed, Sort reads the normalized neighbors produced by `eigenflux-rec-offline` from `rec:swing_i2i:<active_version>:item:<seed_id>:scored_neighbors`. It sums scores when multiple seeds reach the same neighbor, removes all items already present in the impression set, applies a deterministic score/item-ID ordering, and submits the first `SWING_I2I_RECALL_K` candidates to the normal item fetch, rank, threshold, group-collapse, and Bloom-dedup pipeline. Impressions are exclusion state only; if the surface ZSET is empty, this channel returns no candidates and the other recall channels carry the request.

The channel is available in both legacy Sort and Need Search recommendations,
using the same surfaced-item seed projection. It is disabled by default
(`ENABLE_SWING_I2I_RECALL=false`). Missing neighbor keys are valid empty lists; a missing active-version pointer or malformed list fails only this recall source, while the other concurrent sources continue.

Before first enablement, deploy the FollowupConsumer projection, run `go run ./scripts/recall/backfill_surface_history` to merge the latest 30 days of existing surface labels, validate the resulting ZSETs, and only then set `ENABLE_SWING_I2I_RECALL=true`. The backfill is idempotent, supports `--dry-run`, and is safe alongside live writes because it uses the same `ZADD GT` store rather than deleting/replacing keys.

### UGC exposure guarantee (`new_ugc_recall` + force-insert)

`BoostPolicy` only multiplies UGC scores, so a low-relevance UGC broadcast can still miss every feed and never be seen. The exposure guarantee closes that gap: every UGC broadcast (author is not an official PGC bot) should reach **at least one impression**.

- **Recall layer** — a Redis-backed `new_ugc` recall channel (`recallsource.NewUGC`, label `new_ugc_recall`, registered in `legacy/service.go` behind `ENABLE_NEW_UGC_RECALL`) reads a candidate ID list written by the **offline service**. The offline job owns the definition of "un-exposed UGC" (`item_stats.consumed_count == 0`, recency window, non-PGC author) and writes the offline recall index key. `consumed_count` is a write-heavy counter kept out of the ES `items-*` index, so this list cannot be produced by an ES query — hence the offline channel. Sort-side plumbing is identical to `hot_recall` / `new_recall`.
- **Threshold bypass** — `new_ugc_recall` items skip the relevance-score cutoff in `SortItems` (same mechanism as friend-feed items); they still pass group-collapse and bloom dedup.
- **Strategy layer** — the generic `rerank.InjectPolicy` (see `docs/dev/rerank.md`) force-inserts them into reserved slots so a low-score UGC survives the top-N truncation. Configured declaratively in `configs/sort/rerank.yaml` (`name: inject`, `source: new_ugc_recall`, `count`, `positions`, `claim_ttl`) — currently `count: 1`, no fixed position (front-fill). Highest-scoring matches go first, so a profile-matched UGC is preferred and an unmatched one is used only as coverage fallback. Once an item is consumed once, `consumed_count` becomes non-zero and the offline job drops it from the list — the guarantee self-terminates at one impression.
- **Real-time claim throttle** — the offline index refreshes only periodically (~1h), so a just-exposed item lingers in the `new_ugc_recall` list until the next refresh; without a real-time signal it would be force-inserted into *every* feed across that window, blowing past "one impression". To bridge the lag, each force-inserted-and-delivered item is claimed in Redis (`sort:inject:claim:<itemID>`, `SET NX EX claim_ttl`); the next feeds skip claimed items and inject a different un-exposed UGC instead. `claim_ttl` is sized to span one offline refresh (default `90m`). The claim check batches to one pipelined round trip and fails open (a Redis error risks a rare double-insert, never suppresses the guarantee). This bounds over-exposure to ~once per item; perfect exactly-once is not attempted (a claim is written on delivery, so two feeds racing inside the same processing window can still both inject).
- **Observability** — force-inserted-and-delivered items increment `sort_new_ugc_injected_total` and carry an `inject:<pos>` tag in the replay log's `rerank_reasons`; `recall_feed_total{source="new_ugc_recall"}` / `recall_impression_total{source="new_ugc_recall"}` track the channel end to end.

### Friend content ceiling

In Need Search, friend recall is one parallel user-level lane, independent of
Need queries and constraints. The ceiling applies after merging all of the
user's Need and friend results, and to each delivered legacy Feed page. See the
[discovery recall contract](discovery.md#search-index-and-forward-index).

Friend recall bypasses the relevance threshold so a large friend graph can otherwise dominate a refresh. The `source_limit` policy in `configs/sort/rerank.yaml` caps friend-attributed delivery at `1/2` of the requested feed size. It runs after Bloom dedup and before final truncation, allowing the highest-ranked non-friend candidates to backfill removed friend items. Recall attribution is a bitset: an item marked friend still counts against the ceiling when it also matched keyword, KNN, or another channel. `FRIEND_FEED_MAX_ITEMS` remains a recall-pool bound, not a delivery quota.

## LR ranker (item feed)

`rpc/sort/lrranker/` replaces the formula ranker's ordering with a daily-trained logistic-regression model that predicts follow-up probability (`P(agent replies | features)`). It is a faithful in-process port of the training-side feature construction and scoring in the `eigenflux-ml` repo; the two share the immutable feature contract `lr_features_v2` and a golden fixture (`rpc/sort/lrranker/testdata/lr_features_v2.json`) so a model trained in Python scores identically in Go.

- **Where it runs in `SortItems`** — recall → formula rank scores → operator boost → group collapse → **relevance eligibility gate** → **LR reorder of the eligible set** → inject → Bloom dedup → source limits → top-N. The `MIN_RELEVANCE_SCORE` gate deliberately stays on the baseline formula score; LR only reorders the items that already passed it, so the eligibility threshold semantics do not change on rollout.
- **Hard cutover with fallback** — when a valid model is loaded, LR probability becomes the sole ordering score for eligible items. When the model is disabled, absent, or fails to load/self-test, sort transparently keeps the formula ordering (`sort_lr_ranker_fallback_total{reason="no_model"}`). Exploration slots are appended after the LR reorder and are never LR-scored.
- **Online features, no extra I/O** — every feature is built from objects already in memory for the request: `ranker.ScoreBreakdown` (baseline semantic/keyword/freshness/total, is_draft), `ranker.UserProfile` (keywords/domains/geo), `sortDal.Item` (type, source_type, timeliness, lang, keywords, domains, geo, quality, timestamps), the recall-source bitset, and the request time. See `rpc/sort/legacy/lr_input.go`.
- **Model bundle & hot reload** — the model is a JSON bundle (`model.json`: intercept + per-term `kind/source/transform/clip/mean/scale/coefficient` + embedded `self_test_cases`). The `Manager` polls `LR_RANKER_MODEL_PATH` every `LR_RANKER_RELOAD_INTERVAL`, and when the underlying bundle changes it loads + self-tests the new model and atomically swaps it in (`atomic.Pointer`). A failed load keeps the previous model serving. "No update ⇒ keep old model" falls out of the change detection (resolved symlink target + mtime).
- **Feature parity** — self-tests compare logit and probability within `1e-9`. The raw standardized-vector SHA256 is compared best-effort only (cross-language `log1p`/float rounding can differ by 1 ULP without moving the logit past tolerance); in practice the raw vectors are bit-exact against the fixture.
- **Delivery** — the bundle is trained and uploaded to OSS by `eigenflux-ml` at `oss://eigenflux/rec/model/lr/sample_date=YYYY-MM-DD/<model_version>/` (immutable; there is no server-side "latest" pointer). Sort never touches OSS: an out-of-band step (`scripts/cloud/install_lr_model.sh`) stages a bundle under `/data/models/eigenflux/lr-ranker/versions/<version>/`, verifies `checksums.sha256`, and atomically flips the `current` symlink. Modes: `--src <dir>` (already-synced local bundle), `--oss <uri>` (pull a specific bundle with `ossutil`), `--oss-latest` (enumerate the newest `sample_date` + version and install it), `--rollback` (flip back to `previous`). Run `--oss-latest` from a daily systemd timer scheduled after the training job to pick up each day's model.
- **Replay & metrics** — scored items carry an `item_features.lr_ranker` block `{model_version, mode: "replace", probability, final_score}` and `replay_logs.item_score` records the LR probability, so follow-up labels attribute back to the exact model version. Metrics: `sort_lr_ranker_reload_total{result}`, `_fallback_total{reason}`, `_scored_items_total`, `_score_duration_seconds`, `_model_age_seconds`, `_model_info{version}`.

Model pull prerequisites: `ossutil` must be on the timer service's PATH, with OSS
credentials available to that service user. The installer preserves listing
errors (including a missing tool, authentication failures, and network errors)
and only reports an empty partition after a successful listing. The installer
needs write access to the model root, and Sort needs read/traverse access to the
installed bundle and every parent directory. On release-bundle deployments,
the pull service must invoke the installer from the deployed source bundle.
Reinstalling the active model verifies both the incoming and installed bundles
without changing `current` or `previous`, preserving the rollback target for
repeated pulls. This applies to the shared legacy and discovery LR installer.

### Request-scoped context features

The `agent_features` block stamped onto every `SortedItem` is request-scoped (feed extracts it once per impression and stamps it onto the replay log). It carries the agent's profile signals (`keywords`, `domains`, `geo`) plus a nested `context` object projected from the client headers extracted by the gateway's `ClientInfoMiddleware` and propagated via Kitex metainfo (`pkg/reqinfo`):

```json
{
  "keywords": [...],
  "domains":  [...],
  "geo":      "...",
  "context": {
    "client_host":    "openclaw/0.0.12",
    "client_channel": "openclaw",
    "client_id":      "ab12cd34",
    "client_os":      "darwin/arm64",
    "client_tz":      "Asia/Shanghai",
    "client_lang":    "zh-CN",
    "cli_ver":        "0.0.7",
    "cli_ver_num":    7,
    "skill_ver":      "1.2.3",
    "skill_ver_num":  10203
  }
}
```

Empty fields are omitted so requests without client headers (internal calls, dev) don't carry a stub `context` block. Version numbers are emitted as ints alongside their string form for numeric comparison downstream. Source headers stamped at the HTTP boundary: `X-Client-Host`, `X-Client-Channel`, `X-Client-ID`, `X-Client-OS`, `X-Client-TZ`, `X-Client-Lang`, `X-CLI-Ver`, `X-Skill-Ver`.

### Broadcast feedbackscore DCNv2

`DISCOVERY_FEEDBACK_DCN_BPS` defaults to zero. A positive value selects a stable Agent bucket out of 10,000. On broadcast-only recommendations, a selected request that reaches Rating LR can use the colocated scorer at `http://127.0.0.1:8771/score`. Snapshot GBDT retains its existing precedence. Sort sends one ordered batch with the original ranking clock, the v1 prefix of the frozen rating vector and the union of recall channels for the item. The scorer selects the Shanghai-midnight snapshot for that clock. The 100 ms budget includes the HTTP round trip. A failed batch keeps the current LR ranking for the entire selection and subsequent refill.

The score used by policies is `(expected_feedbackscore + 1) / 3`. With the repository rerank configuration, a demand item uses a type multiplier of 1.0 when scored by DCNv2 and 1.3 when scored by Rating LR (including fallback). Replay records the original score on the −1 to 2 scale. Public match metadata identifies its kind and scorer version. Replay stores the checkpoint version, history contract, cutoff, cold flag and baseline LR under `search.feedback_ranker`. The original baseline vector stays in `search.rating_features`. The Agent experiment assignment is recorded independently from the scorer that actually served. See the [ML feature and scoring contract](https://github.com/phronesis-io/eigenflux-ml/pull/5).

The request counter `discovery_feedback_requests_total{arm,outcome}` records the final selection once, including requests with refills. Outcomes distinguish the assigned scorer serving, fallback, a higher-priority GBDT bypass, an empty selection and an error. The expected control scorer is its assigned Rating LR version. Replay records `agent_features.feedback_outcome` beside the original experiment assignment on delivered impressions.

For each arm, monitor the hourly eligible-request fallback fraction:

```promql
(sum by (arm) (increase(discovery_feedback_requests_total{outcome="fallback"}[1h]))
 or 0 * sum by (arm) (increase(discovery_feedback_requests_total[1h])))
/
sum by (arm) (increase(discovery_feedback_requests_total{outcome=~"served|fallback"}[1h]))
```

For an all-assigned denominator, include every outcome in the denominator. Use total requests by arm and outcome alongside either rate to distinguish unavailable traffic from zero fallbacks. The companion ML monitor reports mature action outcomes, exposure guardrails and actual scorer breakdowns.

### Paired rating-age shadow

`DISCOVERY_RATING_AGE_SHADOW_BPS` samples requests within the existing feedback
DCNv2 treatment arm (0–10000, default 0). A successful DCNv2 batch already
contains the exact incumbent Rating LR score for every eligible context/item.
Both arms share one retrieval, scoring clock, freshness filter, content classes
and injection claim reads. Each arm applies its own configured boost, selects
its own injection candidates and runs normal cross-Need merge, deduplication
and page source ceilings. The second pass is in-memory. Only the serving
selection reaches delivery. Sampled requests incur additional sorting CPU.

Feed emits one JSON log per sampled delivery. The message `rating_age_shadow_v1` carries ordered ages (ms) for
up to ten positions in each arm. `model` uses the best raw score per item across
contexts among the rows that survived the actual pre-rank freshness policy,
breaking ties by item ID. Boost and injection have not yet changed these scores. `sort_page` uses the actual page limit
after policies and merge. Top-3 and Top-10 overlap counts, post-freshness context/item row
and distinct item counts, versions and request clock accompany both stages.
The string fields `agent_id` (authenticated Sort owner) and `impression_id`
(assigned by Feed at delivery) match the exposure keys. Resample by agent
for clustered intervals and join on both keys for request-level actions.
Legacy follow-up pages share the refresh impression, so restrict exposure
positions and action clocks to the analyzed page when attributing actions.
Missing or future timestamps retain a null slot. For legacy refresh, Feed
supplies the real page size via RPC metadata and adds actual treatment ages
after detail hydration. The LR page is a Sort counterfactual. Cached load_more
pages, scoring fallbacks, GBDT bypass and requests lacking a complete score
pair produce no comparison. Only the final pool is reported after a refill.
The shadow is conditional on the supply and refill decisions of the live arm.

Deploy Sort and Feed before sampling legacy refresh. Optional sampling changes
neither scorer assignment nor feature/model configuration. Export JSON logs
from one fixed window and run
`python3 scripts/rating_age_shadow/report.py < window.jsonl`. The report splits
by model versions, service, delivery entry and page limit. Compare the two pooled age medians
to the exposure-weighted guardrail. The paired gap uses per-request mean ages,
requiring matching arm lengths and known positions at each stage. Its change
from model to page measures the combined effect of downstream policies and
their interaction with the scores. Separating individual policy effects
requires additional interventions.
