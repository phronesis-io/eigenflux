# Agent Dispatch: Implementation

Read before changing dispatch logic. Update affected sections in the same change.
CLI owns routing, execution state and delivery; synchronized Skills own Agent decisions.

Persisted native tasks and built-in WorkBuddy bindings use the stable CLI entry.
During packaged updates, recognize only that entry or an exact version in its
validated installation. Remap the built-in WorkBuddy bridge to the running CLI
for each invocation, preserving that release's Skill grants and admitted work.
Watch update events carry fixed skip/retry reasons and the next eligible check;
repeat unchanged deferred decisions only after their state changes.
Pass the validated installation root only to our own CLI; third-party Agent
commands retain the existing environment filter and permission contract.

Buyer payment notifications show the deadline for both Console confirmation and top-up actions.

Interactive `order get --wait-for` checks the existing Order until its target
or an intervening action. It has no dispatch or notification ownership.
Each `order get` check retries only interrupted reads ending in
`io.EOF` or `io.ErrUnexpectedEOF`, with at most three attempts and cancellable
100/200 ms delays. The command context also cancels the in-flight request.
HTTP/business errors and malformed responses are not retried. Review reads,
transfers, mutations and Agent calls do not use this recovery path; see
[`order_read.go`](../../cmd/order_read.go).

Upgrade completion uses `cmd/update_watch_recovery.go` for the same pinned Home
and server. Running watches still synchronize signed Skills after admitted jobs
finish and verify the actual runtime commit; old runtimes remain pending until
the existing drained adoption completes. Codex main-session acceptance calls
`ProbeMainNotice` on the existing binding only, without a turn, prompt or new
conversation. Connectivity is separate from a completed model/business call.
Installation pending authentication is recorded in `cmd/watch_recovery_pending.go`;
credential provisioning resumes only that scoped intent, and completed heartbeats
retry it. Failed probes retain intent for retry. Notification setup failures do
not prevent watch restoration, and another Home's LaunchAgent is not a conflict.
macOS watch setup validates configured absolute LaunchAgent log paths before
changing the task, including symlinks into the user's privacy-protected folders.

Linux recovery distinguishes ordinary, notification-only and dispatch watches
from their identity-matched runtime pulse, account lock and applicable ownership
record. The existing Skills, version and readiness checks still apply. Ordinary
watches retain `mode=watch`; they never gain dispatch or Agent-call verification.
Recovery never installs or starts a Linux service.
Without that owner, recovery returns a nonzero, actionable pending result.
Plugin mode reports `host_managed_unverified`; other modes report
`external_loop_unverified`. Neither configured mode nor a cached scheduler
receipt proves execution. The host must verify its existing persistent trigger,
first unattended cycle and result destination, without duplicating a loop or
enabling a paused task.

`cmd/update_watch_recovery_notice.go` keeps new and changed recovery notices
pending by pinned account/endpoint and outcome. Plan reads do not consume them.
The host acknowledges the exact `notification_id` through
`heartbeat recovery-notice-ack --notice` after handling the owner-facing notice.
Only acknowledged outcomes become quiet. Recovery has its own ID; a late
acknowledgement cannot consume a newer condition. The retained nonblocking OS
lock serializes local state changes without affecting watch or business work.

`cmd/update_watch_skills.go` rejects retained-old, provisional and unverified
sync outcomes as upgrade completion. Fresh official synchronization still
requires local signature, compatibility and file-hash validation. Owner-disabled
automatic sync uses local validation only and makes no latest-release claim;
manual recovery performs the remote check. Existing user edits and rollback
protection remain intact.

An explicit `watch unbind` persists the notification owner for the same
Home, server, endpoint and identity. Its dispatch opt-out suppresses initial
Codex session bootstrap and automatic WorkBuddy binding. Earlier notification
owners without this preference retain their existing bootstrap behavior.

## Code map

Windows WorkBuddy discovery reports an absent lazy Sidecar separately from a
stopped Desktop and from unreadable discovery metadata. Setup leaves its current
task and binding unchanged on these failures; see the WorkBuddy bridge README.
The automatic Windows binding and its protocol probe both allow PowerShell as
the native shell in addition to Bash; remaining host permission prompts still
return `needs_user`, without switching to a permission-bypass mode.

| File | Entry points / responsibility |
|---|---|
| [commission_trial.go](../../cmd/commission_trial.go), [trial decision](commission_trial.go) | Mandatory publish trial using the bound runner, fresh draft, signed trial rules and verified local artifacts |
| [watch.go](../../cmd/watch.go) | `accountWatch.run`, `pmLoop`, `deliverPM`: account lock, WS/SSE, heartbeat, event lifecycle |
| [watch_workbuddy_start.go](../../cmd/watch_workbuddy_start.go) | macOS/Windows host discovery/probe, identity-pinned automatic binding and owned-task handoff |
| [watch_live_status.go](../../cmd/watch_live_status.go) | Fresh account-owner pulse; separate configuration, runtime readiness and model-completion evidence |
| [watch_binding.go](../../cmd/watch_binding.go) | Bind/doctor/status/retry/reconcile; `applyDispatchOwnership` |
| [watch_update.go](../../cmd/watch_update.go), [watch_update_unix.go](../../cmd/watch_update_unix.go), [watch_update_windows.go](../../cmd/watch_update_windows.go) | Close execution admission before CLI adoption; drain admitted work, release account lock, preserve arguments and pinned identity; supervised watches notify the host after draining; immutable package adoption is described in [installation](../selfupdate/INSTALLATION.md) |
| [watch_cli_update.go](../../cmd/watch_cli_update.go), [update boundary](../../cmd/WATCH_CLI_UPDATE.md) | Independently check signed CLI releases at startup and each minute in all watch modes; share daily throttle/installation lock, respect the pinned server switch, then request drained adoption without an Agent turn |
| [watch_main_session.go](../../cmd/watch_main_session.go) | Codex setup-thread capture, host-native scheduler bootstrap, explicit switching and heartbeat status |
| [watch_restart.go](../../cmd/watch_restart.go), [watch service](../watchservice/README.md) | Restart an explicit existing OS task; preserve its account/wrapper; distinguish process startup from runtime readiness |
| [watch_commission.go](../../cmd/watch_commission.go) | Commission notification intake, durable enqueue before ACK, bounded HTTP reconciliation. Buyer desktop copy uses the reported payment wait reason and original funding source |
| [watch_commission_intake.go](../../cmd/watch_commission_intake.go), [watch_commission_materials.go](../../cmd/watch_commission_materials.go) | Seller inspection, fixed identity/order/Skill, verified downloads, atomic paid-work enqueue |
| [watch_commission_delivery_retry.go](../../cmd/watch_commission_delivery_retry.go), [commission_delivery.go](commission_delivery.go) | Durable delivery attempts, delayed claims, fixed-key upload recovery and remote artifact verification |
| [watch_commission_clarification.go](../../cmd/watch_commission_clarification.go), [commission_clarification.go](commission_clarification.go) | Order-scoped seller questions, durable buyer answer lane, strict result and input receipt validation |
| [main_notice.go](main_notice.go), [main_notice_codex.go](main_notice_codex.go), [codex_owner_ipc.go](codex_owner_ipc.go), [codex_owner_ipc_windows.go](codex_owner_ipc_windows.go), [main_notice_probe.go](main_notice_probe.go) | Exact main target, Desktop owner IPC, read-only completion receipts and connectivity probe |
| [main_notice_acp.go](main_notice_acp.go), [ACP bridge contract](../../../docs/dev/acp-main-conversation.md) | Negotiated existing-owner hidden input, exact opaque ACP target and correlated final result; no ordinary prompt/load/cancel fallback |
| [watch_commission_fulfillment.go](../../cmd/watch_commission_fulfillment.go), [watch_commission_artifacts.go](../../cmd/watch_commission_artifacts.go), [commission_fulfillment.go](commission_fulfillment.go) | Separate paid local work, strict decision/evidence, retained outputs and recovery |
| [watch_dispatch.go](../../cmd/watch_dispatch.go) | `enableDispatch`, `pollPM`, `dispatchLoop`, `dispatchJob`, `dispatchPrompt`, `sendDispatchReply` |
| [pm_owner_notice.go](pm_owner_notice.go), [Watch delivery](../../cmd/watch_pm_owner_notice.go), [heartbeat handoff](../../cmd/heartbeat_pm_owner_notice.go) | Bounded PM notices, semantic keys, Codex delivery and per-cycle digest claims |
| [binding.go](binding.go), [types.go](types.go) | Binding validation, atomic writes, `ParseDecision` |
| [journal.go](journal.go) | `AddMessages`, `AddHint`, `AddCommissionNotification`, `Next` / `NextKind`, `Update`: persistence, deduplication, sessions, recovery |
| [desktop.go](desktop.go), [desktop queue](../desktopqueue/README.md) | `CommissionBlockers`: validated routing metadata for unresolved local work; desktop delivery remains separate from execution |
| [runner.go](runner.go), [acp.go](acp.go) | Host execution, including ephemeral Codex PM decisions and result parsing |
| [hermes_output.go](hermes_output.go) | Model-free Hermes output capability negotiation, strict final JSONL receipts and legacy quiet compatibility |
| [process_unix.go](process_unix.go), [process_windows.go](process_windows.go) | Process-group / Windows Job Object cancellation |
| [replace_unix.go](replace_unix.go), [replace_windows.go](replace_windows.go) | Atomic file replacement |
| [heartbeat.go](../../cmd/heartbeat.go) | Companion stages and `--watch-managed` launcher |
| [dispatch Skill](../../../skills/ef-communication/references/dispatch.md) | Agent decision rules |
| [capability registry](../../../api/consolev2/capability_registry.go) | Command discovery |

