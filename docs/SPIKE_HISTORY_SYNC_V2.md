# Spike: WhatsApp History Sync V2 (HS2)

> **Date:** August 2026  
> **Author:** Quy Le  
> **Status:** Spike Complete — PoC Verified  
> **Service:** lxp-whatsapp-archived-gateway

---

## 1. Current Situation & Problems (HS1)

The current gateway (`HS1`) registers as a WhatsApp secondary device via whatsmeow and relies on passive history sync only — it waits for the primary phone to push messages during the linking phase.

### Known problems

| Problem | Impact | Frequency |
|---------|--------|-----------|
| **Missing messages after full sync** | Conversations appear incomplete — messages that exist on the primary are absent in our system | Common across most PNs |
| **Full sync not triggered for some PNs** | Only RECENT phase (~90 days) completes; FULL phase never arrives — history beyond 90 days is lost | Intermittent, PN-dependent |
| **No recovery mechanism** | Once passive sync ends, there is no way to fetch missed messages — requires re-pairing the device | Always |
| **Device config may be suboptimal** | Missing capability flags (`WebdPayload`, `RequireFullSync`) can cause the primary to silently skip content types or phases | Likely contributing to above issues |

### Root cause

HS1 treats passive sync as the **only** sync mechanism. In reality, WhatsApp's passive sync is best-effort and phase-dependent — it does not guarantee all messages are delivered. The protocol provides on-demand sync as the intended completion mechanism, which HS1 does not implement.

---

## 2. What We Learned

### 2.1 History sync is multi-phase, not a single event

```
Pairing → INITIAL_BOOTSTRAP → INITIAL_STATUS_V3 → PUSH_NAME → NON_BLOCKING_DATA → RECENT (last ~90 days) → FULL (up to ~365 days)
```

Each phase delivers a subset of messages. The primary decides how much to send based on the companion device's declared configuration. **No single phase delivers everything.**

Each conversation in the sync payload carries a completion flag (`EndOfHistoryTransferType`):

| Value | Enum | Meaning |
|-------|---------|---------|
| 0 | COMPLETE_BUT_MORE_MESSAGES_REMAIN_ON_PRIMARY | More messages exist on primary — fetch via on-demand |
| 1 | COMPLETE_AND_NO_MORE_MESSAGE_REMAIN_ON_PRIMARY | All messages delivered — done |
| 2 | COMPLETE_ON_DEMAND_SYNC_BUT_MORE_MSG_REMAIN_ON_PRIMARY | On-demand chunk delivered — keep requesting |
| 3 | COMPLETE_ON_DEMAND_SYNC_WITH_MORE_MSG_ON_PRIMARY_BUT_NO_ACCESS | Messages exist but can't access (key retention expired) |

**HS1 ignores this flag.** It never requests the remaining messages (value 0), which is why conversations are frequently incomplete.

### 2.2 Device configuration flags affect what gets synced

Device capabilities are declared at **pairing time** and cannot be changed without re-pairing. Getting the config right before the first connection is critical.

#### HS1 vs HS2 config comparison

| Config | HS1 (current) | HS2 (PoC) | Impact |
|--------|--------------|-----------|--------|
| `UserAgent.Platform` | `WEB` (default) | `MACOS` | WEB = ~3mo history. MACOS = ~1yr. HS1's biggest gap. |
| `QRClientType` | Inferred → `"9"` (web) | `"c"` (macOS) | Inferred from Platform. HS1 pairs as web browser, not desktop. |
| `WebInfo.WebSubPlatform` | `WEB_BROWSER` (default) | `APP_STORE` | Mismatches PlatformType=DESKTOP in HS1. |
| `WebdPayload.SupportsE2E*` | All `nil` (default) | All `true` | nil = primary may silently omit media from sync. |
| `DeviceProps.PlatformType` | `DESKTOP` ✓ | `DESKTOP` ✓ | Both correct. |
| `RequireFullSync` | `true` ✓ | `true` ✓ | Both correct. |
| `FullSyncDaysLimit` | `365` ✓ | `3650` (testing) | HS1 correct for production. |
| `OnDemandReady` | `nil` (default) | `true` | Required for on-demand backfill. HS1 can't do on-demand. |
| `CompleteOnDemandReady` | `nil` (default) | `true` | Required for multi-round on-demand. |
| `SupportAddOnHistorySyncMigration` | `nil` (default) | `true` | May miss additional historical data. |
| Content support flags | `nil` (default) | All `true` | Call logs, reactions, polls, group history, etc. |

