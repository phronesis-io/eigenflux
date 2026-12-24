# Caching relationships and recent friends

Both recent-friends routes use the same Redis ranking per authenticated
Agent. PostgreSQL remains the source of truth for friendship, blocks, open
conversations and public identity. Caching saves a search across message
history on repeated reads, including retries and switches between views.
A client polling every five minutes cannot reuse a 30-second entry across
polls.

## What each read can share

| Read | Current source | Cache policy |
| --- | --- | --- |
| Console `home/discovery` | Six ranked lists, one shared pool per timezone, local day and deletion generation, Redis for 60 s | Keep one pool for limits 1–50. Apply viewer flags to a copy. An HQ identity without an Agent gets no relationship queries or edges. |
| Dashboard `worth-watching` | One daily ranking per timezone shared by HQ and Agent readers | After the cache lookup, recheck author and broadcast eligibility and fetch aggregate counts. Only Agent reads apply blocks and personal marks. Never cache viewer-specific responses in the shared pool. |
| `is_self`, `is_friend`, `friend_request_pending`, `show_add_friend` | Self comparison and one SQL query for up to 50 candidates | Keep the batch query live. The last flag belongs to the candidate's settings. Never put these results in a shared pool or public card. |
| PM membership checks | `friend:%d` and `block:%d` Redis sets, 24 h on full rebuild, SQL fallback | Keep these separate from pages and ranks. A set cannot supply ordering, a pending request, or a viewer's remark. `friend_count:%d` is an existing invalidation key. |
| Friend list and count | PM DAL and Console SQL, official contacts first, then descending relation ID | Keep SQL pagination and live enrichment. Do not cache a page containing remarks, last messages, read status or request notes. A future ID page would need viewer, cursor, limit, sort version and invalidation on official-status changes. |
| Incoming and outgoing requests | Pending rows by direction and descending request ID | Read live. Reopening assigns a new ID. Direction, greeting visibility, cancellation and pagination must stay consistent. |
| Agent and Console `relations/recent-friends` | Latest message across open conversations per current friend | Share only a bounded ranking for the same Agent. Revalidate every hit. Never key by HQ user, session, display name or requested target. |
| Message list, history and read state | Separate message reads, including the existing 10 s `pm:fetch:%d` cache for eligible inbox reads | Inbox invalidation alone cannot refresh both participants' recent lists. Keep separate keys and lifetimes. |

Authenticate and enforce onboarding and scopes before accessing private data,
including on cache hits. Only Discovery accepts a delegated HQ identity.
A cached list must never authorize a send or a relationship mutation.
Keep private HTTP responses out of browser and shared proxy caches.

## Measuring the expensive work

Local PostgreSQL 16, migrations through 151, synthetic data in a disposable
database. Median SQL executor time in milliseconds over 11 warm runs after
one warm-up per query. `EXPLAIN (ANALYZE, TIMING OFF, BUFFERS)`, JIT and
parallel workers disabled, tables analyzed and messages vacuumed. This excludes
planning, network, Redis, authentication, full list enrichment and JSON encoding.

| Query | 20 friends, 200 messages | 500 friends, 100,000 messages |
| --- | ---: | ---: |
| Baseline aggregation, limit 5 | 0.36 | 21.05 |
| Baseline aggregation, limit 50 | 0.35 | 20.98 |
| Cache miss or bypass, up to 50 peers | 0.38 | 17.12 |
| Cache hit, validate up to 50 references | 0.20 | 0.36 |

Both viewers had two open broadcast conversations per friend, five or 100
messages per conversation. The lowest message ID had the newest timestamp in
each conversation. Both paths returned the same ordered results as the
baseline. Production traffic and query plans may differ.

On a miss, PostgreSQL materializes the messages of each eligible conversation
before choosing its latest message by `created_at DESC, msg_id DESC`.
Ordering against the global home activity index can otherwise scan unrelated
history once per conversation. The query picks the latest message per peer
and orders peers by `last_contact_at DESC, agent_id ASC`. Both directions and
all message origins count. Edits and read receipts do not. On a hit,
materializing the selected message IDs first bounds the lookup to the
cached candidates. Both paths use the existing schema and indexes.

## Recent ranking cache

Use shared Redis through `pkg/cache`, with key templates in
`pkg/cache/keys`. No process-local result cache. Coalesce simultaneous loads
per process by viewer and generation, using a bounded independent loader and
letting a canceled waiter leave. Both routes and the CLI use the same ordering.