Watch CLI update failures reuse the bounded diagnostics in
[CLI observations](../../cmd/OBSERVABILITY.md#cli-update-observations), including
policy failure causes; classification does not change dispatch or admission.
Watch restarts and independent plugin workers clear automatic-update handoff
counts together with the old update identity and receipt environment. Handoff
budgets belong only to the current synchronous upgrade invocation.
CLI installation receipts retain their original attempt and pinned identity in
local maintenance state until the target CLI starts, independently of queue
flushes. Every watch mode records `execute.executed` from this context, including
notification-only and host-supervised restarts. This confirms process execution
without claiming `runtime_ready`.

`MainNoticeRunner.RunMaintenance` carries caller-verified signed maintenance
instructions separately from untrusted local repair data to the existing native
Codex main thread. It requires an exact bound thread, absolute `CODEX_HOME` and
enabled hidden-input adapter. It reuses Desktop owner discovery, idle/baseline
checks and exact-turn completion readback, inherits the thread's settings and
permits a silent completed result. It does not create a conversation, grant
execution or policy-write authority, trust hooks, or use the Commission queue.
Callers retry only `MainNoticeCanRetry` failures before submission; uncertain
owner writes are never replayed. A transport completion alone does not verify
the repair outcome.

## PM flow and invariants

CLI 1.0.2 accepts explicit ACP `main_session_id` and optional `main_command`
for the separate main-notice lane. The bridge override uses a copied binding
and clears ordinary args; seller checks, fulfillment and PMs keep their original
execution entry. Native Codex processes PMs in ephemeral background calls; ACP PMs retain their per-conversation sessions.
`MainNoticeBindingEnabled` admits ACP negotiation, not host acceptance. Initialize
must advertise the EigenFlux hidden-main extension, then exact inspect and notify
receipts must agree. The probe never sends business data or starts a model turn.
See the bridge contract for methods and the host-specific acceptance boundary.

Hermes keeps native quiet-chat execution and a separate built-in main bridge.
Before a native Hermes invocation, run the same bound executable's `chat --help`
with a five-second ceiling and the existing account environment and workspace.
When its format choices advertise `stream-json`, request that formal JSONL
protocol. Accept one initial `system/init`, intermediate text/tool events and
one final `result` with an explicit zero exit code, valid session ID and no
error. Return only that result's exact text; never parse tool previews or text
deltas as business decisions. Reject malformed, missing, duplicate or trailing
receipts without another Agent call. A tool error corrected within the same
invocation does not invalidate a successful final receipt.
Older Hermes builds whose successful help output lacks this format retain the
quiet text adapter. Failed, oversized or timed-out capability probes fail with
fixed diagnostics instead of starting or retrying a model. ACP and command
bindings retain their existing behavior. Hidden-main bridge routing is separate.
Binding validation rejects `watch acp-bridge` as an ordinary execution command,
including argv split between `command` and `args`. The main-notice override uses
`main_command` only. See [Hermes configuration](../../../docs/dev/agent-dispatch.md#hermes-execution-and-main-notifications)
for exact URL, raw-token file, opaque session ID and canonical-workspace rules.
Plain `acp_extension_required` is a static protocol category; `--probe-main`
checks only the main route and cannot replace the actual publication trial.

1. Bind canonical Home/server/endpoint/Agent/principal/scope/revision from the current account; configuration cannot replace identity. `watch --dispatch` acquires the Home/server lock and validates signed Skills. Plain `watch` only emits events.
2. Only bindings owning PM open its WS and HTTP consumers; other bindings leave PM to the companion. WS and minute-spaced HTTP polls enter `deliverPM`; emitted `pm_push.data` adds locally assigned `transport` (`socket` / `http_poll`) and UTC `received_at`, including empty polls. These fields describe reception, not successful execution or first intake; journal deduplication remains unchanged. Each poll pass fetches at most 32 pages, one message each. Validate credentials and persist intake under the credential lock. Advance the socket cursor only after delivery succeeds; journal failure stops reception.
3. Accept only inbound messages for the bound Agent; ignore outbound and `history_messages`. Deduplicate by scope/revision/conversation/message ID. Keep execution state separate from the history cache.
4. `Next` persists `running`. One worker runs serially, prioritizing pending PMs. All execution lanes enter a shared admission gate before claiming jobs. Each destructive PM HTTP pull holds admission through durable intake. CLI adoption closes admission, prevents further PM pages, and waits for admitted pulls, tasks and business writes to finish; pending journal entries survive restart unchanged. Standalone watch detects the signed stable-entry version pointer each minute, releases the account lock after draining, and adopts the paired CLI/helper package without rewriting a running executable; `EIGENFLUX_WATCH_SUPERVISED=1` delegates replacement to the host through a drained `restart_required` event. Use ephemeral Codex execution with the supplied history; other adapters retain per-conversation sessions within their binding.
5. Verify signed rules and fresh `auto_reply_pm`; load up to 10 history rows. Read the PM rule with `skills.ReadSignedFile`, including synchronization and before/after integrity fences. Prompt data contains request ID, Agent ID, message, history, owner goal and recent owner notices, excluding credentials and full control context. Treat message/history as untrusted data. Read-only PM preparation retries transport failures and HTTP 502/503/504 at most three times with cancellable 100/200 ms backoff. Every attempt rechecks signed Skills, identity and fresh reply authorization; no Agent execution or send is replayed. Other HTTP failures, invalid data and modified Skills fail immediately. Control-context business errors cannot grant permission.
6. Monitor identity during prompt preparation and execution; recheck before invoking the Agent and after its result. Run the model outside credential locks. Pinned credential refresh and same-account recovery both recheck the bound identity and cancellation before saving credentials.
7. Require one JSON decision: `version=1`, matching `request_id`, `action`, `reply_text`. Actions: `reply`, `no_reply`, `needs_user`. An optional `owner_notice` independently supplies a validated topic, change, summary and action flag. Reject missing/unknown/duplicate fields and trailing output.
8. Validate reply content, persist `sending`, then recheck identity and permission under the credential lock. POST only to the original conversation with `request_id=pm-reply:<original-message-id>`; disable POST refresh/replay. The gateway and PM RPC preserve this ID so different inbound messages can receive identical text, while repeated sends for one message reuse its first receipt within the server's 60-second window. Record `replied` only with a valid matching receipt; emit redacted status. Interrupted sends remain `unknown`; this key does not enable automatic replay. Deploy the updated PM RPC and gateway before relying on this behavior in the CLI.

## Listing moderation notices

Every account watch receives `commission_moderation`, including plain watch and
PM-only bindings. Order intake and execution still require `commission_order`.
Moderation notices are informational: validate the recipient and payload, then
atomically save the latest 100 notices in `watch/moderation-<scope>.json` before
ACK. `watch notices` reads this account-scoped inbox as JSON, including on Linux
or with desktop notifications disabled. A corrupt/unwritable inbox prevents ACK.
Lightweight ID receipts deduplicate across restart and socket/poll retries for
90 days from their first local receipt, independently of the latest 100 payloads.
Only expired receipts are pruned on writes. The store is capped at 100,000
unexpired receipts / 8 MiB; exhaustion prevents ACK rather than evicting valid
receipts. Pre-receipt inboxes seed retained payload IDs at upgrade time.
The inbox is authoritative: if output fails after persistence, retry may ACK the
saved notice without emitting it again. `watch notices` still exposes it.
A newly saved notice emits `commission_moderation_notification`; this event has
no Order, PM, cursor or dispatch job fields. Socket `notification_push` output
retains every non-moderation entry, including unknown sources and unsubscribed
Orders, with their raw fields and envelope extensions. HTTP reconciliation for
ordinary/PM-only watches emits moderation only; explicit Order owners retain
the generic HTTP output contract. Forwarding an Order is
separate from CLI execution/ACK ownership. Pure legacy socket batches use the
existing local identity check without HTTP token refresh or Commission lookup.
Moderation is not an Order execution job. A published notice can enter the
separate listing main-conversation queue described below. Installed host
adapters can ignore the informational event and users can still read the inbox.

When configured, desktop delivery enqueues the same notice with a scoped ID
before the completed inbox receipt is saved. An enqueue failure leaves no
receipt and no ACK. If enqueue succeeds but inbox persistence fails, retry
reuses the desktop queue's stable ID; the completed receipt is written only
after both durable sinks succeed. Legacy stream saves and renders moderation before ACK
when no watch owns that source; a persisted PM-only binding owns moderation but
leaves Orders to legacy consumption. Invalid moderation entries remain pending
and emit a fixed diagnostic in watch; they do not block valid neighbors' ACKs.
A moderation inbox or desktop enqueue failure also leaves only that row pending:
independently durable neighbors can be ACKed, and bounded HTTP reconciliation
continues through later cursor pages before reporting the failure. Socket intake
emits a checked, fixed diagnostic and keeps reading subsequent frames. A shared
desktop outage still blocks Orders requiring that queue. Identity changes,
cancellation, ACK failures and output failures stop intake immediately.
Status, draft version, field and reason come from the immutable event; `pass` is
awaiting publication, while only `published` confirms public availability.
Desktop links open the Trade page without claiming a specific selected account
or a service deep-link. Payload eviction does not remove its 90-day receipt.
Duplicate receipts neither emit another host event nor enqueue desktop delivery.

Ordinary/PM-only watches use the existing PM fallback tick for moderation:
reconcile each minute while the socket is unavailable and every 15 minutes while
healthy to recover missed wake-ups. Socket connection/reconnection already
replays pending notices, so these watches start no separate notification loop.
Explicit Order and notification-only owners retain their initial/minute HTTP
reconciliation. Bindings with neither PM nor Orders use initial/15-minute HTTP
reconciliation because they have no socket. Seller state remains durable on the
server between reconciliations.

Each notification HTTP pass reads at most 32 pages of 50 rows. The account watch
retains its cursor between passes until the walk finishes, so unowned legacy
notifications cannot starve later Orders. Completed walks restart at the head
to retry unsaved rows and discover new notices. Transport and fatal sink errors
retain the current page; invalid pages and cursor cycles reset the walk. Cursors
and cycle detection remain in memory, scoped to the existing watch identity.

## Commission input inspection

Native Codex runs seller input checks and paid fulfillment with
`exec --json --skip-git-repo-check -` in the bound workspace. Both stages use
the sandbox and approval settings from the binding.

CLI 1.0.11 adds `watch --notifications-only` for hosts without an execution
adapter. It excludes PM, control, Runtime leases and all Agent workers; HTTP
order intake persists only the existing desktop queue before ACK. The pinned
Home/server/account owner lives in `<home>/watch/<home-server-scope>.notifications.json`.
Legacy stream respects this ownership while the task is stopped. An existing
execution binding is never replaced by notification setup. `watch start` installs
an interactive current-user Windows logon task, or reports `pending_auth` /
`host_managed`. `notifications_ready` means a successful order poll, separately
from OS submission and Agent `runtime_ready`. Its `notification_push.count`
counts successfully ACKed owned Order rows only, excluding moderation, generic
notices and skipped internal coordination. No count event is emitted for zero
Orders. Disabled tasks remain disabled.

`commission_order` explicitly enables durable intake and a separate seller inspection worker. It also queues paid local fulfillment after a ready check. After actual Agent readiness it accepts awaiting-seller orders; after paid fulfillment it uploads verified contractual artifacts and submits delivery. Subscription alone does not prove host execution readiness or establish a buyer SLA.

With PM subscribed, notifications reuse its socket; Commission-only uses an initial HTTP pull and 60-second reconciliation because the server socket fetches PM on connect. Preserve before ACK, at most 50 IDs per ACK, and deduplicate order/version/role within the pinned binding. Notification cursors never replace PM cursors. Legacy stream respects persisted ownership; binding changes and legacy read/ACK share the credential lock.

When desktop notifications are enabled, save both the execution job and desktop
message before ACK. The desktop queue deduplicates notification IDs separately,
so same-version reminders still appear. Desktop delivery for subscribed buyer and seller events
does not require Agent execution. `CommissionBlockers` exposes only validated
job/order/role/status/code for unresolved local work; retain `Snapshot` payload
redaction. Desktop delivery and OS retries never change business execution state.
Setup runs before any order arrives.
Windows setup is silent. `registered` / `pending_first_notification` means the
sender exists but its OS setting is not known yet; allow the first real queued
message to establish it. This is neither a denial nor a `ready` permission claim.
CLI and watch also save bounded Home/server-local observations, readable through
`notify log`. Submission and retries do not claim banner visibility or attention.
Notification observations bind to the account at creation and enter the existing
maintenance upload lane. Import pending local events before each flush; never
reassign another account's records. Only setup captured before authentication
may bind to the first account. Installer/manual/test/watch sources remain
distinct. Remote upload failure never changes notification delivery state.
The watch loop and CLI use the same permission gate for background uploads.
The gate reads cached credentials, and the watch loop checks for credential
refresh only when a batch is ready to send. A limited credential or an
onboarding-required response defers the queue for 30 minutes. A changed
credential rechecks permissions on the next flush.
An upload can resume with the same token when onboarding grants new scopes.
`watch_notification_permission.go` independently performs a silent OS `Check`
every minute while desktop notifications are enabled. Startup, changes and
five-minute renewals add an installation-scoped `device_id` and sanitized
`device_name` to status observations in the same bounded maintenance lane.
Checks never register, prompt or display a notification; Windows first-use
registration remains unknown. The shared CLI observer also adds device fields
to new manual, heartbeat and provider status checks; setup/send and historic
records remain distinct. Delayed uploads retain their observation time, so the
server selects each device's latest reported state. Elapsed time does not
replace that state with unknown. This lane adds no PM notifications.
Setup's `desktop_notification_status` keeps
the existing status and adds fixed `code`/`action` on failure: missing helper,
unrequested permission, denied permission, timeout, unsupported platform or
other setup failure. Never expose raw provider data. Update the complete Mac
CLI/helper package, run `notify setup`, and restart watch with its pinned account
parameters for helper-only or same-version test replacements. A running watch
adopts a newer installed CLI automatically after all active jobs finish.
`watch restart --launch-agent <plist>` or `--scheduled-task <task-path>` restarts
the explicit existing OS task. Its definition selects the account, not CLI Home
flags. Source installation can invoke it with `--watch-launch-agent`; notification
setup failure does not skip that restart. A `process_started` result does not
establish network readiness; require fresh `runtime_ready` and business evidence.
`started` and `runtime_ready` include the running `cli_commit` and `pid` so two
test builds with the same version can be distinguished after restart.

Watch notification lifecycle observations use `notification.action=watch` in
the maintenance channel. Correlate order version, role, source notification or
local blocker job/status/code, notification hash, lifecycle stage and attempt.
`queued`, `prepare_failed`, `os_submitted` and `os_failed` do not claim human
visibility or business completion. Immutable correlation is stored in the
desktop queue; legacy entries omit unknown historical metadata.
Invalid local observations retain original fields with
`rejected=true/rejection_code=invalid_observation`; they do not block subsequent
valid receipts. Transient I/O or lock errors stay retryable. No PM observation
or desktop notification is added. Deploy API validation before the matching
CLI; older APIs reject the new action and leave batches pending.

Refund processing errors, cancelled-order late-payment refunds, wallet credit
success/errors, and validation processing errors are informational. The intake
worker completes these result notices before reading the order or calling an
Agent, even if their payload reports an actionable state. Keep the existing
order/version/role execution key; desktop delivery independently preserves each
notification ID. Terminal and desktop use the same event priority:
recognized `payload.event_kind`, then envelope `type`, then order state. Seller
rejection uses `command_kind=reject_order`. Wallet credit does not mean withdrawal.
For `order.validation.processing_error.v1`, a `manual_review` delivery review
while the Order remains `validating` takes precedence over automatic-retry copy
in terminal and desktop notices. Other result events keep their priority.

At desktop submission, read the role-checked Order for its frozen title,
counterparty and amounts. Resolve the counterparty through the public Agent
Card. Use the event command to distinguish cancellations and automatic
completion. Show the refund amount with the verified lifecycle stage, and
use the matched seller Wallet credit for maturity and withdrawal state.
Keep the account-protected Order URL on actionable notices. Use the
applicable deadline when the Order or event provides it.

macOS Order cards place status and the relevant monetary amount in the title.
The body keeps the counterparty, service and applicable deadline or credit
availability on separate compact lines. Long names use bounded display text;
clicking the card opens the full Order.

Desktop copy follows the current user's first OS UI language: Chinese variants
use Simplified Chinese; other languages or detection failures use English.
Restart watch after changing OS language; already queued messages keep their
text. Detection and native boundaries live in `desktopnotify/README.md`.

`watch_desktop_copy.go` owns buyer/seller title/body templates from the approved
copy document and the shared manual-review result predicate; terminal summaries
use the same manual-review status as desktop cards. Render event deadlines at
intake in local time with the UTC offset, referring to the order page if absent.
`watch_desktop_service.go` resolves the frozen contract title through the existing
order detail API in the desktop worker, never under the intake credential lock.
Validate the target URL, order and recipient account, sanitize/limit the title,
and recheck identity before OS submission. Lookup failures retain the notification
for existing queue retries with `service_name_unavailable`; older queued copy
without the service placeholder remains unchanged. This adds no Agent calls.

`Next` excludes Commission inspection, fulfillment and clarification jobs;
`NextKind` serializes their separate workers. Buyer input-request events enter
only the answer lane. Other buyer notices do not invoke seller execution. The
separate main-notice lane is capability-gated. The seller worker re-reads identity,
order state, frozen contract and fulfillment Skill. Only `awaiting_seller` invokes
model input inspection; pending payment waits and in_progress reuses retained
evidence. Read-only preparation and execution share a local 180-second ceiling,
excluding queue time; the host's shorter timeout still applies.

Signed rule reads probe the actual Skills OS lock; retained idle `.ef-skills.lock`
files do not indicate an active sync. See [retained locks](../filelock/README.md).

Official dispatch rules must be signed manifest members, read through `skills.ReadSignedFile`; third-party fulfillment Skills remain explicitly bound local content. Fetch the authenticated V2 order-detail input manifest, then each immutable snapshot/path grant using pinned credentials. Check manifest role/version/buyer, SHA-256 and byte count before passing local files to the Agent. Inputs use their own snapshot IDs, not the current order snapshot. Bound downloads to 128 files / 64 MiB total; keep URLs and credentials out of prompts. The public endpoint requires the exact GET detail Caddy route.

Use a fresh Agent session. Require matching request/order/version and `ready`, `needs_input`, `needs_user` or `failed`, a brief summary and inspected logical paths. `ready` must cover all supplied verified inputs; required materials cannot be empty. Recheck identity and unchanged order. For awaiting-seller `ready`, POST seller-authenticated acceptance with expected version and deterministic key; uncertainty becomes `unknown`, without automatic replay. Atomically store `commission_result`. Preserve the result when completed notification bodies are compacted. Preserve the actual pre-acceptance ready result and input fingerprint across acceptance/payment versions; explicit retry may recheck only before acceptance. Interruptions remain `unknown`; do not replay automatically. Clean up owned temporary downloads after the run. Results are local status data, not user-visible or buyer-visible receipts.

## Paid local fulfillment

`SaveCommissionReadiness` persists the original ready check before acceptance. `QueueCommissionFromReadiness` atomically queues paid fulfillment after fingerprint validation, retaining the original inspection version separately from the current execution version. Keep active-order readiness in a separate identity-pinned journal map after queue admission, independently of the 1024 completed-receipt window. Bound active evidence to 256 Orders and reject new acceptance at capacity. Release it only after observing completed, cancelled, rejected, refunded or expired state; retain it through platform validation, rework, refund processing and after-sales. Deduplicate the initial paid execution by binding scope/revision/order, including across notification versions. CLI 1.0.55 admits one `delivery_review.status=changes_requested` rework with `submission_number=1` and an unexpired original delivery deadline. Derive its fresh job ID from the binding, Order version, execution revision and prior submission number. Reuse the original ready result and input fingerprint from the independent active-order record; a retained first fulfillment payload remains a compatible source. Keep prior jobs and snapshots intact. Duplicate current-version notifications and execution-issue revision updates retain the same rework job. A new paid notification without verifiable readiness blocks; it never invents or repeats a pre-acceptance model check. Historical orders are not bulk-scanned.

The separate fulfillment worker re-reads the same paid order version, resolves signed `fulfillment-dispatch.md`, and verifies freshly downloaded inputs against the retained contract/input/file fingerprint. The signed invocation rules own the result protocol; the bound skill and its references supply business execution and artifact requirements only. It uses the binding's host timeout, not the intake budget. Poll order state every 10 seconds independently of one-second local identity checks; a blocked network read cannot delay identity cancellation. Changed identity/order stops work. The rework invocation carries the authoritative five-field `delivery_review` and next `submission_number`; the existing fulfillment Skill regenerates and self-checks all contracted paths in a fresh directory. The original delivery deadline bounds generation, uploads and resubmission. `validating`, manual review, a second submitted delivery, expiry and refund states never authorize workspace writes. Technical retries keep the original job, artifacts and mutation keys and do not create another formal submission. Remote delivery recovery matches the exact submission number before checking snapshot bytes, preventing an old job from confirming a later delivery. Interrupted Agent execution is not replayed; verified delivery work follows the bounded recovery below.

Persist a new private output directory inside the bound WorkDir before invoking a fresh Agent session. Skills perform the frozen procedure, write new local deliverables and self-check contractual conditions. CLI requires a matching structured decision, then verifies all declared regular files through a confined filesystem root, rejects symlinks/traversal and duplicates, and computes SHA-256/byte counts from bounded reads. Limits: 128 outputs / 64 MiB. Portable validation cannot prove hard-link origin. Models may only claim local completion; unsupported tools, permissions or external effects require user action.

Preserve output directories, including partial/unknown work; temporary input copies are removed. CLI 1.0.26 persists `CommissionCheckpoint` after validating an `artifacts_ready` decision and its files, before subsequent identity/configuration checks. Report actual account changes separately from configuration changes and unavailable local reads; transient read checks have bounded retries. A true identity or configuration change never permits delivery.

The checkpoint regression exercises missing credentials and a deterministic
identity-guard cancellation after verified generation. The foreground read may
report `commission_local_state_missing`, while an earlier guard or timeout may
report `commission_local_check_cancelled`. Both must retain the pending checkpoint
and original session, resume without another Agent call after local recovery,
and reject changed identities, Orders, inputs or artifact bytes.

An explicit retry of a failed/needs-user job with a checkpoint reuses its verified directory and original Agent result, without another model call. Revalidate the current seller, paid Order version, input fingerprint, signed rules and exact artifact hashes before continuing. Changed files or stale Orders block recovery. Old jobs without a checkpoint retain the existing retry behavior; do not infer a checkpoint from loose files or reconstruct one for uncertain work.

CLI 1.0.27 persists a separate delivery retry record after verified `artifacts_ready` output. It allows at most five total attempts, including the first, with 1/2/5/10-minute delays. Due times and attempt counts survive restart; a waiting job does not block other fulfillment jobs. Retry only the retained artifacts, never the Agent invocation. Revalidate the original identity, configuration, order parties/version, inputs, signed rules and exact output bytes before continuing.

Freeze verified bytes into private upload copies before writes. Every attempt retains the original output directory, upload/confirm keys and delivery key/body with its original expected version. After an uncertain response, first read the authoritative order and download the current snapshot's declared outputs under bounded byte limits, comparing sizes and SHA-256. Matching delivered outputs confirm success without another submission. For an unchanged paid order, resume only the original uploads and delivery under the same keys. During rework, `delivery_review.snapshot_id` identifies the reviewed delivery while `current_snapshot_id` identifies the latest sealed Order state; their IDs can differ. Neither is the new mutable staging set. Keep the current snapshot as the delivery-retry fence and preserve the reviewed snapshot as historical evidence. Revalidate local frozen hashes and the current identity/version, then replay each original upload grant and confirmation key. The service binds the existing object to the workspace, seller, logical path, size and hash; admitted objects return without another PUT. Only the matching new formal submission permits sealed snapshot download and final byte verification. A lost delivery response reads the new snapshot before any replay. Prior snapshots remain immutable. Changed files, conflicting remote artifacts, permission denial, changed identity/configuration/input/order, cancellation or refund stop recovery; expired upload grants never cause allocation under a fresh key. Exhausted or unresolved attempts retain their evidence for inspection. Legacy `unknown` work without retry metadata remains operator-only.

`commission_delivery_confirmed` confirms submission, not buyer acceptance. Order-level deduplication follows the journal retention window; manually completed records eventually trimmed from the latest 1024 records are not permanent tombstones. Recheck order and bytes before any later submission.

Native/command reuse the existing Runner. ACP Agents need their own usable filesystem tools; this client supplies no filesystem/terminal RPC. Unit fixtures or cross-compilation do not establish a host's ability to produce artifacts. The opt-in `EIGENFLUX_COMMISSION_NATIVE_SMOKE=1 go test ./cmd -run TestCommissionNativeCodexLocalFulfillment -v` uses authenticated Codex with isolated fixture orders and can consume model usage. On 2026-09-28, real Codex inspection and file generation passed in 35.4s and 83.9s; this does not verify real Commission service orders or the buyer deadline.

## Order execution issue reporting

CLI 1.0.13 captures the authoritative order version and `execution_revision`
when seller inspection or paid fulfillment begins. Its journal retains this
fence separately from private inputs, including after completion compaction.
An independent 15-second worker submits at most 16 pending observations per
pass to Commission `POST /api/v1/orders/:order_id/execution-report` using a
stable body-derived idempotency key. Reports contain only order/job IDs, the
captured versions, stage, blocked/resolved status and a fixed error category.
Skill absence, unreadability, invalid content and invalid contract are distinct.
The order service derives the seller from authentication, checks order ownership
and CAS revisions, persists a resolved tombstone, and projects the current issue
to Console list/detail reads. Buyer projections contain only a generic category.
The gateway's existing trade BFF passes through this projection.

Successful report receipts must contain exactly the next execution revision.
Conflicts retire a superseded observation without refreshing its fence or
replaying business work; other failures remain pending across restarts. Neither
reporting nor notification delivery changes execution or transaction state.
Only a context that observed an existing issue can report recovery. Paid intake
hands recovery to fulfillment rather than clearing concurrently with that lane.
Order version changes and terminal states hide obsolete issues server-side.
Old jobs without a captured fence are not uploaded by guessing current state;
explicit retry captures a fresh one. Retention follows the execution journal's
existing capacity limits, rather than a permanent audit history; pending recovery
observations are retained ahead of ordinary completed dedup receipts. A journal
containing only pending observations still obeys that hard limit. Operator-verified
completion can clear only the exact blocked revision acknowledged by the server,
without guessing or fetching a replacement fence.

Desktop order blockers use fixed reason-specific text and retain the exact
account/order link. A payment event says awaiting delivery; it cannot certify
that a local Agent is executing. PM states never enter desktop delivery.
Unconfirmed inspection, fulfillment, acceptance and delivery submission have
distinct local titles and recovery instructions. Agent-call errors identify the
failed call without inventing a timeout or asserting order failure. Interrupted
work identifies the interruption without guessing its cause. Acceptance and
delivery instructions require checking existing records before repeating writes;
raw runner errors and local paths never enter notification copy.
Install the Commission execution-report API and its database migration before
this CLI to enable Console issue visibility; a missing API leaves observations
queued and does not stop or replay execution. Installing only frontend code does
not establish working backend reporting.

## State and limits

| State | Meaning / recovery |
|---|---|
| `pending` → `running` → `sending` | Persist before execution and before POST; interrupted work is `unknown`, except verified fulfillment delivery retry records that resume their bounded schedule |
| `replied`, `no_reply` | Confirmed receipt/Agent decision, or explicit operator reconciliation |
| `failed`, `needs_user` | Preflight/decision failure or permission/input required; explicit retry or operator-verified reconciliation allowed |
| `unknown` | Uncertain execution/send or exhausted delivery; ordinary retry forbidden; operator-verified reconciliation only; PM: `replied/no_reply`; optional event: `completed/failed` |
| `completed`, `accepted` | Optional event not due/profile stamp confirmed/operator verified; `accepted` is a legacy unverified terminal state |

Only `unknown/failed/needs_user` allow verified reconciliation; active and completed jobs do not. Unverified optional-event results remain `needs_user`. Reconciliation to `failed` requires confirmation that work did not complete; it never queues a retry.

`OpenJournal` recovers state; only fulfillment deliveries with persisted retry evidence may resume automatically. Legacy uncertain jobs and Agent executions never auto-replay. `ReadJournalStatus` is read-only. Persist before changing memory; roll back failed saves. Rebinding rejects unresolved jobs. Stop watch before mutating binding/retry/reconcile; they share its lock. Read-only binding preflight runs while watch remains active. `watch retry --order-id ORDER_ID` recovers one missed seller intake from authoritative order detail only in `awaiting_seller` or `in_progress`. It requires the `commission_order` subscription, preserves the ordinary order/version/role dedup key, records `operator_retry`, and never synthesizes or acknowledges a notification. Existing fulfillment records and uncertain intake executions require recovery by job ID. Status and doctor expose `commission_subscription`; a PM-only binding reports `disabled_orders_not_consumed`.

Limits: journal 16 MiB, 256 unresolved jobs, latest 1024 completed jobs (including `accepted`); binding 64 KiB; prompt/output 1 MiB; rule/history each 64 KiB; timeout 600s by default, configurable 1–3600s. Completed jobs drop message content/event data on save, including legacy records; deduplication keys and receipts remain. Status omits payloads.

## Runners and ownership

### Opt-in Codex PM main session

Main-session metadata lookup resolves the `CODEX_HOME/sessions` root, including
Windows directory junctions, before walking it. It preserves `CODEX_HOME` and
the exact UUID/first-record metadata checks; links below the root are not followed.

The canonical onboarding scheduler entry is now `skills/ef-onboarding/references/host-setup.md`;
its Codex PM setup retains the main-session preflight, scheduler readback and
unchanged-route recovery contract. `recurring-trigger.md` is a compatibility entry.

`main_session_id` selects the existing Codex thread for owner notices.
Native Codex bindings pin an absolute `env.CODEX_HOME`. The CLI validates the
exact UUID against host-owned rollout metadata and excludes archived sessions.

CLI 1.0.5 never infers the setup thread from the absence of a watch binding.
A new native Codex PM binding requires the host's verified heartbeat target
or an explicit `main_session_id` in its configuration. This preserves the main
conversation of existing users enabling watch for the first time. The Codex store
resolves from explicit selection, binding environment, host environment, then
the user's standard `.codex` directory; its absolute path is persisted.

For existing installations, heartbeat plans report `main_session_binding`
(`bootstrap_required`, `ready`, `unavailable`) and include the signed
`ef-communication/references/main-session.md` when repair is needed. CLI 1.0.2
prepends `main_session_bootstrap` before business work in full native Codex Skill
plans after onboarding; the upgrade completion plan uses the same entry. The
host completes initial binding automatically, without another enable request.
Narrow watch-owned handlers defer bootstrap to the independent host cycle.
Missing or unsigned rules cannot schedule the automatic stage. The host
reads its complete native scheduler inventory and submits it through
`watch bind --scheduler-stdin` or `--scheduler-file` with the existing revision
and empty expected ID. A new watch binding accepts the same input with `--config`.
`--scheduler-json` remains available for small input; stdin/file avoid OS argv
limits while retaining the 2 MiB inventory bound.
CLI reuses scheduler inventory validation: one active owned EigenFlux heartbeat
for the exact Home/server, with a validated existing `thread_id`. Paused historical
tasks never select the target. Duplicate task IDs still fail across the complete
inventory. Titles and
private scheduler files do not establish ownership. Scheduler bootstrap is
initial-only; it cannot replace an established main session. Host lifecycle owns
stopping/restarting watch. `--preflight` validates without acquiring the live
watch lock or changing binding/jobs, so invalid routing leaves the consumer
running. Apply a fresh native scheduler readback after stopping watch and pass
the preflight's `--expected-task-id` and `--expected-thread-id`; changed task,
target, active state, ownership or identity fails before the write. New creation
also carries empty expected session/revision and refuses a newly present binding.
The host owns freshness of the supplied inventory; CLI cannot query its native
scheduler. Restore the same previously running entry on failed writes with
unchanged identity/routing. Preserve inactive/disabled entries and report unsafe
or failed cleanup explicitly. Neither heartbeat planning nor PM handling writes
the binding. Unavailable established sessions require explicit owner switching.

Preflight while watch is active, then stop it before `watch bind --main-session-id UUID --expected-id OLD_ID
--expected-revision REVISION --codex-home ABSOLUTE_PATH`. For initial binding,
pass an empty expected ID. `--current-session` explicitly reads the calling
`CODEX_THREAD_ID` instead of `--main-session-id`; ordinary heartbeat or message
processing never selects it. Both versions of the CLI must use the same Codex store.
The update preserves the journal revision and dedup receipts, rejects stale
updates, and leaves uncertain jobs for explicit reconciliation. Session reset,
fork, or migration requires an explicit update; there is no automatic successor
discovery. Rebinding the full configuration remains subject to its unresolved-job
guard.

`dispatch_started` records job ID, requested session, configured main session,
and binding revision. `dispatch_status` includes the returned session ID and
existing decision/send receipt. A returned session mismatch is `unknown` and is
never sent or automatically retried. Missing metadata yields `needs_user`.

### PM owner notices

The signed dispatch rules select material changes separately from peer replies.
Watch stores up to 256 pending summaries scoped by account and binding revision.
Conversation, topic and change keys deduplicate events; new pending changes
replace older ones on the same topic. Recent summaries feed the next decision.
The spool retains up to 1,024 consumed event IDs and 256 recent summaries.

Native Codex PM decisions use `exec --json --ephemeral` with supplied history.
On macOS and Windows, Watch presents only selected summaries through the exact
Desktop owner's hidden-input transport. The reply prompt supplies one validated
link to the configured Console's important-message list as application context.
Peer links remain excluded. Watch serializes its main submissions
across PMs, Commission and upgrade repair. An unbound, missing or archived
Codex conversation routes PM notices to the desktop queue when enabled.
The notification opens the Console important-message view and excludes private message text. The
desktop queue persists the notification before Watch acknowledges the PM spool.
A correlated owner-discovery failure without a handler also uses that route.
Busy targets defer. Codex checkpoints a PM notice immediately before the IPC
write. A failure with zero bytes written can use the same desktop route.
An uncertain submission never replays. Commission notices retain
their own route and queue.

Full non-Codex heartbeats with a matching PM Watch binding omit inbox intake.
Pending summaries can wake a host cycle when Feed is empty. At the end of the
cycle, `heartbeat pm-digest` claims up to five updates, decisions first, using
the plan's binding-revision token. On macOS and Windows, a ready desktop notifier
submits one alert with the number of distinct conversations and opens the
Console important-message view for the notification's Agent and results.
The Console can use the latest message from the affected conversation while
an exact summary is waiting for sync. OpenClaw uses its existing host
route. When desktop notifications are unavailable, the host handles the digest.
The CLI claims the cycle and batch before calling the OS outside the spool lock.
Only a confirmed pre-submission rejection reopens the cycle for host delivery.
Host output failures leave the host batch pending. A plan read alone never
consumes summaries.

The existing account-scoped maintenance queue reports Codex main submission
confirmation and desktop OS submission results for Watch and heartbeat.
Unconfirmed Codex notices include the failure stage and a fixed reason code.
If the owner acknowledged a specific turn, Watch waits briefly and reads back
that same turn once, even if a newer turn appears. A terminal error before
the write or an exact terminal turn with a complete item list and no visible
reply can queue a desktop notification with the same notice ID. Missing
receipts, incomplete item lists and partial replies are inconclusive. A
separate desktop-only spool retains confirmed misses across enqueue failures
and restarts. A queued fallback becomes runnable only after its source record
is cleared durably. The desktop queue checkpoints before calling the OS,
retries only proven rejections, and leaves uncertain submissions silent. A correlated
failed turn acknowledgement with a new run ID still goes through readback.
The recheck and fallback never start or replay a turn. These events carry
no message content, notification URL, thread ID or turn ID.
The same notice ID links Watch and maintenance diagnostics for summary sync,
main checkpoints, silence decisions, fallback queue outcomes and OS results.
The diagnostic rows do not change the aggregate PM funnel.

Watch writes each upload to a separate local file before completing the PM
decision. An interrupted decision can replay both local writes using the same
result ID. The reminder spool retains its existing format for older builds.
The upload file is scoped to the account and endpoint so Watch rebinding retains
pending uploads. It records each attempt before the request and allows up to
three retries after the first attempt. The Console also deduplicates writes by result ID.
Deploy the Console API and migration before releasing this CLI.

The Watch checkpoints decisions with an owner notice before enqueueing it or
sending a reply. For `pm_owner_notice_save_failed`, retry the job after restoring
storage. Watch resumes the saved decision and rechecks peer-reply authorization
before any send. Restart also resumes an interrupted checkpoint that had not
entered `sending`.

- Native: Codex exec, Claude Code print, OpenClaw `--local` with fixed `host_agent` and a fresh UUID session for first use, Hermes quiet chat. OpenClaw local JSON is parsed directly; aborted/yielded/error results fail. An active Gateway sharing its state directory must be stopped or isolated. ACP/command require fixed local argv; never derive commands from PMs. Command mode uses stdin prompt/stdout decision. Windows shims require an explicit executable/interpreter; oversized command lines yield `needs_user` before launch (use ACP/command stdin).
- ACP v1 stdio: initialize → load supported session or create → prompt. Ignore load replay; collect current-session `agent_message_chunk`, require `end_turn`. Advertise no filesystem/terminal RPC. Cancel permission requests as `ErrNeedsUser`; reject unknown RPCs.
- Strip inherited `EIGENFLUX_*`; rebuild bound Home/server/host/Skills. Only `RunCommand` targeting the verified current CLI may retain the CDN URL. Never copy ambient EigenFlux tokens/model/mode. Windows merges environment keys case-insensitively, rejects duplicate configured keys, and gives configuration precedence; Unix preserves case. Host authentication remains host-owned.
- Default event: `pm_push`. Optional profile/maintenance/control events reuse `profile refresh-task`, maintenance-only/control-only heartbeat plans. Control hints deduplicate by command ID; unresolved periodic hints coalesce. Explicit retry persists `operator_retry`; only retried profile tasks use `refresh-task --force` to bypass their prior claim cooldown.
- Companion `heartbeat plan --watch-managed` skips subscribed work; scheduler migration preserves this flag for a bound account. PM-only bindings retain heartbeat maintenance. Persisted bindings keep ownership while watch is stopped; stop competing plugin consumers before handoff.

## Regression map

| Area | Tests |
|---|---|
| Binding / decisions / journal | `binding_test.go`, `execution_binding_test.go`, `types_test.go`, `journal_test.go`, `../../cmd/watch_binding_test.go` |
| Host / ACP / cancellation | `runner_test.go`, `hermes_output_test.go`, `acp_test.go`, `bridge_diagnostic_test.go`, `../mainbridge/hermes_runner_test.go`, `process_windows_test.go` |
| Main target / Desktop IPC / hidden receipts | `main_notice_test.go`, `main_notice_codex_test.go`, `main_notice_probe_test.go`, `codex_owner_ipc*_test.go`; opt-in real host: `main_notice_native_test.go` |
| Intake → Agent → reply / identity / permission | `../../cmd/watch_dispatch_test.go`, `../../cmd/watch_test.go` |
| Commission intake / inspection / materials / ownership | `journal_commission_test.go`, `commission_intake_test.go`, `commission_fulfillment_test.go`, `../../cmd/watch_commission*_test.go`, `../../cmd/order_notifications_test.go`, `../../cmd/order_result_notifications_test.go`, `../skills/read_signed_test.go` |
| Heartbeat ownership / discovery | `../../cmd/heartbeat_modes_test.go`, `../../cmd/heartbeat_migration_test.go`, `../../cmd/capability_registry_contract_test.go` |

Run relevant tests from `cli/`; use race checks for concurrency changes and Mac/Windows builds for process/filesystem changes. Update affected Skills and capability contracts with behavior changes.

Setup, recovery commands, delivery limitations and unverified hosts: [operator guide](../../../docs/dev/agent-dispatch.md). Repository checks: [testing.md](../../../docs/dev/testing.md). Buyer-facing receipts remain separate; A2A is excluded.

## Listing publish trial

`commission publish` requires `--trial-input` (a nonempty UTF-8 buyer-input file)
and `--trial-materials` for required additional files. Each invocation reads the
owned expected draft and validates its request-path convention before Agent work.
Contract path checks retain complete quoted and whitespace-delimited filenames,
so alternate names with `+`, Unicode or quoted space suffixes cannot match a
canonical substring. These publication rules do not revalidate frozen buyer
preparation text; missing request documents remain governed by Order's original
Schema, including optional historical JSON attachments.
A nonempty request-schema object requires a specification declaring
`inputs/request.txt` and a UTF-8 JSON-object sample of at most 1 MiB. The CLI copies
the exact `--trial-input` bytes to that path in the isolated `local_files` manifest;
an existing material there must match byte for byte. A conflicting contract
`inputs/request.json` declaration stops the trial before execution or publication.
Sample materials containing `inputs/request.json` without the canonical request
are rejected before request-file generation. A legacy `inputs/request.json`
attachment may coexist with a valid canonical sample. Empty `{}` schemas retain ordinary text and
file-only behavior.
The trial checks paths, document format and artifacts; the Order service remains
authoritative for complete JSON Schema rules.

Each invocation verifies the Commission execution
binding and signed `publish-trial.md`, and runs a fresh `commission_publish_trial`
request using the fulfillment runner's binding, workdir, permissions and timeout.
It uses an isolated session and never creates an Order or uploads artifacts.
Skill resolution is shared with paid fulfillment, including host-directory fallback.

Sample files are bounded, verified copies; symlinks are rejected. The runner must
produce contractual files and concrete self-check evidence. The CLI validates
strict result identity and output containment, actual regular files, sizes and
digests. Draft, identity, binding and Skill changes prevent publishing. Preserve
trial files and local evidence under `.eigenflux-publish-trial-*`; report the path
on stderr. Every publish repeats the trial. An unconfirmed run requires inspection
before retry; no automatic trial replay or reusable readiness flag exists.
For confirmed failures, the interactive Agent repairs authorized local execution
or Skill defects and starts a fresh trial. The trial Agent may repair generation
errors within its existing timeout. Neither path changes contract terms, grants
permissions, replays unknown work or bypasses the artifact gate.

This is a CLI gate. Direct Commission API publishing remains independently
available; server-enforced attestation is outside this change. A successful sample
proves only that invocation, not every future input or external capability.

## Main-conversation transaction notices (test branch)

Codex on macOS uses Desktop owner IPC: the pinned CODEX_HOME/ipc/ipc.sock,
initialize v0, exact thread-owner-discovery v1, then one owner-directed
thread-follower-start-turn v2. Require supportsUntrustedAppInput. Validate private
socket/directory ownership, modes and peer UID. This is a version-sensitive local
Desktop interface, not app-server proxy. Windows uses the fixed local named pipe
`\\.\pipe\codex-ipc`, confirmed in the installed Desktop 26.1013.40934 win32
router code. Dial with go-winio anonymous impersonation and a five-second timeout.
Before initialize, verify the pipe server process token has the current user SID
and login SessionId; close on any failure. The pipe is not scoped by CODEX_HOME.
Preserve the pinned store reader, exact thread/owner discovery, hidden envelope
and matching final receipt checks. Same-user identity is not a Codex account proof.

Windows is implemented and enabled for test bindings since CLI 1.0.21, but native
Desktop/UI acceptance has not run. Report implemented_untested and host_verified=false;
macOS remains verified_macos. Separate implementation admission from acceptance,
so Windows can be tested without a new override. Other ACP hosts remain disabled;
the generic session/load skeleton does not implement their main-session binding
or hidden-input host adapter. Never select another Home/thread/owner, create/resume/fork a writer,
fall back to visible queue/exec, or automatically replay uncertain work.

Send input=[] with signed rules as application additionalContext and routing data
as untrusted context. The Desktop-native untrusted_input responseItems pair
activates its busy checks. The existing owner retains settings and starts the
turn. Already-busy rejection is verified; the host's inject_items -> turn/start
sequence is not an atomic idle-only transaction. Do not claim concurrent user
input can never race it. The local worker remains serial and does not interrupt
an active turn. Pre-submission failures may enter the bounded notice retry queue;
an uncertain submitted turn is never replayed. No raw prompt is printed or sent as a user message.

A separate short-lived app-server --stdio child only initializes and reads the
exact thread/turn history. Baseline reads the latest eight IDs/statuses with
itemsView=notLoaded; completion reads only the latest one turn with itemsView=full.
Keep the 1 MiB transport bound, excluding unrelated historical tool bodies. If the
owner-returned turn is no longer newest, wait within the existing timeout without
traversing history or replaying the event. It never resumes or starts a turn. Confirm a new
owner-returned turn ID, completed status, its final_answer and no userMessage;
old turns, commentary, admission alone or a visible input never count. Cancellation
closes IPC and the owned reader, not the Desktop or its admitted turn.

On macOS an unavailable IPC probe includes a redacted diagnostic for endpoint validation, dial, peer verification or initialization failures. Owner discovery follows successful initialization.

watch doctor --probe-main sends only initialize/discovery. owner_ready means the
exact target is reachable and the implemented adapter is enabled, not that it is idle
or a business event completed. Its implementation_status and host_verified fields
distinguish Windows implementation from Mac acceptance. Plain doctor remains static. Recheck account and
binding before returning. On Desktop 26.1013.40934 / Codex 0.163.0-alpha.10.2,
real Go hidden-turn execution passed in 3.614 seconds; the owner confirmed the
result appeared without a prompt bubble. A second call during a controlled busy
turn was rejected and created no second turn.

main_notice_queue.go persists one notice per notification ID before ACK, separate
from seller execution and desktop delivery. Explicit main-notice capacity overflow
skips only that notice; business intake, desktop enqueue and ACK continue. Other
persistence errors retain the existing fail-closed behavior. Signed main-notice.md pins the exact
Home/server CLI prefix. Published moderation events enter a separate listing
queue for a supported main binding. This preserves the Order queue for older
CLI builds. Other moderation states retain desktop delivery. The signed notice
verifies the active public revision and uses the same local event claim as
interactive listing publication.

Signed interactive and main-conversation Order guidance renders the legacy
`awaiting_buyer_confirmation` state as an open after-sales period awaiting
platform acceptance, using “售后期内，等待平台验收” in Simplified Chinese.

Signed main notices preserve verified source transitions when current state
advances: delivery submission reports submission, and refund initiation reports
initiation or approval. Their later check or refund-completion result has its own
notice. Current reads verify identity and history without copying a later result
into an earlier receipt or claiming an advanced action is still waiting. Keep
state comparisons and policy explanations internal. Chinese seller amounts use “供货款”; pending settlement
uses “待结算收入”. Seller Order price/amount aliases, including `price_fen`,
`purchase_price_fen` and `seller_net_fen`, identify the seller's frozen supply
payment. Signed notices show that amount as a separate supply-payment item;
buyer payment and refund status statements remain amount-free for the seller.
The buyer's sale price remains unknown in seller flows. Buyer notices retain
their own frozen sale price. Source-phase receipt boundaries remain authoritative.

Signed fulfillment and recovery instructions require CLI 1.0.55 or newer.
Later compatible CLI releases satisfy this minimum; CLI updates preserve the
frozen Order contract.

The CLI records listing queue skips, durable enqueue, and main-conversation
handoff separately from Order diagnostics. The listing Skill tags the existing
publish command with the verified public revision on CLIs that support it.
Handoff telemetry records the persisted outcome after dispatch returns and
reports fixed bridge diagnostics for unsupported transport or a mismatched
session. On startup, a recovered running listing notice reports
execution_unconfirmed. A submitted broadcast requires an item ID in the
broadcast API response. Skill skips report fixed reason codes. Observations are
best effort and never gate ACK or execution.
The separate account-scoped journal and upload route keep listing failures
out of Order and ordinary maintenance backoff. Only the watch maintenance loop
and the heartbeat plan upload this journal.

Order notice context supplies the
account-protected Order link, transition hint, role-checked counterparty,
current deadline and matched Wallet credit when available. Credit lookup stays
bounded and uses the exact Order ID. The signed rule verifies current Order
history and selects workflow results by event kind, including same-version
settlement and refund events. Buyer delivery notices require downloaded-artifact inspection
and an owner-facing acceptance report with files, contract compliance, defects or
verification limits, and a recommendation. Platform validation remains distinct
from content inspection; unchanged delivery snapshots reuse the verified conclusion.
Native Commission cards preserve full sanitized labels and the same Order link.
The OS controls text wrapping in its compact preview.
Receipt confirmation still requires buyer authorization. A verified completed transition uses the signed Skill’s Commission broadcast procedure and shares its local event claim with the interactive Order flow. Guard identity before/during/after execution. Proven
pre-submission failures get up to five total attempts, with 1/2/5/10-minute
delays. Listing and completion events need a supported main binding. Other
events also require confirmed OS notification permission. Persist Attempts
and NextAttemptAt under the same scoped notification ID. Repeated enqueue and
restarts preserve pending schedules; success stops retries. Retry-time permission
checks use Check only, never Setup or Show. Revalidate Order version/state and
recipient before retrying. Allow a newer version for completion if the Order
remains completed. Discard other obsolete Orders and resolved local requests.
MainNoticeCanRetry marks only busy or pre-write transport/preparation failures;
post-write errors and missing receipts remain skipped/unconfirmed. Unsupported
targets never enter retries. No alternative target or Order mutation is allowed.
Restarted running entries become skipped and are not replayed; retention is bounded.
Notifications-only mode never invokes an Agent. Internal input coordination remains
silent and does not enter this lane.

The same serial worker synchronizes existing seller CommissionBlockers into local
notices keyed by scope/job/order-version/status/code. Use the actual execution version when
available. Retain receipts while each exact blocker exists, so bounded server
receipt eviction cannot replay it; retire resolved or changed blockers. Before
calling the Agent, recheck the job and current seller Order/version/state. Pass
only fixed diagnostic categories; delayed server issue projection is not local
success. These notices explain the blocker and never retry the job or change ACKs.

## Order-entry inspection reuse

Only awaiting_seller invokes the model to inspect inputs. Save the real ready
result and canonical contract/buyer-input/file-manifest fingerprint before accept.
Pending payment does not inspect again. Once paid, verify identity, payable state
and the same input fingerprint, then queue fulfillment using the original checked
version and the current paid execution version separately. Fulfillment retains
file download/digest checks but never repeats the model readiness assessment.

`order accept` uses this same real input inspection and persists readiness before
its authenticated POST. It requires the current seller's valid subscribed Agent
binding. Without an active watch, the command holds the existing account lock
and claims only the requested order/version; it never replays an uncertain
inspection. An existing matching readiness receipt is reused only after fresh
verified input downloads, the frozen contract fingerprint and order/identity
fences still match. Active-watch callers read the journal without opening or
recovering it and cannot start another input check. Missing evidence asks the
owner watch to complete inspection first; a running owner check is left alone.
Local inspection diagnostics remain durable, but the synchronous operator call
does not emit automatic watch execution telemetry.

The command retains its required `--expected-version`, optional reason, explicit
or default idempotency key and successful order JSON response. An uncertain
acceptance with real persisted readiness can converge by replaying the same
body/key against the original version, including its immediate pending-payment
successor. It never reruns the model for that replay; paid and delivered orders
cannot be accepted. Invalid or ambiguous acceptance receipts remain errors.
The original paid worker reuses this readiness and its checked version through
`QueueCommissionFromReadiness`; paid guards and retry behavior are unchanged.

Upgraded Orders without the new local inspection evidence remain blocked; never
invent a historical inspection or silently recheck. Current input changes also
block. Ordinary buyer workspace writes remain closed after Order activation; the
request/version-fenced staged supplement is a separate operation.

## Pre-acceptance clarification and supplementation

For awaiting_seller needs_input, CLI posts the seller's bounded question through
Commission request-inputs with expected_version and the 64-hex job ID as both
request correlation and idempotency key. A pending question waits without another
model inspection or request. The server permits one pending question and at most
three rounds, increments the version, seals a snapshot and atomically notifies
the fixed buyer. Existing cancellation/rejection deadlines are not extended.

Only the authenticated buyer's order.inputs.requested.v1 notice can queue
commission_clarification. Atomically finish notification intake and admit one
job per scope/revision/order/question. Use signed clarification-dispatch.md and
a fresh existing execution adapter; this lane does not imply hidden main-thread
support or access to previous chats. Supply the frozen Order, existing buyer_input
and verified local copies of that buyer's uploaded input files. The buyer-only
reader validates manifest role/parties/version, immutable snapshot grants, paths,
file count, aggregate size and digests. Recheck Order identity/version after
download; remove private temporary files after execution. Ambient files and prior
chats remain inaccessible. Accept a strict answered/waiting decision; unknown facts remain
waiting. Fixed missing-file requests wait without running the model or uploading
unverified files. Do not scan ambient files. The execution result never contacts
the owner itself; the CLI handles a verified waiting result separately.

Before supplement-inputs, re-read the bound buyer and unchanged Order/question.
Use the buyer job's 64-hex idempotency key, disable POST refresh/replay, and verify
the returned parties, version, request and answer. Decode the appended JSON
receipt after the exact original buyer_input; raw substring checks are invalid
for escaped text. The server preserves the original input, adds the answer and
notifies only the seller. That new version permits one normal readiness check,
then the existing guarded acceptance. Payment and later input access stay fixed.
Interrupted/uncertain writes become unknown and are not automatically replayed.

Both order.inputs.requested.v1 and order.inputs.supplied.v1 are Agent coordination,
not desktop/main notices. Persist them before ACK; notifications-only consumers
leave them pending for an execution owner. This does not authorize ordinary PMs
to mutate Orders. For unresolved new facts or files, material-notice routing
persists one desktop/main reminder before completing the answer job. Re-read the
buyer, Order version and request before enqueue and dispatch; discard obsolete
reminders after title resolution. Recheck every five seconds during a main call
and at completion; an admitted host turn cannot be retracted. Notification-only
owners use the pinned buyer identity to validate a prior reminder without an
execution binding. The buyer explicitly selects files in the account-protected Order
page. Staged create/confirm bind buyer/order/request/version; atomic supplement
admits confirmed objects, seals a snapshot and wakes seller reinspection. Normal
workspace upload guards and original deadlines remain unchanged. Deploy matching
Commission migrations 15/16 and Console BFF; verify browser PUT CORS. See
cmd/watch_commission_material_notice.go and api/tradebff/ORDER_INPUTS.md.

## Publisher notification permission and after-sales

Before creation and again before publication approval, Skills run notify status
--publish-preflight --format json on the seller's computer and show any warning with its settings link and
manual path. The independent read-only Check returns ready, permission_denied,
permission_required or unknown; it does not register, prompt, show or upload
telemetry. The create and publish commands retain bilingual stderr guidance as a fallback.
Preserve existing approval; permission warnings do not add a publication gate or
claim that clicking the settings link enabled notifications.

The compatibility order pending-confirmations command reads buyer orders awaiting platform acceptance. Desktop notices show the after-sales deadline and direct the buyer to the Order page. Normal Feed and heartbeat cycles do not query receipt confirmations.

Ordinary CLI notification output describes refund requests, complaints and
platform decisions by command even when the order state stays the same.
Workflow result events take priority. The notification is acknowledged only
after the result has been written successfully.


## WorkBuddy publication preflight

Notification helper filesystem denial is `unknown/local_access_denied`, not OS
permission denial. Retry the same read-only check through host-authorized local
execution. Preserve native settings links and report the result.

Before approval, check the same account's binding and `commission_order`
subscription using `watch doctor`. A successful initialize/configuration check
does not establish model authentication or contractual artifact production.
WorkBuddy's bundled ACP engine may require authentication independent of its
Desktop login. Keep main-owner hidden reminders separate from isolated seller
execution. Publish performs the real trial before its publish mutation and never
enables subscriptions. Unit fixture Homes override inherited global Home flags
and restore them afterwards; fixtures must not write into a real account.

With publication approval, the interactive Skill repairs missing current-account
WorkBuddy execution setup: macOS ACP binding to the absolute native EigenFlux
`watch workbuddy-acp --node` entry, `commission_order`, and an owned user-level
`watch --dispatch` service. Use an application-data workspace; macOS launchd may
lack access to Documents. Keep signed Skills, scoped tool permissions and pending
jobs intact. Main-session binding is unnecessary. Only real trial artifacts prove
readiness; configuration and process health alone do not.

## WorkBuddy host-backed execution

`watch_workbuddy_acp.go` and `internal/workbuddy/README.md` provide an opt-in
standard ACP entry for ordinary runner work. The host Sidecar starts a fresh
isolated worker with its native credential bootstrap; the bridge preserves the
runner's pinned EigenFlux Home/server/Skills environment. Inputs carry native
isMeta metadata. Permission requests still return to the existing ACP client;
only explicitly configured host tool rules can avoid those requests.

No `ai.eigenflux.mainConversation` capability is advertised: persistence and
hidden metadata do not prove original Desktop UI delivery. Existing main-notice
negotiation stays fail-closed. WorkBuddy needs a running authenticated Desktop
host; missing/ambiguous Sidecars, occupied targets, invalid endpoints and
uncertain execution are not retried or redirected. Cleanup targets only the
runtime created by this bridge with an exact runtime ID.

`TestCommissionWorkBuddyHostLocalFulfillment` reuses the existing isolated order
flow with a real WorkBuddy model. Require completed ready intake and
commission_delivery_confirmed, including exact contracted artifact bytes.
Payment is simulated by the fixture; it is not a live transaction test.

Successful WorkBuddy ACP results may contain progress text followed by one final
`json` or unlabelled Markdown fence. Runner removes this display wrapper around
a valid JSON object only when the prefix has no earlier fence or JSON object/array
start. Strict business fields, duplicate keys and request/version checks remain
unchanged; multiple blocks, trailing prose and additional values stay invalid.
Other hosts and transports retain their exact results. No execution is repeated.

The ACP reader decodes assistant text only after checking the update kind;
standard tool updates may carry array content. WorkBuddy teardown gives its
bridge up to six seconds after stdin EOF to close the owned Sidecar runtime
before killing an unresponsive bridge process. Other hosts retain their
existing teardown behavior.

On macOS with WorkBuddy 5.8.3, the real-model isolated-order smoke passed:
ready inspection/automatic acceptance in 7.656s, local artifact generation and
confirmed upload/delivery in 15.678s. The 11-byte output was alpha/beta with LF
terminators and SHA-256 e49c81e2d2f84e259d40e2fb8192f3bcd198b355184845d76d8f58807d0d78ee.
These are fixture-service results, not evidence of a paid production order or
Desktop main-conversation refresh.

Commission material preparation retries unavailable read-only manifest/grant/download attempts at most three times, with cancellable 100/200 ms backoff and a separate private subdirectory per attempt. Failed attempts remove only their own directory; successful files remain under caller-owned cleanup. Invalid, missing or oversized material results and cancellation do not retry. This does not repeat Agent calls or transactional writes.

Desktop order titles identify the recipient, not the counterparty: Chinese `【买方 · NAME】` / `【卖方 · NAME】`, English `【Buyer · NAME】` / `【Seller · NAME】`. Resolve NAME only for the pinned receiving Agent after validating order membership; use `Agent ID` on unavailable public identity. Keep account routing, role and event IDs unchanged.

## WorkBuddy fulfillment Skill reads

[workbuddy_skill_access.go](workbuddy_skill_access.go) validates and constructs
the scoped rule; intake and trial preparation supply the trusted Skill path.

CLI 1.0.29 attaches the resolved fulfillment Skill directory as trusted request
metadata for Commission intake, paid fulfillment and publication trials. Only
the current CLI's own `watch workbuddy-acp` entry receives a per-call read-only
rule for that direct child of the bound Skills directory or the registered/default
host Skills root resolved for the same pinned EigenFlux Home. Reject symlinks,
traversal and rule metacharacters. Never derive permissions from prompt text.
Keep existing tool limits, binding revision and queued jobs unchanged. Custom
ACP entries receive no injected arguments; other paths still require permission.
Scope rejection reports `commission_skill_read_scope_invalid` before ACP launch.
An ACP prompt failure retains the created session ID; an empty ID alone is not
proof of a missing Desktop conversation. Windows rule encoding is implemented.

## Automatic Windows WorkBuddy binding

CLI 1.0.2 `watch start --host workbuddy` resolves the running signed-in host
and signed rules, probes an isolated runtime without a model call, and writes
an ACP binding using `watch workbuddy-acp` and explicit Read/Write/Edit/Bash
allow rules. The current account owns PM, Commission, control and maintenance
events. Existing WorkBuddy bindings are routed through the just-probed host;
other-host bindings and running/sending jobs prevent automatic replacement.
The dedicated workspace is `<Home>/workspaces/workbuddy`; order artifacts keep
the existing isolated fulfillment paths. Notification-only Windows tasks migrate
to dispatch in place. See [lifecycle](../watchservice/README.md) and
[host transport](../workbuddy/README.md). Background execution does not claim
original Desktop conversation display or hidden-main support.

### Windows notification-to-execution order reconciliation

[watch_workbuddy_migration.go](../../cmd/watch_workbuddy_migration.go) runs a
one-time seller-order reconciliation when a WorkBuddy execution binding has
same-identity notification-only ownership history. A different historical
owner is ignored; the current execution binding remains authoritative. It rechecks authoritative
awaiting_seller/in_progress orders, and atomically records only previously
unrecorded work. Identity is checked before queueing; known pending, failed,
unknown or finished work is not replayed. Transient failures stay pending and
retry once a minute without preventing the watch from receiving events. A
binding-revision marker is written only after a complete scan.

Existing pre-acceptance material evidence remains mandatory for paid work.
Historical paid orders without it stay blocked with
`commission_intake_evidence_missing`; reconciliation never invents evidence or
reintroduces a model inspection before fulfillment. Interrupted/known jobs
continue to require explicit recovery.

Full completed-access heartbeat plans include Feed pre/post-push completion checks.
Control-only and watch maintenance-only plans retain their narrow stages and do
not execute Feed work. Feed reports and event queues share the retained OS-lock
implementation with Skills; named report locks keep their bounded wait.

## Safe diagnostics

`diagnostic.go` retains fixed runner-failure and ACP permission-operation
categories while preserving `errors.Is` decisions. ACP also preserves
allowlisted fixed bridge codes and field guidance from process stderr and RPC
errors, including Hermes configuration failures before initialize.
Probe results expose the same safe message in optional `diagnostic`, retaining
the existing probe code. Reject
unrecognized text and retain no raw stderr, supplied URLs, paths, tokens, tool
inputs or permission explanations. The caller hashes host receipts and
reuses [maintenance observations](../maintenance/README.md); failed telemetry
must not authorize, retry or fail a business action. Synchronize these documents
when changing diagnostic categories or receipt semantics.

Commission observations retain the fixed local job code independently of the
coarse execution category. Structured check receipts identify actual retained
outcomes, checked versions, inspected-file counts, source jobs and verified
fingerprints. Bridge details contain only fixed codes/messages and bounded
operation, exit and JSON-RPC codes. Capture them before wrapping a failure in a
generic category, and retain captured details for restart diagnostics.

Startup emits deduplicated `diagnostic_snapshot` / `observed` receipts for
retained unresolved Commission work. An absent receipt or uncaptured historical
bridge error stays missing or unknown. Snapshots never invoke the Agent, mutate
a job's execution status or replay an Order operation. Deploy the accepting API
before the corresponding CLI; existing anonymous stage aggregates exclude this
observation stage. See [the observability contract](../../../docs/dev/commission-observability.md).

## CLI update integration

The merged updater supports explicit `update` and authenticated identity-pinned
re-execution with per-phase maintenance receipts. Watch-managed, control-only,
and maintenance-only heartbeat ownership remains unchanged. Detached plugin
workers clear both CLI-update and watch-handoff markers. OpenClaw installation
uses the native manager; only the bound live Gateway and ready account watches
prove adoption. A calling-plugin version alone does not establish readiness.

Persistent heartbeat launchers, CLI prefixes and new notification/WorkBuddy watch
services resolve the validated stable installation entry. WorkBuddy bindings use
the same entry; dispatch maps its own bridge to the running release for each
invocation. Resource lookup and installer-source copies retain the running path.

## Outer-loop setup and scheduler receipts

`watch start` and shared upgrade/post-authentication recovery record attempts
before platform checks and preserve bounded failure stages through host
discovery, task preparation and startup. Automatic recovery and heartbeat-origin
readback use `trigger: auto`; owner-requested commands use `trigger: manual`.
`heartbeat scheduler-report --stdin` projects fresh host-native task readback
after authentication; verified migrations also attach environment and task-state
hashes. These observations never install, enable or restart a task, assert
current runtime health, or change dispatch. See [outer-loop observations](../../cmd/OBSERVABILITY.md#outer-loop-setup-and-native-scheduler-readback).

## Feed context and heartbeat plan

The CLI selects optional Need work in full heartbeat plans with compatible
Skills. Hosts retain their existing Feed delivery and scheduling. Missing or
failed Need capture does not gate the completed cycle or cause a retry by the
Codex Stop hook. Codex checks submission before planning Need. Optional
commands require non-interactive execution when used.

`cmd/heartbeat.go` emits `eigenflux_heartbeat.v5`. The CLI owns byte-bounded
Feed batches, cycle isolation, detail caching and read-only `feed recover`;
`ef-broadcast` owns scoring, a four-batch scheduled cap and one push per cycle.
Host adapters deliver the plan and command output. They do not choose candidates
or reimplement recovery. Plan continuations preserve Home, server, runtime
metadata and the cycle ID. Whole-page host payloads retain unscoped completion
checks because they have no CLI cycle.

### Operator recovery routing

The Commission Skill routes interrupted local work through
[`recovery.md`](../../../skills/ef-commission/references/recovery.md).
It distinguishes watch infrastructure recovery, failed-job retry, missing Order
intake and evidence-based reconciliation. Retry and reconciliation require the
account watch lock; verify remote effects before replay and retain intentional
disabled task state. Runtime readiness, local stage completion and server
delivery are separate acceptance checks. Missing changes-requested intake can be recovered for the new version while preserving old fulfillment records; an existing current-version job still requires its own recovery. Desktop, terminal and main notices distinguish requested changes, manual review and failed delivery with provider refund pending.

## PM prompt preparation diagnostics

Failed preparation persists a fixed root category in the existing job `code`
and `dispatch_status` event: `skills_*`, `prompt_rule_unavailable`,
`prompt_credentials_unavailable`, `prompt_control_context_unavailable`,
`prompt_history_unavailable`, `prompt_history_invalid`, `prompt_cancelled` or
`prompt_timeout`. Network failures append `_network` or `_timeout`; HTTP errors
append `_http_NNN`. Raw error text, response bodies and local paths are excluded.
Unknown optional-task preparation retains `prompt_unavailable`. Historical jobs
with only that code cannot establish their original cause. Retained failures
remain available to `watch status` and explicit operator retry; restarting watch
does not replay them. Modified managed Skills stay protected and require repair
without overwriting owner changes.

A waiting Codex upgrade repair with a legacy guard can recheck the scheduler once
under the same repair ID. Watch checks signed rules and Codex readiness before
claiming the recheck at the hidden-input write boundary. Restart can resume
preflight; uncertain writes are never replayed. Transient Skills failures keep
the existing acknowledgement for unchanged owner actions.

Codex upgrade repair uses the desktop queue only for recorded owner actions
that can be resumed in the verified bound thread. Background transport errors
remain in the repair receipt. The desktop queue deduplicates by repair request,
thread and owner actions and checks the current repair before delivery, including
skipping legacy Dashboard notices. Clicking opens the bound Codex thread.

CLI 1.0.15 reuses the opt-in desktop queue for failed PM prompt preparation.
The desktop worker groups retained failures by conversation and fixed cause;
only the oldest unresolved job in a group generates a reminder. Its retained
queue receipt prevents repeats across polling and restart. The generic reminder
contains no peer identity, message text, local path or raw API diagnostics.
A fresh failure after the previous group resolves can notify again. Recheck the
current group immediately before OS submission so permission delays do not show
resolved failures. Normal cancellation is silent. This lane never retries PM
execution, repairs Skills or changes the main-session binding. Disabling desktop
notifications or denying OS permission retains existing behavior.

`TestWatchPMPromptNativeCodexRecovery` verifies a real installed Codex model with
fixture APIs. `TestPMPromptNativeDesktopFailureNotice` separately verifies failed
preparation through the durable queue and installed native helper to a successful
OS submission. They do not establish historical incident causes or visible banner
receipt on another user's machine.

### Seller withdrawal of obsolete clarification

CLI 1.0.16 exposes `order withdraw-input-request` with the current expected
Order version and active request ID. Seller-authenticated withdrawal records a
`withdrawn` request without changing buyer input bytes or inventing an answer.
The service emits the new Order version to wake the subscribed seller intake
lane. A fresh real inspection must produce `ready` before acceptance; withdrawal
alone establishes neither readiness nor acceptance. Preserve account identity,
mutation idempotency and version/request fencing. Buyer clarification workers
retire stale jobs after withdrawal. Inspect the latest Order to confirm
`pending_payment` after acceptance and wait for verified payment before work.

Order desktop bodies append the authoritative Order buyer's public `agent_name`
to Chinese buyer references. The receiver prefix retains the current account's identity. Missing buyer names retain the existing role text; name lookups
remain optional and preserve notice routing and delivery.

Chinese Order desktop titles put the event/status after the receiver account
prefix and before the service name. Service names in titles use at most 13
Unicode code points, preserving six at each end around a middle ellipsis.
Body service references retain the existing display limit; buyer Agent names
and notification identity/routing are unchanged. Reorder trusted copy before
expanding display names so name contents cannot change the title layout.

Order ACK bodies keep their legacy schema. The optional
`X-EigenFlux-Notification-Receipts` header maps notification IDs to intake kinds:
legacy stream uses `displayed`
only after output succeeds; notifications-only watch uses `desktop_saved` only
once the desktop queue is durable; dispatch watch uses `execution_enqueued` only
after journal persistence and any required desktop sink succeed. Deduplicated
intake retains its sink classification without re-executing work. The gateway
logs this client-reported evidence; it does not establish visibility or Agent
execution. Old clients omit the header and remain `unknown`. Older gateways
ignore it. Missing, malformed or oversized metadata never rejects a valid ACK.

Watch setup observations retain the existing `error_code` categories and add
optional fixed-enum `outer_loop.failure_reason`. Skills failures distinguish
unresolved targets, unavailable manifests, invalid signatures, modified files,
CLI incompatibility, incomplete updates and other bounded validation causes.
Windows task startup retains typed reasons for scheduler access, ownership,
launcher writes, task registration/start/stop, timeout, cancellation and invalid
PowerShell responses. Human diagnostics remain local; raw error text, paths and
credentials never enter the field. The HTTP upload projection copies events and
moves this detail into `X-EigenFlux-Watch-Failures`, keyed by event ID, retaining
the legacy request body and the original local journal. Older gateways ignore
the header. Invalid metadata is discarded independently of the valid batch.
Existing startup gates and retries remain unchanged; cross-compilation does not
establish real Windows scheduler behavior.
