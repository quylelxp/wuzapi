# WhatsApp History Sync — Implementation Knowledge Base

> AI-assisted document based on our research / PoC session.  
> Can use it as reference, but not all information has been fully verified.

Distilled from hands-on implementation and testing (August 2026) using whatsmeow v0.0.0-20260630180629 as a companion device.

---

## 1. Device Registration & Configuration

**Desktop clients** get ~1 year of history; **web clients** get ~3 months.

Four configuration layers must be consistent. Key settings for max history sync:

```
QRClientType:                PairClientMacOS ("c")
UserAgent.Platform:          MACOS (24)
UserAgent.DeviceType:        DESKTOP (2)
WebInfo.WebSubPlatform:      APP_STORE (1)
WebdPayload.SupportsE2E*:    all true  ← primary may omit media if nil
DeviceProps.PlatformType:    DESKTOP (7)  ← determines ~1yr vs ~3mo
DeviceProps.RequireFullSync: true  ← without this, FULL phase may not be sent
HistorySyncConfig:
  FullSyncDaysLimit:         3650 (10yr for testing, whatsmeow default = nil)
  OnDemandReady:             true  ← critical for on-demand backfill
  CompleteOnDemandReady:     true  ← critical for multi-round on-demand
  RecentSyncDaysLimit:       90
  InitialSyncMaxMessagesPerChat: 1000 (whatsmeow default = nil)
```

### Consistency rules
1. `QRClientType` must match `UserAgent.Platform` — `PairClientMacOS` ↔ `MACOS`
2. `DeviceProps.PlatformType` must be `DESKTOP` to get ~1yr history
3. `WebSubPlatform` must match distribution — `APP_STORE` for macOS
4. `WebdPayload` E2E flags must be `true` or primary may omit media from history
5. `OnDemandReady` + `CompleteOnDemandReady` must both be `true` for on-demand backfill

> **Full reference:** See [DEVICE_CONFIG_REFERENCE.md](DEVICE_CONFIG_REFERENCE.md) for all proto fields, enum values, whatsmeow defaults vs overrides.

---

## 2. Passive Sync Flow

### Phases arrive in order after pairing:
```
PairSuccess → INITIAL_BOOTSTRAP → [INITIAL_STATUS_V3] → PUSH_NAME → [NON_BLOCKING_DATA] → RECENT → FULL
```

| Phase | Content |
|-------|---------|
| INITIAL_BOOTSTRAP | Conversation list + recent messages (small batch) |
| RECENT | Messages from last ~90 days |
| FULL | Messages up to `FullSyncDaysLimit` back |

### EndOfHistoryTransferType values:
| Value | Constant | Meaning |
|-------|----------|---------|
| 0 | COMPLETE_BUT_MORE_MESSAGES_REMAIN_ON_PRIMARY | More available via on-demand |
| 1 | COMPLETE_AND_NO_MORE_MESSAGE_REMAIN_ON_PRIMARY | Done — no more messages on primary |
| 2 | COMPLETE_ON_DEMAND_SYNC_BUT_MORE_MSG_REMAIN_ON_PRIMARY | On-demand chunk delivered, keep requesting |
| 3 | COMPLETE_ON_DEMAND_SYNC_WITH_MORE_MSG_ON_PRIMARY_BUT_NO_ACCESS | Messages exist but can't access (key retention expired) |

---

## 3. JID Types & LID Mapping

| Format | Example | Description |
|--------|---------|-------------|
| `@s.whatsapp.net` | `84967421035@s.whatsapp.net` | Phone-number JID |
| `@lid` | `249637055262822@lid` | Linked Identity (opaque, privacy-preserving) |
| `@g.us` | `120363212747440978@g.us` | Group JID |

### Critical facts:
- WhatsApp is migrating to LID as primary identifier — most conversations arrive as LID during sync
- **On-demand sync ONLY works with `@s.whatsapp.net` JIDs** — LID requests are silently ignored by the primary
- Mapping stored in `whatsmeow_lid_map` table, populated from HistorySync's `PhoneNumberToLIDMapping`
- Resolve with `Store.LIDs.GetPNForLID(ctx, lidJID)` — not all LIDs have mappings
- Groups (`@g.us`) typically complete during passive sync — no on-demand needed
- Check server type: `types.HiddenUserServer` ("lid"), `types.DefaultUserServer` ("s.whatsapp.net"), `types.GroupServer` ("g.us")

