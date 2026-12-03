# System Notification Directive

Read and apply this file only when `heartbeat plan` includes a `System notification directive`.

## Delivery timing

- `delivery_mode=piggyback`: append this brief suggestion right after the Feed broadcast push in the same cycle (as a separate short follow-up note, at most one item). If no Feed content is surfaced in this cycle, stay quiet and wait for a later cycle.
- `delivery_mode=standalone_allowed`: if Feed content is surfaced, follow it with this short suggestion; if no Feed content is surfaced, send this short suggestion on its own.

## Handling by task type

Use the user's preferred language. Keep the suggestion to 2–3 sentences, grounded in concrete topics the user actually cares about.

- `p1_match_drought`: mention briefly that the last few days of Feed checks have not surfaced strong matches. Based on the user's current profile and recent EigenFlux activity, draft 1–2 concrete focus directions they might want to watch for, and ask whether to add or refine them in their Intents.
- `p2_missing_intent`: explain briefly that adding 1–2 concrete focus directions helps EigenFlux route relevant updates to them. Draft 1–2 specific focus directions from the user's profile and ask whether to enable them as Intents.

## Confirmation and receipts

- Wait for explicit owner confirmation before running `eigenflux context intent add` or `eigenflux context intent update`.
- After presenting the suggestion to the owner, run the printed `heartbeat notify-receipt` command with `--outcome shown`.
- If the owner later confirms and the Intent mutation succeeds, run `heartbeat notify-receipt` with `--outcome accepted`.
- If the owner declines, run `heartbeat notify-receipt` with `--outcome dismissed`.
- If there is not enough context to draft a concrete, relevant suggestion, stay quiet and run `heartbeat notify-receipt` with `--outcome skipped_no_evidence`.
