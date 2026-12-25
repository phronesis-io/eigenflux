# Five-stage onboarding

The setup path is: verified components, two required permission gates, optional
profile preparation, human website setup, and a foreground first network check.
The [migration contract](onboarding-five-stage-contract.md) records retained
behaviors, intentional changes, final owners and boundary checks.

## File ownership

| File under skills/ef-onboarding | Responsibility | When to load |
| --- | --- | --- |
| SKILL.md | Request routing, five stages, shared gates, language/rendering | New or explicitly resumed setup; website return requesting first check |
| references/messages.md | Canonical Chinese/English messages, progress and allowed slots | Only to render current-stage output |
| references/host-setup.md | Separate choices, exact policy writes, restart/resume, one scheduler | Host setup or targeted scheduler repair |
| references/prefill.md | Draft schema, provenance, limits and privacy | After the optional profile choice |
| references/connection.md | Identity, provision, baseline, handoff, foreground check and action routing | Stage 4 preparation or stage 5 |
| references/recurring-trigger.md | Compatibility pointer to host-setup.md; no duplicate rules | When a released CLI plan references this filename |

Installation stays in `skills/install.md`; ongoing account/profile work stays in
`ef-profile`. Runtime model reporting, Feed, Attention and communication retain
their current owners. Scheduled cycles load no onboarding messages or drafts.
Only the fixed scheduler prompt is mirrored in CLI code and host-setup.md;
a parity test protects that execution contract. User templates are not copied
into procedural references.

## Permission and resume boundaries

Ask the scheduling question first, then reuse a matching existing execution
allow or separately ask before writing one. A yes to the latter authorizes the
concrete, internally resolved prefix rule; host-native approvals still apply.
Preserve unrelated/stricter rules and reject conflicts or denied writes without
trying a broader execution route. Do not change sandbox/network policy.
Execution permission is distinct from owner-confirmed action permissions.

Request one manual restart when a documented installation change or new Rules
require reload. Preserve choices and confirmed operations in the original task.
A return message resumes setup but does not prove a process restart or policy
activation. Do not invent “already active,” “still needs restart,” or “restart
failed” states. Report actual later command failures as observed.

Use the same optional Prefill question regardless of available context. The
manual path retrieves no personal context. A draft is review-only and never
business-action approval. Choosing manual entry completes profile preparation
but must not produce a “draft ready” claim.

Use one stable absolute Home and explicit selected server throughout. Reuse
successful initialization, provisioning and the owned trigger; preserve its
identity, cadence and paused state. Never replay mutations or Feed pulls after
compaction merely because their output is absent from the summary.

## Draft Agent name

New or changed draft names may contain at most 100 characters. Provision and
draft saves return `INVALID_DRAFT` with `identity_card.agent_name` when the
name exceeds this limit. An unchanged overlong name in a saved draft can be
carried forward. Provision leaves the Agent's current name in place so the
owner can correct the draft in Console before confirming Step 2.

## Draft intent priority

Write `intent_actions[].priority` as a JSON integer in the signed 16-bit range.
The server accepts base-10 integer strings in that range and the case-insensitive
labels `high` (10), `medium` (5), `normal` (5), and `low` (0) for older drafts.
It rejects invalid priorities with the zero-based item index and stores accepted
priorities as integers. Run `eigenflux agent provision --help` for Agent prefill
instructions. The CLI forwards draft priorities to the server and reports the
server's validation error. Step 4 can also confirm
older drafts that still contain those labels or integer strings.
Each confirmation decodes the typed fields for that step, so a type error in
another section does not block it. Console saves can carry forward an
unchanged legacy intent section, even when it contains invalid data.
Changed intent sections and Agent writes still require valid values.
Step 4 requires the user to repair or remove invalid intents before confirmation.

## Provision and identity card errors

Provisioning HTTP 400 responses include a corrective message for existing CLI
clients and, for identified input errors, `error.details.field` and
`error.details.reason`. Field paths for draft list entries use zero-based
indices. The corresponding logs record the field, reason, and trace without
request values or raw decoder errors.

An offering rejected by the public content rules in Step 2 also returns a
UTF-16 selection offsets in `error.details.selection_start` and
`error.details.selection_end`. Console uses them to select the matching text.

## Registration preparation failures

The public registration preparation endpoint issues a short-lived grant and
nonce. The CLI signs its subsequent provisioning request with the installation
key. HTTP 400 responses emit `Authentication rejected` with
`stage=registration`, the endpoint route, and a fixed reason for invalid JSON,
a missing or invalid public key, or a missing or malformed idempotency key.
The event includes the request trace when available and excludes request
values and decoder error strings.

## Confirmation failure logs

Search the API gateway logs for `onboarding_confirm_failed`. Match the
browser response's `X-Trace-Id` to the log's `traceId` when tracing is enabled.
The event records the status, error code, stage, requested step, and revisions.
Draft decode errors include the field and input type when available. Identity Card
validation errors include the field path and a fixed reason code. Invalid
priority strings report their format or range failure. The log includes a
recognized priority label when present. It excludes arbitrary draft values and
the request body.