**HS1 has an identity mismatch:** `DeviceProps` says "desktop" (sent once at pairing) but `BaseClientPayload` says "web browser" (sent on every connection). This may explain why full sync is unreliable — the server sees conflicting signals and may fall back to web-tier behavior.

> Full config reference: [DEVICE_CONFIG_REFERENCE.md](DEVICE_CONFIG_REFERENCE.md)

### 2.3 On-demand sync fills the gaps — but has constraints

After passive sync completes, we can request older messages per conversation using on-demand sync (`PeerDataOperationRequestType = 3`).

**Requirements:**

- Primary phone must be online. Platform difference:
  - Android: Can trigger on-demand sync in background, even when device screen is currently off. 
    I think the only requirement is phone connected to the Internet, not on battery saver mode and Whatsapp app is allowed to be run in background.
  - iOS: Cannot trigger on-demand sync in background. Phone screen must be on and Whatsapp app must be on foreground. Try to trigger on-demand sync while phone is locked cause the notification below to be shown.

- Request must use JID for chat conversation ( `@s.whatsapp.net`  or `@g.us` format) — LID JIDs are silently ignored: Requires LID to phone number resolution.
- Each request needs a valid anchor message ID (oldest message in convo) and correct IsFromMe flag from the conversation.
- Requests must be paced — fire-and-forget causes silent drops
- The recommended limit is sequential 50 messages per request, but we've tested with 500 messages per request, concurrent 3 and still no problem. May have better strategy depends on the primary device so we can sync faster while still maintaining the reliability.

> Detail: [HISTORY_SYNC_KNOWLEDGE.md](HISTORY_SYNC_KNOWLEDGE.md) §4-§6

---

## 3. PoC Results

Tested with 2 WhatsApp accounts (Android primaries), synced via whatsmeow companion device registered as macOS Desktop. PoC code on branch `feat/history-sync-backfill` (wuzapi fork).

### Summary across both test users

A conversation is **terminal** when: synced fully (transfer_type=1), OR key retention expired on primary (transfer_type=3, NO_ACCESS), OR contact is unreachable (LID unresolvable — participant likely deleted WhatsApp). Only `timeout` is retryable.