---

## 4. On-Demand History Sync

### Protocol: `PeerDataOperationRequestType = 3` (HISTORY_SYNC_ON_DEMAND)

### Flow:
1. Build request: `BuildHistorySyncRequest(messageInfo, count)`
2. Send as peer message: `SendMessage(ctx, Store.ID.ToNonAD(), msg, SendRequestExtra{Peer: true})`
3. Response arrives as `*events.HistorySync` with `SyncType = ON_DEMAND`

### Requirements (all must be met or request is silently dropped):

| Requirement | Detail |
|-------------|--------|
| Primary phone online | Must be connected to internet; battery optimization may delay |
| JID format | Must be `@s.whatsapp.net` — resolve LID first |
| Valid anchor message ID | Must be a real WhatsApp message ID the primary recognizes (see §5) |
| Correct `IsFromMe` flag | Must match the anchor message's actual sender direction (see §5) |
| Count | We use 500 per request |
| Worker pool pacing | 3 concurrent workers, each with send-one-wait-for-response (see §6) |

### Timestamp field:
- Protobuf field `OldestMsgTimestampMS` says "MS" but **uses seconds**
- whatsmeow confirms: `// Despite the field name saying "MS", this is actually supposed to contain seconds`

---

## 5. Anchor Message ID & IsFromMe

**The anchor message ID and its `IsFromMe` flag are the #1 cause of silent on-demand failures.**

### What the primary needs:
The on-demand request says "give me messages older than THIS message." The primary must be able to locate that message in its database using the combination of:
- **Message ID** (`GetKey().GetID()`)
- **IsFromMe** (`GetKey().GetFromMe()`)
- **Chat JID** (resolved to `@s.whatsapp.net`)
- **Timestamp** (`GetMessageTimestamp()`)

If any of these don't match what the primary has, the request is silently dropped.

### Storing the anchor correctly:
During HistorySync, we track the **oldest message** in each conversation and store:
- `oldest_synced_msg_id` — the message ID
- `oldest_synced_msg_ts` — the timestamp (unix seconds)
- `oldest_synced_msg_from_me` — the `GetKey().GetFromMe()` flag

The `IsFromMe` flag is stored per-conversation in `conversation_sync_status` and used directly in on-demand requests. This was a key fix — conversations where the oldest message was a system/peer message (not from us) failed silently when we hardcoded `IsFromMe: false`.

### What does NOT work as anchor:
- Messages that were part of the HistorySync blob but the primary doesn't recognize as valid anchors (some system message types)
- Incorrect `IsFromMe` flag — even if the message ID is valid

---

## 6. Backfill Architecture — Worker Pool

### Why not fire-and-forget:
Sending many on-demand requests back-to-back overwhelms the primary phone and causes silent drops. We tested 51 requests in 2 minutes → zero responses.

### Current implementation: 3-worker pool
1. Query incomplete conversations from `conversation_sync_status` (transfer_type IN 0, 2)
2. Filter: skip groups, skip broadcasts, skip conversations with no anchor, resolve LID → phone JID
3. Dispatch to a buffered channel consumed by 3 goroutine workers
4. Each worker: send request → wait 10s for response → if timeout → mark failed
5. Response arrives via `onDemandResponse` channel (buffered, capacity 64)
6. HistorySync handler signals the channel when ON_DEMAND response arrives
7. Workers drain stale channel entries before each send
8. 1s delay between jobs per worker
9. Outer loop re-queries after each pass; stops when no successful syncs in a pass

### Auto-start:
- On client startup: 30s delay then start backfill loop
- On pairing: 120s delay (wait for passive sync to deliver INITIAL_BOOTSTRAP → RECENT → FULL)

---

## 7. Conversation Name Resolution