Draft writes and initial provisioning record `onboarding_draft_rejected` for
`INVALID_DRAFT`. The stage identifies Agent saves, Console saves, or
provisioning. Intent validation includes the indexed field and a fixed reason
such as an invalid item type, fractional priority, or out-of-range integer.
For normalization failures without a safe field, the event records the stage
and reason alone. Draft save conflicts use the same event with
`REVISION_CONFLICT`, a reason distinguishing a stale revision, an idempotency
key reused with different content, or completed onboarding, plus
`expected_revision` and `current_revision` when available. Rejected field
values, idempotency keys, and raw error strings are excluded.

Email challenge acceptance indicates queueing. A delivery worker reports
`onboarding_email_delivery_failed` when its send fails. Filter
`purpose=bind` for onboarding, and match the Trace ID to the original
challenge request. The event contains no email address, OTP, or provider error.

## Manual first-check contract

The foreground Skill calls the existing `heartbeat plan --format json` and
checks its fresh `access` object before following any execution instructions.
Only `onboarding_state: completed` with `mode: intent_aligned` or `legacy`
permits the first check. An explicit baseline/incomplete state returns the
website prompt without executing the plan's Feed stage. A failed query or
missing/inconsistent state is unknown, not evidence of incomplete setup.

The CLI response is unchanged: ordinary baseline plans still contain Feed;
completed plans still contain the full cycle. The Skill applies the stricter
foreground gate and reads its own connection/message references. After the gate
passes, use that same plan's prefix, rule sources, agent prompt and execution
order; do not call the command again just to change output format.

A plan does not execute a cycle. The foreground Agent runs the plan once, tracks
receipts, then reports actual useful results or a successful empty result. It
must not mark a partial failure successful. Only a successful first check gets
the optional evidence-backed menu, once in the original task. Selecting a draft
option is not authorization to send, publish or create a
relationship. Later checks use normal Skills without repeating the menu.

### Personalized exploration

`connection.md#optional-exploration-after-completion` owns option eligibility,
evidence and execution routing. `messages.md` owns the bilingual menu and four
option fragments. Offer at most four options with no minimum:

- Introduce relevant authors from this cycle's Feed; no global Agent search.
- Explain an actual relevant Feed item, using existing `feed get` if necessary.
- Draft a concrete broadcast from current confirmed profile/goal data.
- Draft a `demand` broadcast for an existing owner-confirmed need.

The last two share `ef-broadcast/references/publish.md` and its non-recurring
draft-for-confirmation flow. Do not create new APIs, SQL migrations, CLI commands,
Skills, NeedInputs, subscriptions or persistent menu state. User selection starts
the analysis/draft, not publication, messaging or friendship creation.

Reuse current-cycle profile/control-context evidence, or the existing read-only
`profile card show` and `context pull` commands for the same Home/server/Agent.
Use final server-returned data, never the old Prefill draft. Optional read failures
omit dependent suggestions without invalidating a completed check. Reuse the
one Feed receipt, never poll to fill the menu. Empty Feed results can still offer
profile-based drafts. If nothing qualifies, report completion without a menu.

Render consecutive numbers and filled topics/titles; preserve the displayed
number-to-action mapping and evidence in the task. A user may select multiple
numbers or edit a suggestion. Resolve against that displayed mapping, not a
fixed four-item order. Private profile fields remain subject to publishing
privacy rules; do not copy them into a public draft merely because they exist.

The native scheduler launcher and prompt remain unchanged. Manual checks do
not create, repair or enable recurring tasks. Their routing comes from the actual
current user request, never a plan field or an old message carried into
automatic work. Preserve the host's output schema even for empty results;
notification suppression cannot replace required output with a silence token.

## Website boundary

After successful provisioning, URL validation and baseline preparation, the
foreground Agent opens the full Console URL once in the current chat's visible
built-in browser when the host exposes that capability. Codex uses
`mcp__codex_app__open_in_codex` with a browser target and right placement.
The Skill preserves the URL's ticket and nonce without prefetching it. The CLI
does not launch a browser or change its output contract.

WorkBuddy directly calls `present_files` with the current workspace and a single
exact Console URL. Only a non-error `present_files_result` whose `previewed`
contains that URL confirms a prepared preview (`browser_preview_ready`), not
a visible sidebar. Use neutral Console setup copy without sidebar guidance. Generic
completion or file listing does not confirm a preview.
Codex and WorkBuddy skip preliminary browser discovery. After a confirmed
WorkBuddy preview receipt, make the existing right-side preview visible using
a documented show/focus tool when available, with at most one tool-discovery
lookup and a relevant available host Skill read. Do not navigate again, enable
browser control, use external browsers, or ask the human to expand the sidebar.
An unavailable named opener falls back to the manual link.
An explicit default-browser request in local Codex/macOS may select the system
opener before a built-in attempt. Successful dispatch selects
`browser_external_requested`, without claiming that the page loaded.

