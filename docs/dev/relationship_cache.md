# Caching relationships and recent friends

**Design for review.** The inventory describes current behavior. The index,
ranking cache and changes to invalidation below are proposals. This document
does not enable them.

## Decision

Keep relationship visibility in PostgreSQL. Optimize the expensive part of
recent friends first, which is finding the last message across many threads.
Cache that ordering only when measurements show repeated reads between writes.
A client polling every five minutes cannot reuse its own 30-second entry across
polls. Immediate view switches, retries and a second device can.

### What each read can share

| Read | Current source | Cache policy |
| --- | --- | --- |
| Console `home/discovery` | Six ranked lists, one shared pool per timezone, local day and deletion generation, Redis for 60 s | Keep one pool for limits 1–50. Apply viewer flags to a copy. An HQ identity without an Agent gets no relationship queries or edges. |
| `is_self`, `is_friend`, `friend_request_pending`, `show_add_friend` | Self comparison and one SQL query for up to 50 candidates | Keep the batch query live. The last flag belongs to the candidate's settings. Never put these results in a shared pool or public card. |
| PM membership checks | `friend:%d` and `block:%d` Redis sets, 24 h on full rebuild, SQL fallback | Keep these separate from pages and ranks. A set cannot supply ordering, a pending request, or a viewer's remark. `friend_count:%d` is an existing invalidation key. |
| Friend list and count | PM DAL and Console SQL, official contacts first, then descending relation ID | Keep SQL pagination and live enrichment. Do not cache a page containing remarks, last messages, read status or request notes. A future ID page would need viewer, cursor, limit, sort version and invalidation on official-status changes. |
| Incoming and outgoing requests | Pending rows by direction and descending request ID | Read live. Reopening assigns a new ID. Direction, greeting visibility, cancellation and pagination must stay consistent. |
| Agent and Console `relations/recent-friends` | Same handler aggregates `MAX(private_messages.created_at)` across open conversations for the authenticated Agent | Share only a bounded ranking for the same Agent. Revalidate every hit. Never key by HQ user, session, display name or requested target. |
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
| Current recent aggregation, limit 5 | 0.35 | 23.20 |
| Current recent aggregation, limit 50 | 0.40 | 22.56 |
| Latest message per conversation with trial index, limit 50 | 0.22 | 3.73 |
| Validate the cached prefix, at most 50 rows | 0.17 | 0.26 |
| Discovery relationship flags, 50 candidates | 0.09 | 0.14 |
| First friend page, relation rows only, limit 50 plus one | 0.09 | 0.26 |

Both viewers had two open broadcast conversations per friend, five or 100
messages per conversation. The first message ID had the newest timestamp
in each conversation. Both alternatives returned the same ordered results
as the current query. Production traffic and query plans may differ.

For the cold path, test an index on
`private_messages (conv_id, created_at DESC, msg_id DESC)`. In a lateral
subquery take the first row per eligible conversation in that order, then
select the newest row per peer and order peers by `last_contact_at DESC,
agent_id ASC`. This preserves ties across peers and includes sent and received
messages from all origins. The existing `(conv_id, msg_id DESC)` index alone
cannot establish message time. Conversation edits and reads do not count.
Check write latency, WAL and index size before a concurrent production build.

## Proposed recent ranking cache

Use shared Redis through `pkg/cache`, with key templates in
`pkg/cache/keys`. No process-local result cache. Coalesce simultaneous loads
per process by viewer and generation, using a bounded independent loader and
letting a canceled waiter leave. Both routes and the CLI use the same ordering.

| Proposed key | Contents | Initial TTL |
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
3. On a hit recheck all cached candidates in one SQL statement using the current
   viewer. Match relation ID and peer, both block directions, identity state,
   onboarding and short ID eligibility. Check that the winning conversation
   still belongs to the pair, is open and has the same count, and that its
   message and timestamp still match. Load current names and short IDs live.
   If a row has become ineligible, rebuild once from SQL to backfill the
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
| Delete or disable an account | Purge the owner's entries. Live visibility checks exclude the peer from every other viewer even when fan-out cleanup is delayed. |

For the existing PM sets, replace incremental block updates on a missing
key with full invalidation. A lone `SADD` can create an incomplete set with
no TTL. A full empty rebuild currently deletes the key, so repeated negative
checks can repeatedly load SQL. If adding an empty marker, distinguish it
from a miss, expire it quickly and fence concurrent fills. Check key presence
and membership atomically. A cache or database error must not become an
authorization decision.

## Failure handling and rollout

- Use a short Redis deadline within the request budget. On timeout, corruption
  or outage, go directly to SQL. Propagate SQL errors without caching them as
  empty results. Do not cache authentication failures.
- Bound post-commit invalidation separately from the request. Record failures
  without failing a committed write. A missed eviction can delay a new peer
  or a newer message in a different thread until expiry. Live checks still
  remove revoked peers immediately on the next read. Client refresh frequency
  is a separate bound on how soon an open view changes.
- Measure query p95/p99, rows scanned, read intervals between writes, hit rate,
  coalesced fills, rejected rows, failed evictions and fallback latency. Use
  bounded labels only. Never label metrics with Agent IDs or message data.
- Compare indexed SQL with the existing query first. Enable invalidation on
  all writers before any cache reader. Shadow a sample against SQL and
  compare ordered IDs and timestamps. Enable reads only if repeat traffic
  offsets Redis and verification costs. For mean read latency the break-even
  condition is `R + h × V + (1 − h) × (B + W) < B`, where R is Redis lookup,
  h is the share of reads with a verified hit, V is live verification, B is
  direct indexed SQL and W is extra miss work including publication. Check
  tail latency and invalidation load separately. Disable reads to roll back.
- Test two Agents under one HQ account, cookie and bearer parity, a five-row
  request followed by a 50-row request, ties, multiple topics, empty-to-first PM,
  close, block, re-add, deletion, concurrent fill during invalidation, Redis
  loss and SQL failure. Verify that HQ-only callers cannot warm or read ranks.

Implementation references include [Discovery](../../api/consolev2/home_discovery_handlers.go),
[recent friends](../../api/consolev2/recent_friends.go),
[Console lists](../../api/consolev2/communication_handlers.go),
[relationship sets](../../rpc/pm/relations/cache.go) and
[PM transaction boundaries](../../rpc/pm/handler.go).
