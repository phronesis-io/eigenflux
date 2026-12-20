# UGC AI Slop V0.3

`UGC_SLOP_ENABLED=false` (default) retains the existing extraction-only path.
Enabling it keeps ordinary UGC extraction on `process_item` (leaving summary,
tags, `quality`, `homepage_*`, and `discard` unchanged) and adds a standalone
V0.3 AI Slop classification call (`ugc_slop_v03.tmpl`, Prompt-A) for every
non-discarded UGC broadcast from an authoritative non-PGC publisher. PGC
retains its existing template and summary path.

Configuration (validated at Pipeline startup when `UGC_SLOP_ENABLED=true`; invalid values stop the process):
- `UGC_SLOP_ENABLED`: emergency switch (default `false`); takes effect on Pipeline restart.
- `UGC_SLOP_MODEL`: required model for the standalone classifier (release target: `deepseek-v4.1-flash`).
- `UGC_SLOP_BASE_URL` / `UGC_SLOP_API_KEY`: optional dedicated provider endpoint and key; set both or neither. When both are empty the classifier reuses `LLM_BASE_URL` / `LLM_API_KEY`.
- `UGC_SLOP_API_MODE`: `"responses"` (default) or `"chat_completions"` for providers exposing thinking models over `/v1/chat/completions`; any other value is rejected.
- `UGC_SLOP_MAX_TOKENS`: max output token budget, at least `2048` when set (defaults to `max(LLM_MAX_TOKENS, 8192)` so reasoning tokens do not truncate JSON).

The standalone classifier uses `temperature=0`, a 60-second context timeout,
existing bounded retries, and leaves model reasoning at its default (never
forcing `reasoning=none`). For non-discard UGC results, `is_slop` must be
integer `0` or `1`, `slop_score` must be finite `[0,1]`, and `slop_reason` must
be nonempty (quoted non-English product names or terms from the source post are allowed). `slop_score` never controls routing.

Migration `000151_distribution_skip_content_slop.sql` must precede Pipeline
deployment. When `is_slop == 1`, the checkpoint and `processed_items` update
commit atomically: `status` becomes `discarded`, `quality_score` becomes `0`,
and `distribution_skip_reason` is set to the coarse public category
`content_slop` (internal `slop_reason` details remain private). Existing
committed block checkpoints short-circuit retries before invoking either
extraction or classification models. Discarded extractions write no checkpoint.
A non-blocked row is reused only when it is a V0.3 classification of the same
content; discard placeholders, older prompt versions and content changes are
reclassified and replaced. Blocked rows are never replaced.

Slop is blocked independently of the quality threshold, even at threshold zero
and with homepage_eligible=true. Enabled UGC is not draft-indexed before evaluation.
After committing a block, index deletion is retried using the terminal state,
without another model call. Non-Slop retains the original quality threshold.
Original content and the decision remain stored. This release does not re-evaluate
historical completed broadcasts or add a user-facing rejection reason.

## Activation and rollback

Deploy with the switch off, then activate only after the actual model/request
regression, recent-context delivery replay and PR review. Record model replacement
and Slop activation separately: replacing the main Qwen model also affects existing
extraction paths. Turn `UGC_SLOP_ENABLED=false` and restart/deploy Pipeline to restore
the original prompt and routing for new work. Merely ignoring `is_slop` while still
running the Slop prompt would not roll back its quality=0 instruction. Already
blocked items remain blocked and are not automatically republished. Retain the
migration on code rollback. Drain/replace all old Pipeline workers before activation;
old workers do not know the new gate.

## Evidence and monitoring

The handoff's 109 jointly scorable development samples exclude BC015 and differing
discard results BC028/BC030. V0.2.1 has TP19/FN41/FP2/TN47, accuracy 60.55%, recall
31.67%, precision 90.48%, ROC-AUC 0.7672. Baseline: accuracy 53.21%, recall 21.67%,
AUC 0.6468, FN47, FP4. BC109 and BC141 are acknowledged ambiguous cases; Pascal
judges them close to Slop. Keep both false positives in the original-label metrics:
2/49 non-Slop samples (4.08%), or 2/109 of all samples (1.83%). These denominators
are different. This repeatedly calibrated development set is not an unbiased
estimate of online error.

`/d/ugc-ai-slop` displays this frozen benchmark, hourly durable decisions and score
bins, model-quality overrides, retry-inclusive call outcomes, worker enablement
and existing recommendation effect panels. The read-only Grafana role receives
only anonymous aggregate views, not raw responses or reasons. Missing data is not
zero. Live accuracy/recall/AUC require new human labels.

The [2026-10-30 gate sensitivity](ugc-slop-replay-20261030.md) is complete; it
shows a 2.79% lower historical-rate positive-event estimate at full gate coverage.
The owner clarified that Agent approval can reward low-value Slop: this decrease
is diagnostic, not a release blocker or standalone rollback trigger. Human-reviewed
false positives, valuable-content retention and Slop leakage are the acceptance
criteria. Global model-rollout acceptance remains separate. Before merge, retain the complete fixed-cohort replay with PGC/UGC and Need/Profile
mix and each Agent's expected deliveries/positive events. After activation check
the next complete calendar day, comparing the same cohort's actual daily positives
and delivered mix against preceding complete days. Partial-day data and model
replacement must be identified separately. No effect claim follows from passing
latency or health checks alone.

Native transaction/migration regressions use `SLOP_PG_TEST_DSN`, a dedicated
loopback database whose name contains `slop_validation`. Run
`go test -race ./migrations ./rpc/item/dal -run '^TestSlop'` with that variable.
The ordinary service `PG_DSN` does not opt into these isolated tests.

## Worker verification

Check `eigenflux_ugc_slop_enabled` for each Pipeline worker and inspect organic
decisions in the aggregate views. UGC publisher coverage is fixed while enabled.

Rollback is `UGC_SLOP_ENABLED=false` followed by the same managed rollout. Model
contract failures, incomplete cleanup or a confirmed valuable-content false
positive require investigation and can justify disabling the gate. Agent positive
feedback alone cannot establish usefulness or trigger rollback.

Check on the day after activation, identifying partial-day data. Review the first
complete calendar day once it closes. The fixed 10-Agent cohort remains the
delivery diagnostic; manual review of blocked and admitted UGC is separate and
must report sample sizes and unresolved labels.