| Metric | User A | User B |
|--------|--------|--------|
| Conversations | 159 | 248 |
| Terminal (all reasons) | **159 (100%)** | **247 (99.6%)** |
| — Completed (synced fully) | 159 | 175 (70.6%) |
| — No access (key retention expired) | 0 | 57 (23.0%) |
| — LID unresolvable (deleted account) | 0 | 15 (6.0%) |
| Non-terminal (retryable timeout) | 0 | 1 |
| Unique messages saved to DB | 44,958 | 3,630 |
| — from passive sync (bootstrap + recent + full) | 44,667 | 3,630 |
| — from on-demand sync | 291 | 0 (8 proto msgs, all dedup'd) |
| Proto events received (incl. duplicates) | 92,019 | 3,685 |
| Cross-phase dedup rate | 51% | 1.5% |
| History depth | 259 days | 2,471 days (6.8 years) |
| Groups needing on-demand | 0% | 0% |
| 1:1 chats needing on-demand | 90% | 73% |
| LID conversations | 12.6% | 66.1% |
| Wall-clock time | 3.7 min | 4.2 min |

### Key findings

1. **Both users reached 99%+ terminal state.** The difference is composition: User A's convos mostly completed with all messages. User B's older account had 23% hit key retention limits and 6% had deleted contacts — both are WhatsApp platform limitations, not sync failures. There's one timeout case but with proper retry mechanism, this can be addressed too, which bring 100% conversations can be on-demand synced correctly.
2. **Passive sync alone is insufficient for 1:1 chats** — 73-90% of 1:1 conversations needed on-demand. Groups always completed via passive sync.
3. **On-demand sync works and is fast** — From multiple tests, there are 0-5% messages got recovered from on-demand sync which missed during the passive sync, especially on convos with many messages. Both users completed full sync in under 5 minutes, avg 1.0-1.6 on-demand requests per conversation. This was done with concurrent=3, maxMessagePerRequest=500.
5. **LID resolution rate varies wildly** — 12.6% for User A vs 66.1% for User B. Unresolvable LIDs may represent deleted contacts / accounts, which correctly treated as un-capture-able case.
6. **Key retention (transfer_type=3) affects older accounts** — User B had 57 conversations (23%) where messages are permanently inaccessible. WhatsApp platform limitation. On quick check, these conversations already has all messages synced though, so we can look further into this case or mark this as sync succeed case.
7. **Performance is production-viable** — 43-59 conversations/minute. Under 5 minutes for accounts with 250 conversations.

> **Full report with per-user breakdowns:** [POC_REPORT.md](POC_REPORT.md)

---

## 4. Solution Design

> Read this section#4 as flow idea only, so we can based on that to design the user flow first.  
> Once the user flow is confirmed, then we can go back to design the solution and answer the question if we need a completely new HS2 solution or we can rely on part of HS1 and adding the missing ones.
> From my PoV, current async flow (MinIO+Kafka) in HS1 is not fast / responsive enough for on-demand sync which will receive many HistorySync messages, not just some as in passive sync.

### 4.1. Incorporate HS2 to gateway

#### Architecture comparison

```
HS1 (current):
  whatsmeow → passive sync → MinIO (blob) → Kafka → downstream processing

HS2 (proposed):
  whatsmeow → passive sync + on-demand backfill → Postgres (direct) → downstream processing
```

#### Key conflicts and decisions

| Aspect | HS1 | HS2 | Resolution |
|--------|-----|-----|------------|
| **Sync completeness** | Passive only | Passive + on-demand | HS2 adds on-demand backfill phase |
| **Storage** | MinIO blob + Kafka pipeline | whatsmeow Postgres directly | HS2 can use the same Postgres whatsmeow already writes to |
| **Message flow** | Async via Kafka | Direct DB writes during sync | Simplifies architecture but changes integration pattern |
| **Conversation tracking** | None | `conversation_sync_status` table | New table tracks per-conversation sync progress |
| **Device config** | Likely suboptimal | Optimized with all capability flags | Must re-pair to apply new config |
| **Recovery** | Re-pair only | On-demand backfill for incomplete conversations | Can recover without re-pairing |

#### Verdict

HS2 is a **breaking architectural change**, not an incremental improvement on HS1. The sync mechanism, storage pattern, and message flow are fundamentally different. Recommend building HS2 as a new version of the gateway rather than retrofitting HS1.

---

### 4.2. Solution Design

#### 4.2.1 Linking Phase (UI)

```mermaid
sequenceDiagram
    participant U as User
    participant UI as Our UI
    participant GW as Gateway (HS2)
    participant WA as WhatsApp Primary

    U->>UI: Start linking
    UI->>GW: Create session
    GW->>UI: QR code
    U->>WA: Scan QR
    WA->>GW: PairSuccess

    Note over GW,WA: Passive sync begins automatically

    GW->>UI: Phase: INITIAL_BOOTSTRAP (conversation list)
    GW->>UI: Phase: RECENT (last 90 days)
    GW->>UI: Phase: FULL (up to 1yr+)

    UI->>U: Show progress: X/Y conversations complete

    Note over U,UI: User can exit after FULL phase completes

    alt User exits early
        U->>UI: Done for now
        UI->>U: ✓ Passive sync complete. On-demand sync available later.
    else User continues
        U->>UI: Start on-demand sync
        Note over GW,WA: See §5.2
    end
```

**Key UX points:**
- Show real-time progress: conversations synced / total, messages count
- After FULL phase completes → show summary + option to continue or exit
- Make it clear: "X conversations have older messages available via on-demand sync"

#### 4.2.2 On-Demand Sync Phase (UI)

```mermaid
sequenceDiagram
    participant U as User
    participant UI as Our UI
    participant GW as Gateway (HS2)
    participant WA as WhatsApp Primary

    U->>UI: Start on-demand sync

    alt Android primary
        UI->>U: Keep your phone connected to internet
        GW->>WA: On-demand requests (automatic, background)
    else iOS primary
        UI->>U: Open WhatsApp on your iPhone and keep screen on
        U->>WA: Opens WhatsApp app
        U->>UI: Ready
        GW->>WA: On-demand requests (user-triggered)
    end

    loop Per conversation (3 workers)
        GW->>WA: Request older messages (anchor + IsFromMe)
        WA->>GW: Message batch
        GW->>UI: Update progress
    end

    GW->>UI: All conversations reached terminal state
    UI->>U: ✓ Sync complete. X conversations synced, Y failed.
```

#### 4.2.3 Backend Flow

```mermaid
stateDiagram-v2
    [*] --> Pairing: User scans QR
    Pairing --> PassiveSync: PairSuccess

    PassiveSync --> PassiveComplete: FULL phase done

    PassiveComplete --> WaitForUser: iOS primary
    PassiveComplete --> AutoBackfill: Android primary

    WaitForUser --> OnDemandSync: User triggers
    AutoBackfill --> OnDemandSync: Automatic

    OnDemandSync --> SyncComplete: All convos at terminal state
    OnDemandSync --> SyncComplete: No more successful syncs

    SyncComplete --> [*]: Report results

    state PassiveSync {
        INITIAL_BOOTSTRAP --> RECENT
        RECENT --> FULL
    }

    state OnDemandSync {
        QueryIncomplete --> DispatchWorkers
        DispatchWorkers --> ProcessResponses
        ProcessResponses --> QueryIncomplete: More incomplete convos
    }
```

**Backend rules:**
1. **Only start on-demand after passive sync (FULL phase) completes** — on-demand during passive sync wastes effort and introduce conflicts
2. **Android primary**: run on-demand backfill automatically in background after passive sync
3. **iOS primary**: only run automatically during registration, should stop as soon as no respond from primary — wait for user to trigger, as iOS requires WhatsApp app to be open and screen on
4. **Terminal states per conversation**: transfer_type = 1 (done), 3 (no access), or marked failed (anchor exhausted)
5. **Resumable**: on-demand sync can be paused and resumed — progress is persisted in `conversation_sync_status`

#### 4.2.4 Sync Status Reporting

Each conversation should be visible to the user/operator with its status:

| Status | Meaning | Action |
|--------|---------|--------|
| `complete` | All messages synced | None |
| `bootstrap` / `recent` / `full` | Passive sync in progress | Wait |
| `pending` | Awaiting on-demand sync | Trigger on-demand (if primary online) |
| `on_demand` | On-demand sync in progress | Wait |
| `failed` | Anchor exhausted or LID unresolvable | Manual investigation |

---

## 5. Noted Cases

| Case | Status | Detail |
|------|--------|--------|
| **iOS on-demand requires screen-on + app open** | Verified via testing | User must actively keep WhatsApp open during on-demand phase. Cannot be automated. |
| **LID conversations with no phone-number mapping** | Include in final report. Document as acceptable | Some LIDs have no entry in `whatsmeow_lid_map`, which could be the case of old conversation where participant has deleted their Whatsapp account.  <br />These conversations cannot be synced via on-demand. Percentage varies by account. |
| **System-only conversations (no real messages)** | Include in final report. Document as acceptable | Conversations with only system messages may have anchors the primary doesn't recognize. |
| **Primary key retention limit** | Unverified | transfer_type=3 indicates the primary can't access older messages (key retention expired).  <br />It's weird but from all conversations reached this state I've checked so far, all messages has been synced correctly. |
| **WebdPayload impact on media sync** | Unverified | We set all E2E flags to `true` but haven't A/B tested whether `nil` actually causes media omission. The behavior is inferred from proto design. |
| **Multiple concurrent on-demand workers** | Verified works with 3 | Haven't tested higher concurrency. Unclear if the primary has a rate limit. This can impact greatly to the sync speed. |
| **FULL_HISTORY_SYNC_ON_DEMAND (type 6)** | Dead end | Only works for WhatsApp Business (SMB) accounts. Consumer accounts silently ignore. |
| **Max sync depth** | Verified ~7 years | PoC reached October 2019 messages. Upper bound likely depends on primary's key retention, not our config. |

---

## 6. References

| Document | Description |
|----------|-------------|
| [HISTORY_SYNC_KNOWLEDGE.md](HISTORY_SYNC_KNOWLEDGE.md) | Full technical knowledge base — sync phases, JID types, on-demand protocol, anchor IDs, worker pool, failure modes |
| [DEVICE_CONFIG_REFERENCE.md](DEVICE_CONFIG_REFERENCE.md) | Complete device configuration reference — all proto fields, enum values, whatsmeow defaults, recommended values |
| whatsmeow source | `go.mau.fi/whatsmeow@v0.0.0-20260630180629-b572e5bcb92b` — proto definitions in `proto/waCompanionReg/`, `proto/waWa6/`, `proto/waHistorySync/`; client payload defaults in `store/clientpayload.go` |
| PoC branch | `feat/history-sync-backfill` on wuzapi fork — working implementation of passive sync + on-demand backfill with worker pool |
