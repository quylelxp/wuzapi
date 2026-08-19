# PoC Report: WhatsApp History Sync V2

> Data derived from `conversation_sync_status`, `message_history`, and `sync_phase_log` tables.  
> Test date: 2026-08-19.

### Terminal state definitions

A conversation is **terminal** (no further action possible) when any of:

| Condition | Meaning |
|-----------|---------|
| `sync_phase = 'complete'` | All messages synced successfully |
| `end_of_history_transfer_type = 3` (NO_ACCESS) | Primary's key retention expired — messages permanently inaccessible |
| `failure_reason = 'lid_unresolvable'` | No phone-number mapping — participant likely deleted WhatsApp |

The only **non-terminal failure** is `timeout` — retryable if the primary was temporarily offline.

### How message counts are tracked

Three independent data sources, each counting at a different layer:

| Source | What it counts | Includes duplicates? |
|--------|---------------|---------------------|
| `sync_phase_log.message_count` | Save attempts per HistorySync event (`ON CONFLICT DO NOTHING` doesn't error, so duplicates are counted) | **Yes** — inflated |
| `conversation_sync_status.passive/ondemand_message_count` | Proto messages per conversation from `len(conv.Messages)` | **Yes** — counts proto entries before dedup |
| `message_history` (actual rows) | Unique messages in DB after `ON CONFLICT DO NOTHING` dedup | **No** — ground truth |

**Use `message_history` counts as the source of truth.** The counters from `sync_phase_log` and `conversation_sync_status` are useful for understanding protocol behavior (how much the primary sends) but overcount due to cross-phase message overlap.

---

## User A — `a2fc7fb4d5944361f391abe81aa6f325`

### Overview

| Metric | Value |
|--------|-------|
| Total conversations | 159 |
| Terminal | 159 (100%) |
| — completed (transfer_type=1) | 159 |
| — no access (transfer_type=3) | 0 |
| — lid unresolvable | 0 (1 had the flag but recovered via passive sync) |
| Total messages in DB | 44,958 |
| Message date range | 2025-12-03 → 2026-08-19 (259 days) |
| Total wall-clock time | **3.7 minutes** |

### Conversations by type and outcome

| Chat type | Total | Terminal | Used on-demand | Transient failures (recovered) |
|-----------|-------|---------|----------------|-------------------------------|
| 1:1 | 21 | 21 (100%) | 19 (90%) | 8 (7 timeout + 1 lid, all recovered) |
| Group | 138 | 138 (100%) | 0 | 0 |

### Messages by source

| Source | Proto events (counter) | Unique in DB | Dedup rate |
|--------|----------------------|-------------|------------|
| bootstrap | — | 179 | — |
| recent | — | 44,122 | — |
| full | — | 366 | — |
| on_demand | — | 291 | — |
| **Total proto received** | **92,019** | — | — |
| **Total saved (unique)** | — | **44,958** | **51%** |

51% dedup rate: the primary re-delivers messages across overlapping phases (bootstrap→recent→full). High-volume accounts see more overlap.

### Phase timing

| Phase | Events | Wall clock | Notes |
|-------|--------|------------|-------|
| bootstrap | 2 | ~2.0 min | Conversation list + initial messages |
| recent | 22 | ~3.3 min | Bulk of messages (44K unique) |
| full | 2 | ~2.7 min | Older messages beyond 90 days |
| on_demand_backfill | 6 passes | ~1.5 min | Worker pool dispatches |
| on_demand (responses) | 30 | ~1.5 min | 291 unique messages added |

Phases overlap — recent starts during bootstrap, full during recent, on-demand after passive completes.

### On-demand sync performance

| Metric | Value |
|--------|-------|
| Conversations needing on-demand | 19 of 21 1:1 chats (90%) |
| Total on-demand requests sent | 30 |
| Unique messages added by on-demand | 291 |
| Avg requests per conversation | 1.6 |
| Max requests for one conversation | 5 |
| Avg duration per conversation | ~14 sec |

### Passive sync timing per conversation

| Chat type | Count | Avg | Min | Max |
|-----------|-------|-----|-----|-----|
| 1:1 | 21 | 32.7 sec | 9.1 sec | 83.8 sec |
| Group | 138 | 50.9 sec | 9.1 sec | 84.2 sec |

### LID resolution

| Status | Count | % |
|--------|-------|---|
| Phone JID (no resolution needed) | 139 | 87.4% |
| LID JID (resolved) | 20 | 12.6% |

---

## User B — `7b154247e96ebcb7e44443b9a1522ec0`

### Overview

| Metric | Value |
|--------|-------|
| Total conversations | 248 |
| Terminal | 247 (99.6%) |
| — completed (transfer_type=1) | 175 |
| — no access (transfer_type=3) | 57 (key retention expired) |
| — lid unresolvable | 15 (participant likely deleted WhatsApp) |
| Non-terminal (retryable timeout) | 1 |
| Total messages in DB | 3,630 |
| Message date range | 2019-11-13 → 2026-08-19 (**2,471 days / ~6.8 years**) |
| Total wall-clock time | **4.2 minutes** |

### Conversations by type and outcome

| Chat type | Total | Terminal | Breakdown |
|-----------|-------|---------|-----------|
| 1:1 | 230 | 229 (99.6%) | 157 completed + 57 no_access + 15 lid_unresolvable |
| Group | 18 | 18 (100%) | All completed via passive sync |

### Messages by source

| Source | Proto events (counter) | Unique in DB | Dedup rate |
|--------|----------------------|-------------|------------|
| bootstrap | — | 59 | — |
| recent | — | 513 | — |
| full | — | 3,058 | — |
| on_demand | — | 0 | — |
| **Total proto received** | **3,685** | — | — |
| **Total saved (unique)** | — | **3,630** | **1.5%** |

1.5% dedup rate — low-volume account with minimal cross-phase overlap. On-demand delivered 8 proto messages (per counter) but all were duplicates already saved during passive sync — 0 unique additions.

### Phase timing

| Phase | Events | Wall clock | Notes |
|-------|--------|------------|-------|
| bootstrap | 1 | <1 sec | 59 messages |
| recent | 1 | <1 sec | 513 unique messages |
| full | 1 | ~1.4 sec | 3,058 unique messages — bulk of the data |
| on_demand_backfill | 2 passes | ~3.4 min | 170 requests across 169 conversations |
| on_demand (responses) | 169 | ~3.1 min | Confirmed completion status, 0 unique new messages |

Passive sync was very fast (<3 sec). On-demand was the bottleneck — not for fetching messages, but for confirming terminal state (DONE or NO_ACCESS) per conversation.

### On-demand sync performance

| Metric | Value |
|--------|-------|
| Conversations needing on-demand | 169 of 230 1:1 chats (73%) |
| Total on-demand requests sent | 170 |
| Unique messages added by on-demand | 0 (all 8 proto messages were duplicates) |
| Avg requests per conversation | 1.0 |
| Avg duration per conversation | 3.0 sec |

### Passive sync timing per conversation

| Chat type | Count | Avg | Min | Max |
|-----------|-------|-----|-----|-----|
| 1:1 | 214 | 114.4 sec | 1.8 sec | 232.2 sec |
| Group | 16 | 4.3 sec | 1.8 sec | 5.2 sec |

1:1 avg is high because it includes on-demand backfill time before being marked terminal.

### LID resolution

| Status | Count | % |
|--------|-------|---|
| Phone JID (no resolution needed) | 84 | 33.9% |
| LID JID (resolved) | 164 | 66.1% |

### Terminal reason breakdown (non-completed)

| Reason | Count | Notes |
|--------|-------|-------|
| NO_ACCESS (transfer_type=3) | 57 | Key retention expired. Permanently inaccessible. |
| `lid_unresolvable` | 15 | Participant likely deleted WhatsApp. |
| `timeout` (non-terminal) | 1 | Retryable. |

---

## Conclusion — Insights from Both Users

### Terminal state summary

| Metric | User A | User B |
|--------|--------|--------|
| Total conversations | 159 | 248 |
| Terminal (all reasons) | **159 (100%)** | **247 (99.6%)** |
| — Completed | 159 | 175 (70.6%) |
| — No access (key retention) | 0 | 57 (23.0%) |
| — LID unresolvable (deleted) | 0 | 15 (6.0%) |
| Non-terminal | 0 | 1 |

**Both users reached 99%+ terminal state.** User B's older account (6.8yr) has 23% key retention + 6% deleted contacts — WhatsApp platform limitations, not sync failures.

### Passive sync vs on-demand

| Metric | User A | User B |
|--------|--------|--------|
| Groups needing on-demand | 0% | 0% |
| 1:1 chats needing on-demand | 90% | 73% |
| Unique messages from on-demand | 291 | 0 |

**Groups always complete via passive sync.** On-demand is essential for 1:1 chats — even when it adds zero new messages (User B), it's needed to confirm terminal state.

### Message volume and dedup

| Metric | User A | User B |
|--------|--------|--------|
| Proto messages received | 92,019 | 3,685 |
| Unique messages in DB | 44,958 | 3,630 |
| Dedup rate | 51% | 1.5% |

High-volume accounts see ~50% duplicate messages across phases. Low-volume accounts see almost none.

### LID resolution

| Metric | User A | User B |
|--------|--------|--------|
| LID conversations | 12.6% | 66.1% |
| Unresolvable (terminal) | 0 | 15 |

Varies significantly by account. Unresolvable LIDs = deleted contacts.

### Key retention

| Metric | User A | User B |
|--------|--------|--------|
| NO_ACCESS conversations | 0 | 57 (23%) |

Affects older accounts only. Messages beyond key retention are permanently inaccessible.

### Performance

| Metric | User A | User B |
|--------|--------|--------|
| Total wall clock | 3.7 min | 4.2 min |
| Conversations per minute | 43 | 59 |

Both under 5 minutes. Production-viable.