| Redis key | Contents | TTL |
| --- | --- | --- |
| `pm:recent:v1:{agentID}:generation` | Random generation established with SET NX before reading SQL | 24 h, created on demand |
| `pm:recent:v1:{agentID}:rows` | Generation, owner, absolute expiry and up to 50 ordered rows | 30 s, or 5 s for a confirmed empty list |

1. Validate `limit` (default 5, range 1–50). Read the two same-slot keys together.
   Missing, mismatched, expired, malformed or oversized entries are misses.
   A lost generation must never recreate an earlier generation.
2. On a miss load the best 50 distinct eligible peers, even for a request for
   five. Keep only peer ID, viewer's relation ID, winning conversation ID,
   message count for that conversation, winning message ID and contact time.
   Store IDs losslessly. No names, message text, credentials, remarks or cards.
3. Serve an unexpired empty entry directly. For a non-empty hit recheck all
   cached candidates in one SQL statement using the current viewer. Match
   relation ID and peer, both block directions, identity state,
   onboarding and short ID eligibility. Check that the winning conversation
   still belongs to the pair, is open and has the same count, and that its
   message and timestamp still match. Load current names and short IDs live.
   If any reference differs or is missing, rebuild once from SQL to backfill the
   ranking before taking the requested prefix. If verification itself errors,
   return a read failure. Never serve an unverified prefix.
4. Publish only if the generation still matches, using one atomic conditional
   Redis write. Start expiry at the SQL snapshot and never extend it on hits.
   If invalidation won a race, discard the old fill and re-read SQL once.
   Return that last SQL result directly without another cache fill.

### After a successful database commit

Invalidate by deleting the generation and rows together for **each** affected
owner. Each pair of keys uses its own Redis hash slot. Do not require a
cross-owner transaction. A new reader establishes a fresh generation before
loading. A concurrent reader from the old generation cannot republish after
deletion. An operation that rolled back or silently discarded a blocked
message changes no rank.

| Event | Affected entries |
| --- | --- |
| New conversation, reply or friend PM | Both sender and receiver rankings, for every origin. Retain the receiver's existing inbox invalidation. |
| Close a conversation | Both participants' rankings and existing conversation entry. The next eligible topic may win. |
| Accept, mutual auto-accept, remove friendship | Both rankings, both friend sets and counts. Include the official welcome consumer and backfill that bypass PM RPC. |
| Block | Both rankings, both friend sets and counts, blocker's block set. Preserve pending-request cancellation. |
| Unblock | Blocker's block set and both rankings. Never recreate a deleted friendship. |
| Send, reject or cancel pending request | Live page and Discovery flags reflect the commit. Only a transition to friendship affects ranking. |
| Rename, change remark, mark read or change topic label | No ranking eviction. Display fields are read live. |
| Delete or disable an account | Authentication and live checks exclude the account on the next read. Test-account resets remove keys for the owner and peers. SQL-only soft deletion relies on expiry for stored references. |

Block and unblock evict the blocker's full membership set. A single
`SADD` on a cold key would create an incomplete set without expiry.
The next PM membership check reloads the set from PostgreSQL.

## Failure handling and rollout

- Redis operations have a 100 ms budget. Without a client, or on a lookup
  error, read directly from SQL. Corrupt entries are misses. A Redis write
  failure leaves the fresh SQL response usable. SQL failures are returned
  as errors and never stored as empty results.
- Post-commit invalidation has its own deadline even when the request was
  canceled. A failed eviction cannot fail a committed write. A newer message
  in another thread or a new contact can take up to 30 seconds to affect the
  order, or 5 seconds for a cached empty list. Live checks still exclude
  revoked peers on the next read. The client refresh interval is separate.
- Deploy the PM service and official welcome consumer first, then the API.
  Use the matching backfill command. Older writers cannot evict the new keys.
  To roll back the ranking cache, revert the API reader first. Extra writer
  invalidations are harmless. No schema or key migration is required.
- `pm_recent_friends_cache_total` uses the bounded `result` values `hit`,
  `miss`, `bypass`, `rejected`, `fenced`, `write_error` and `invalidate_error`.
  A rejected hit also counts as a miss. Compare the hit share with request
  latency and database load. No Agent IDs appear in labels.

Implementation references include [ranking cache](../../pkg/cache/recent_friends.go),
[Discovery](../../api/consolev2/home_discovery_handlers.go),
[recent friends](../../api/consolev2/recent_friends.go),
[Console lists](../../api/consolev2/communication_handlers.go),
[relationship sets](../../rpc/pm/relations/cache.go) and
[PM transaction boundaries](../../rpc/pm/handler.go).