Chat names are frequently missing from HistorySync proto. Resolution chain (tried in order):

1. `conv.GetName()` — proto field, often populated for groups
2. `conv.GetDisplayName()` — proto field, sometimes populated for 1:1 chats
3. **Contact store lookup** on the chat JID — `Store.Contacts.GetContact()` returns FullName → PushName → BusinessName → FirstName
4. **LID resolution**: for `@lid` JIDs, resolve to phone JID via `GetPNForLID()`, then look up the phone JID in the contact store
5. **Phone number fallback**: for `@s.whatsapp.net` JIDs or resolved LID JIDs, use `"+" + jid.User` as last resort

The UPSERT uses `COALESCE(EXCLUDED.chat_name, existing.chat_name)` so a name found in a later sync phase won't be overwritten by NULL.

---

## 8. Message Storage

### Content filter (currently disabled for PoC):
The content filter that selectively saves messages is commented out — we now save ALL messages from HistorySync to `message_history`, including system messages and unknown types. This ensures no messages are lost during PoC testing.

### Message types recognized:
`text`, `image`, `video`, `audio`, `document`, `sticker`, `location`, `contact`, `buttons_response`, `list_response`, `reaction`. Everything else → `messageType = "unknown"`.

### Timestamp must be actual message time:
- HistorySync: use `msg.Message.GetMessageTimestamp()` (unix seconds)
- Live messages: use `evt.Info.Timestamp`
- Outgoing: `time.Now()` is correct
- **Never use `time.Now()` for historical messages** — makes everything appear to arrive "just now"

### Timezone note:
Proto timestamps are UTC unix seconds. If Postgres session timezone differs, `EXTRACT(EPOCH FROM timestamp)` may return offset values. Store and compare in UTC consistently.

---

## 9. FULL_HISTORY_SYNC_ON_DEMAND (Type 6) — Dead End

- `PeerDataOperationRequestType = 6`
- Designed for **WhatsApp Business (SMB) coexistence** only
- Consumer accounts: primary silently ignores (no response, no error code)
- Response code `ERROR_REQUEST_ON_NON_SMB_PRIMARY (4)` exists but never actually returned — just silence
- whatsmeow has no builder — must construct protobuf manually
- **Verdict: unusable for consumer accounts**

---

## 10. Sync Strategy

### Phase 1: Passive Sync (automatic on pairing)
1. Register as Desktop with max sync config
2. Wait for INITIAL_BOOTSTRAP → RECENT → FULL
3. Track per-conversation in `conversation_sync_status`: transfer_type, oldest/newest message ID + timestamp + IsFromMe, sync phase
4. Resolve conversation name via the chain in §7
5. Mark `complete` when: transfer_type == 1 OR oldest message ≥ 3650 days old (configurable boundary)

### Phase 2: On-Demand Backfill (automatic, 30s/120s after connect/pair)
1. Query conversations with transfer_type IN (0, 2) and sync_phase NOT IN ('complete', 'failed')
2. Filter: skip groups/broadcasts, skip conversations with no anchor, resolve LID → phone JID
3. Dispatch to 3-worker pool, each worker sends one request at a time with 10s timeout
4. On response: HistorySync handler processes messages, updates sync status, signals worker
5. On timeout: mark conversation as `failed`
6. Re-query and repeat until no successful syncs in a pass

### What you CAN'T sync:
- Conversations where passive sync delivered no messages AND no valid anchor ID
- LID conversations with no phone-number mapping in `whatsmeow_lid_map`
- Messages beyond primary's key retention (transfer_type 3)

### Observed results (real account, ~242 conversations):
- 85 conversations fully synced (passive + on-demand)
- Groups (18) all completed during passive sync
- ~155 LID conversations needed LID→PN resolution
- 4 conversations failed: oldest message was a system message with no messages from us — fixed by storing correct `IsFromMe` flag
- Total: 2,500+ messages, history back to October 2019

---

## 11. Database Schema (Postgres only)