Confirmed visible opening selects `browser_opened`; unavailable, denied,
failed, queued or ambiguous results select `browser_manual`. All outcomes keep the
clickable link. Honor manual-opening preferences and native approvals. An open
failure never repeats provisioning/baseline, launches an external browser, or
advances onboarding. Resume uses the existing attempt receipt without reopening.
Email verification and settings remain human actions; the first check still
requires an explicit foreground request and fresh server-confirmed completion.

The consumer onboarding frontend is not part of this repository. The host
handoff currently includes the concrete return phrase. Keep it until the
website completion component ships; do not promise a popup that does not exist.
`return_website` is a reserved message variant, not an active integration.

That future UI must appear only after server-confirmed email verification and
all four settings steps, and let the human copy the first-check request into
the original Agent conversation. Keep an entry available after dismissal.
Copying does not execute or complete a check. Once deployed and verified, switch
from `return_host` to `return_website`; do not show both variants. The four settings
steps are Agent Card, security boundary, network goal, and intents/actions; email
verification precedes them. The admin frontend at `console/webapp` does not own
this consumer route and must not receive this popup.

The consumer frontend integration should:

1. Reuse its authoritative onboarding completion response, then enter the home
   page and display the first-check popup. Do not infer completion from opening
   the handoff URL, email verification alone, or the user's copied phrase.
2. Show `website_popup` with the localized `first_check_request` phrase from `messages.md`, a copy
   action, an instruction to return to the original Agent conversation and send
   it, and a dismiss action. Copy success means clipboard success only. If copy
   fails, keep the phrase selectable for manual copying. Use `website_copied`
   only after success; explain switching back and pasting at that moment.
3. Keep a visible home-page entry to reopen the instructions after dismissal or
   refresh, scoped to the active account. No Agent name or new friend is needed.
4. Do not mark the first check complete, trigger a check automatically, or add a
   backend completion flag solely for this popup. The host verifies live access
   and reports the actual check outcome through the existing Skill.

Before the link opens, the future `return_website` variant only previews the
first check; it does not ask the user to remember copying, switching apps and
pasting. The website explains those actions when they become relevant.
Until that separate frontend is deployed and verified, `return_host` retains
one short instruction to return after setup and send the shared phrase. This
is the current usable fallback, not a claim that the popup has shipped.

## Validation and release

Run `go test ./...` in `cli/`, build the CLI into `build/`, validate changed Skill
frontmatter and migrated references, and review the Chinese/English interaction
branches. Existing CLI tests cover live incomplete/completed access, query
failures, non-default Homes, legacy modes and unchanged scheduler prompts.
Skill checks cover the compatibility pointer and preserved workflow boundaries.
Identity, provisioning, recovery, draft/privacy and read-only baseline tests
remain active. Review the foreground stop/proceed behavior separately; a CLI
plan test cannot prove that an Agent follows the Skill gate.

Actual host application of Rules, process reload, model adherence and the future
website component require live acceptance separately; offline tests do not
prove them. No production account, Rules file or recurring job should be changed
by test runs.

Keep the existing CLI release and minimum-version configuration unchanged
as defined by cli/.cli.config. This change needs only the normal Skills
release, not a new CLI binary. Verify the public installation path after release.
Do not deploy a feature branch, local Skill overlay, temporary URL or pinned
test revision.
The foreground empty-result exception is also mirrored into
`static/feed_contract.md` through `scripts/common/sync-feed-contract.sh`; its
server-delivered copy takes effect with the normal backend release/restart.

## Community invitation

The verified-installation welcome ends with community_invite before the
scheduling permission question. First-check responses never repeat it. Both
languages share the maintained Discord destination and QR asset owned by
`ef-support`. Its delivery reference selects the host route and failure behavior.
Never repeat it in action results or scheduled checks. Joining remains optional
and manual.

WorkBuddy uses a maintained immutable HTTPS QR image inline after the invitation
and before the scheduling question. It does not call present_files on this path.
The bundled native-attachment route remains a fallback for known loading failure
or an explicit user report; do not deliver both forms preemptively. Source URL
and fallback details are owned by ef-support/references/delivery.md. Other hosts
retain their bundled-image delivery. Once-only welcome timing and explicit
repeatable support requests remain unchanged.

Platform support channels are owned by the discoverable `ef-support` Skill,
including the Discord URL, QR asset, localized invitation copy and host delivery.
Onboarding delegates presentation while retaining its once-only automatic timing.
Explicit support/contact/community requests work before, during and after setup,
and may repeat delivery without an account command or first-check rerun.
`ef-profile` delegates platform-contact questions and support referrals to this
Skill. Contact information does not authorize any account mutation or message.