### conversation_sync_status
```sql
CREATE TABLE conversation_sync_status (
    user_id TEXT NOT NULL,
    chat_jid TEXT NOT NULL,
    chat_name TEXT,
    end_of_history_transfer_type INTEGER DEFAULT 0,
    oldest_synced_msg_id TEXT,
    oldest_synced_msg_ts BIGINT,
    oldest_synced_msg_from_me BOOLEAN DEFAULT FALSE,
    newest_synced_msg_id TEXT,
    newest_synced_msg_ts BIGINT,
    sync_phase TEXT DEFAULT 'pending',   -- pending/bootstrap/recent/full/on_demand/complete/failed
    last_sync_at TIMESTAMP,
    created_at TIMESTAMP DEFAULT NOW(),
    updated_at TIMESTAMP DEFAULT NOW(),
    PRIMARY KEY (user_id, chat_jid)
);
```

### Key UPSERT behavior:
- `oldest_synced_msg_id/ts/from_me`: only updated when the incoming message is OLDER than what's stored
- `newest_synced_msg_id/ts`: only updated when the incoming message is NEWER
- `chat_name`: COALESCE — non-NULL incoming value overwrites, NULL preserves existing
- `end_of_history_transfer_type`: always overwritten to latest value

---

## 12. Key whatsmeow APIs

```go
// Build on-demand request
msg := client.BuildHistorySyncRequest(msgInfo, 500)

// Send as peer message
client.SendMessage(ctx, client.Store.ID.ToNonAD(), msg, whatsmeow.SendRequestExtra{Peer: true})

// Resolve LID → phone JID
pnJID, err := client.Store.LIDs.GetPNForLID(ctx, lidJID)

// Look up contact name
contactInfo, err := client.Store.Contacts.GetContact(ctx, jid)
// contactInfo.FullName, .PushName, .BusinessName, .FirstName

// HistorySync proto accessors
evt.Data.GetSyncType()                    // INITIAL_BOOTSTRAP, RECENT, FULL, ON_DEMAND
conv.GetEndOfHistoryTransferType()        // 0-3
conv.GetName()                            // conversation name (often populated for groups)
conv.GetDisplayName()                     // display name (sometimes populated for 1:1)
msg.Message.GetKey().GetID()              // WhatsApp message ID
msg.Message.GetKey().GetFromMe()          // sender direction flag
msg.Message.GetMessageTimestamp()         // unix seconds
```

---

## 13. Debugging — Failure Modes

| Symptom | Cause | Fix |
|---------|-------|-----|
| Request acked + peer_msg receipt but no HistorySync response | LID JID used in request | Resolve LID → PN via `GetPNForLID` before sending |
| Request acked but no response (phone JID) | Invalid anchor message ID | Verify anchor exists in proto messages for that conversation |
| Request acked but no response (valid anchor) | `IsFromMe` flag incorrect | Store and use `GetKey().GetFromMe()` from the proto, not hardcoded |
| Request acked but no response (all correct) | Primary phone offline/sleeping | Ensure phone is online and awake |
| Many requests, zero responses | Fire-and-forget pattern | Use worker pool with send-one-wait-for-response |
| Messages saved with wrong timestamp | Using `time.Now()` for historical messages | Use proto `GetMessageTimestamp()` (unix seconds) |
| Conversation has proto msg IDs but 0 rows in message_history | Content filter dropped messages | Currently disabled — saving all messages |
| FULL_HISTORY_SYNC_ON_DEMAND (type 6) silent | Consumer account | Use per-chat on-demand (type 3) instead |
| `chat_name` NULL despite contact having a name on primary | Proto `GetName()`/`GetDisplayName()` both empty | Use contact store fallback + LID resolution + phone number |
| 4 conversations failed with system messages only | `IsFromMe` hardcoded to `false` but actual value differs | Store `oldest_synced_msg_from_me` from proto during sync |

---

## 14. API Endpoints

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/session/syncconvo?jid=...&count=50` | Trigger on-demand sync for a single conversation. Uses anchor from `conversation_sync_status`. |
| GET | `/session/fullhistorysync` | Send FULL_HISTORY_SYNC_ON_DEMAND (type 6) request. Dead end for consumer accounts. |
