# WhatsApp Companion Device — Configuration Reference

> AI-assisted document based on our research / PoC session.    
> Can use it as reference, but not all information has been fully verified.

All configuration properties for registering a whatsmeow secondary device with WhatsApp servers.
Our goal: link as a **macOS Desktop** companion to sync **ALL messages** from the primary device.

Source: whatsmeow v0.0.0-20260630180629, verified through testing (August 2026).

---

## 1. QR Pairing Client Type

Set via `client.QRClientType`. Embedded in the QR code the primary phone scans. Tells the primary what kind of device is linking.

| Config | Purpose | Our Value | Notes |
|--------|---------|-----------|-------|
| `QRClientType` | Identifies the linking device type to the primary phone during QR scan | `PairClientMacOS` (`"c"`) | Desktop types (`"c"` macOS, `"7"` Electron) get ~1yr history. Browser types (`"1"` Chrome, etc.) get ~3mo. If not set, whatsmeow infers from `DeviceProps.PlatformType` → `UserAgent.Platform`. |

### All QRClientType values

| Value | Constant | Device type |
|-------|----------|-------------|
| `"0"` | `PairClientUnknown` | Fallback / unknown |
| `"1"` | `PairClientChrome` | Chrome browser |
| `"2"` | `PairClientEdge` | Edge browser |
| `"3"` | `PairClientFirefox` | Firefox browser |
| `"4"` | `PairClientIE` | Internet Explorer |
| `"5"` | `PairClientOpera` | Opera browser |
| `"6"` | `PairClientSafari` | Safari browser |
| `"7"` | `PairClientElectron` | Electron desktop (Windows/Linux WA Desktop) |
| `"8"` | `PairClientUWP` | Windows UWP app |
| `"9"` | `PairClientOtherWebClient` | Other web client |
| `"c"` | `PairClientMacOS` | macOS Desktop app |
| `"e"` | `PairClientAndroid` | Android companion device |

---

## 2. BaseClientPayload — Connection Identity

Set via `store.BaseClientPayload`. Sent on every connection to identify us to the WhatsApp server.

### 2a. UserAgent — who we claim to be

| Config | Purpose | Our Value | Notes |
|--------|---------|-----------|-------|
| `Platform` | OS platform identity. **Determines history sync depth.** | `MACOS` (24) | `MACOS`/`WINDOWS` = ~1yr history. `WEB` = ~3mo. Must match `QRClientType`. |
| `AppVersion` | WhatsApp protocol version we speak | `store.GetWAVersion()` | whatsmeow tracks this. Never hardcode — protocol changes break things. |
| `Mcc` | Mobile Country Code | `"000"` | Desktop clients send `"000"`. Only mobile sends real MCC. |
| `Mnc` | Mobile Network Code | `"000"` | Same as Mcc. |
| `OsVersion` | OS version string | `"26.4.1"` | macOS version. Cosmetic but should be plausible. Hardcoded for PoC. |
| `Manufacturer` | Device manufacturer | `"Apple"` | Must be plausible for the Platform. |
| `Device` | Device name | `"macOS"` | Shown in some server logs. |
| `OsBuildNumber` | OS build identifier | `"25E253"` | macOS build number. Hardcoded for PoC. |
| `ReleaseChannel` | App release channel | `RELEASE` (0) | Always `RELEASE` for production. Other values: `BETA`, `ALPHA`, `DEBUG`. |
| `LocaleLanguageIso6391` | Language code | `"en"` | |
| `LocaleCountryIso31661Alpha2` | Country code | `"US"` | |
| `DeviceType` | Form factor of the device | `DESKTOP` (2) | Must match PlatformType. Values: `PHONE`(0), `TABLET`(1), `DESKTOP`(2), `WEARABLE`(3), `VR`(4). |
| `DistributionChannel` | How the app was installed | `APPSTORE` (0) | macOS = `APPSTORE`. Windows direct download = `WEBSITE`. Values: `APPSTORE`(0), `WEBSITE`(1), `TESTFLIGHT`(2), `INTERNAL`(3). |
| `PhoneID` | Phone hardware identifier | `nil` | Not applicable for desktop. Mobile-only. |
| `DeviceBoard` | Hardware board name | `nil` | Not applicable for desktop. Mobile-only. |
| `DeviceExpID` | Experiment group identifier | `nil` | Used for A/B testing. Safe to omit. |
| `DeviceModelType` | Device model string | `nil` | Not applicable for desktop. |

### 2b. WebInfo — capability declaration

| Config | Purpose | Our Value | Notes |
|--------|---------|-----------|-------|
| `WebSubPlatform` | Distribution sub-platform. Server uses this to identify the app variant. | `APP_STORE` (1) | Must match Platform + distribution. Values: `WEB_BROWSER`(0), `APP_STORE`(1) macOS, `WIN_STORE`(2), `DARWIN`(3) macOS native, `WIN_HYBRID`(5) Windows. |
| `RefToken` | QR refresh token | `nil` | Managed by whatsmeow internally. Do not set. |
| `Version` | Web client version | `nil` | Managed by whatsmeow internally. Do not set. |
| `Browser` | Browser name | `nil` | Only relevant for web browser clients. |
| `BrowserVersion` | Browser version | `nil` | Only relevant for web browser clients. |

### 2c. WebdPayload — message type support flags

These tell the primary which content types this device can handle. If left nil, the primary may silently omit those content types from history sync, haven't tested fully yet.

| Config | Purpose | Our Value | Notes |
|--------|---------|-----------|-------|
| `UsesParticipantInKey` | Whether message keys include participant JID for group messages | `true` | If `false`/nil, group messages in history may lack sender info. |
| `SupportsStarredMessages` | Whether we can receive starred/pinned message sync | `true` | If nil, starred messages not synced. |
| `SupportsDocumentMessages` | Whether we handle document file messages | `true` |  |
| `SupportsURLMessages` | Whether we handle URL preview / link messages | `true` |  |
| `SupportsMediaRetry` | Whether we can request re-download of expired media | `true` | Enables requesting media that failed to download on first try. |
| `SupportsE2EImage` | Whether we support E2E encrypted image messages | `true` |  |
| `SupportsE2EVideo` | Whether we support E2E encrypted video messages | `true` |  |
| `SupportsE2EAudio` | Whether we support E2E encrypted audio messages | `true` |  |
| `SupportsE2EDocument` | Whether we support E2E encrypted document messages | `true` |  |
| `DocumentTypes` | Specific document MIME types to accept | `nil` | Not needed. Accepting all types when SupportsE2EDocument is true. |
| `Features` | Feature flags bitfield | `nil` | Undocumented binary flags. Not needed. |

### 2d. Other ClientPayload fields

| Config | Purpose | Our Value | Notes |
|--------|---------|-----------|-------|
| `Username` | Device JID user part (phone number as uint64) | `nil` | **Set by whatsmeow on login.** Never set manually. |
| `Passive` | Whether this is a passive (reconnect) vs active (register) connection | `nil` | **Set by whatsmeow:** `false` on registration, `true` on login. |
| `PushName` | Display name shown to other users | `nil` | Set by whatsmeow from the account's push name. |
| `SessionID` | Session identifier | `nil` | Assigned by whatsmeow per connection. |
| `ShortConnect` | Short-lived connection flag | `nil` | Not used for persistent desktop connections. |
| `ConnectType` | Network connection type | `WIFI_UNKNOWN` (1) | Standard for desktop. Values: `CELLULAR_UNKNOWN`(0), `WIFI_UNKNOWN`(1), various cellular types (100-112). |
| `ConnectReason` | Why the connection was initiated | `USER_ACTIVATED` (1) | First connection. Values: `PUSH`(0), `USER_ACTIVATED`(1), `SCHEDULED`(2), `ERROR_RECONNECT`(3), `NETWORK_SWITCH`(4), `PING_RECONNECT`(5), `UNKNOWN`(6). |
| `Shards` | Server sharding configuration | `nil` | Client doesn't control this. |
| `DnsSource.DnsMethod` | DNS resolution method used | `nil` | Default is fine. Values: `SYSTEM`(0), `GOOGLE`(1), `HARDCODED`(2), `OVERRIDE`(3), `FALLBACK`(4), `MNS`(5), `MNS_SECONDARY`(6), `SOCKS_PROXY`(7). |
| `DnsSource.AppCached` | Whether DNS was resolved from app cache | `nil` | Default is fine. |
| `ConnectAttemptCount` | Number of connection retry attempts | `nil` | Managed by whatsmeow. |
| `Device` | Device ID number within the account | `nil` | **Set by whatsmeow on login** from the stored device JID. |
| `DevicePairingData` | Crypto keys for device registration (ERegid, EKeytype, EIdent, etc.) | `nil` (all sub-fields) | **Entirely overwritten by whatsmeow** at pairing time with Signal protocol keys. Never set manually. |
| `Product` | Which Meta product this client belongs to | `WHATSAPP` (0) | Values: `WHATSAPP`(0), `MESSENGER`(1), `INTEROP`(2) EU DMA, `INTEROP_MSGR`(3), `WHATSAPP_LID`(4) internal interop. Always use `WHATSAPP` for standard WA. |
| `FbCat` | Facebook category bytes | `nil` | Only for Facebook-linked clients. Not applicable. |
| `FbUserAgent` | Facebook user agent bytes | `nil` | Only for Facebook-linked clients. Not applicable. |
| `Oc` | Unknown boolean flag | `nil` | Purpose unclear from proto. Safe to omit. |
| `Lc` | Locale/language code integer | `nil` | **Set by whatsmeow on login** if needed. |
| `IosAppExtension` | iOS app extension type | `nil` | Only for iOS share/notification extensions. Not applicable. |
| `FbAppID` | Facebook application ID | `nil` | Only for Facebook-linked clients. Not applicable. |
| `FbDeviceID` | Facebook device identifier | `nil` | Only for Facebook-linked clients. Not applicable. |
| `Pull` | Whether to pull pending messages on connect | `nil` | **Set by whatsmeow:** `false` on registration, `true` on login. |
| `PaddingBytes` | Message alignment padding | `nil` | Protocol-level padding. Not needed. |
| `YearClass` | Mobile device performance tier (year-based) | `nil` | Mobile-only metric. Not applicable for desktop. |
| `MemClass` | Mobile device memory tier | `nil` | Mobile-only metric. Not applicable for desktop. |
| `InteropData.AccountID` | Cross-platform interop account ID | `nil` | Only for INTEROP product type. Not applicable. |
| `InteropData.Token` | Interop authentication token | `nil` | Only for INTEROP product type. Not applicable. |
| `InteropData.EnableReadReceipts` | Whether interop read receipts are enabled | `nil` | Only for INTEROP product type. Not applicable. |
| `TrafficAnonymization` | Traffic anonymization level | `STANDARD` (1) | Values: `OFF`(0), `STANDARD`(1). Use `STANDARD`. |
| `LidDbMigrated` | Whether the local DB has migrated to LID format | `nil` | **Set to `true` by whatsmeow on login.** |
| `AccountType` | Account type enum | `nil` | Left to server default. |
| `ConnectionSequenceInfo` | Connection sequence number | `nil` | Managed by whatsmeow. |
| `PaaLink` | Unknown boolean flag | `nil` | Purpose unclear from proto. Safe to omit. |
| `PreacksCount` | Number of pre-acknowledgements | `nil` | Protocol optimization. Safe to omit. |
| `ProcessingQueueSize` | Client processing queue capacity | `nil` | Protocol optimization. Safe to omit. |
| `PairedPeripherals` | List of paired peripheral device identifiers | `nil` | Could be used for device fingerprinting. Leave nil. |
| `TestIsolationID` | Test environment isolation identifier | `nil` | Only for WhatsApp internal testing. Not for production. |

---

## 3. DeviceProps — Companion Registration

Set via `store.DeviceProps`. Serialized into `DevicePairingData.DeviceProps` during QR pairing. Registered once — changing requires re-pairing.

| Config | Purpose | Our Value | Notes |
|--------|---------|-----------|-------|
| `Os` | OS name displayed in primary's "Linked Devices" list | `"Mac OS 26"` | Cosmetic only. Users see this on their phone under Settings → Linked Devices. |
| `Version.Primary` | WA Desktop app major version | `26` | Should roughly match a real WA Desktop release. Used with Secondary/Tertiary. |
| `Version.Secondary` | WA Desktop app minor version | `31` | |
| `Version.Tertiary` | WA Desktop app patch version | `74` | |
| `PlatformType` | **Device platform type. Controls history sync depth.** | `DESKTOP` (7) | **The single most important config.** `DESKTOP` = ~1yr history. Browser types (1-6) = ~3mo. See enum table below. |
| `RequireFullSync` | Whether to request the FULL sync phase from primary | `true` | If `false`, primary may stop after RECENT phase (~90 days). Must be `true` to get FULL phase which goes back to `FullSyncDaysLimit`. |

### PlatformType enum — history depth impact

| Value | Constant | Approx. history depth | Description |
|-------|----------|----------------------|-------------|
| 0 | `UNKNOWN` | ~3 months | Treated as web-like |
| 1 | `CHROME` | ~3 months | Chrome browser |
| 2 | `FIREFOX` | ~3 months | Firefox browser |
| 3 | `IE` | ~3 months | Internet Explorer |
| 4 | `OPERA` | ~3 months | Opera browser |
| 5 | `SAFARI` | ~3 months | Safari browser |
| 6 | `EDGE` | ~3 months | Edge browser |
| **7** | **`DESKTOP`** | **~1 year** | **Native desktop app — use this** |
| 8 | `IPAD` | ~1 year | iPad companion |
| 9 | `ANDROID_TABLET` | ~1 year | Android tablet companion |
| 10 | `OHANA` | Unknown | Portal device |
| 11 | `ALOHA` | Unknown | VR/Portal |
| 12 | `CATALINA` | ~1 year | macOS Catalina era desktop |
| 13 | `TCL_TV` | Unknown | Smart TV |
| 14 | `IOS_PHONE` | Primary device | iOS primary (not companion) |
| 15 | `IOS_CATALYST` | ~1 year | macOS via Catalyst |
| 16 | `ANDROID_PHONE` | Primary device | Android primary (not companion) |
| 17 | `ANDROID_AMBIGUOUS` | Unknown | Ambiguous Android form factor |
| 18 | `WEAR_OS` | Unknown | WearOS smartwatch |
| 19 | `AR_WRIST` | Unknown | AR wrist device |
| 20 | `AR_DEVICE` | Unknown | AR glasses |
| 21 | `UWP` | ~1 year | Windows UWP app |
| 22 | `VR` | Unknown | VR headset |
| 23 | `CLOUD_API` | N/A | Cloud API (WhatsApp Business API) |
| 24 | `SMARTGLASSES` | Unknown | Smart glasses |

---

## 4. HistorySyncConfig — What History We Want

Nested inside `DeviceProps.HistorySyncConfig`. Tells the primary what sync features we support and how much data we want. The primary reads these during sync to decide what/how much to send.

### Sync depth & size limits

| Config | Purpose | Our Value | Notes |
|--------|---------|-----------|-------|
| `FullSyncDaysLimit` | Maximum days of history to request in the FULL sync phase | `3650` (10yr) | whatsmeow default: `nil` (server decides). We set 3650 to test maximum sync depth. Primary may still cap based on its own key retention. |
| `FullSyncSizeMbLimit` | Maximum total payload size (MB) the primary should send in FULL phase | `10240` (10GB) | whatsmeow default: `nil`. We set 10GB to avoid artificial limits. In production, measure expected sync sizes. |
| `StorageQuotaMb` | Declared local storage capacity for sync data | `10240` (10GB) | Primary may throttle sync if this is too low. Set high to avoid artificial limits. |
| `RecentSyncDaysLimit` | Days of history covered by the RECENT sync phase | `90` | Standard value. RECENT phase arrives before FULL and covers the most recent N days. |
| `ThumbnailSyncDaysLimit` | Days of message thumbnails to sync | `0` (disabled) | whatsmeow default: `60`. We set `0` to skip thumbnail sync and save bandwidth. Set to `60` if you need preview thumbnails. |
| `InitialSyncMaxMessagesPerChat` | Max messages per conversation in INITIAL_BOOTSTRAP phase | `1000` | whatsmeow default: `nil` (server decides). Lower value = faster initial pairing sync, but fewer messages in the first batch. More come in RECENT/FULL phases. |

### On-demand backfill control

| Config | Purpose | Our Value | Notes |
|--------|---------|-----------|-------|
| `OnDemandReady` | Declares this device can send and receive on-demand sync requests (PeerDataOperationRequestType=3) | `true` | **Critical.** If nil/false, on-demand requests are silently dropped by the primary. |
| `CompleteOnDemandReady` | Declares this device handles `EndOfHistoryTransferType=2` (on-demand chunk delivered, more messages remain) | `true` | **Critical.** Needed for multi-round on-demand backfill where one request returns a chunk and we send another to continue. |

### Message content & payload control

| Config | Purpose | Our Value | Notes |
|--------|---------|-----------|-------|
| `InlineInitialPayloadInE2EeMsg` | Whether initial bootstrap messages are delivered inline within the E2EE message (vs as separate blob) | `true` | whatsmeow default: `true`. When `true`, each conversation in INITIAL_BOOTSTRAP has messages embedded inside a WebE2E wrapper message. When `false`, messages arrive as a separate history sync blob. |

### Content type support flags

Each flag tells the primary "I support receiving this type of content in history sync." Setting `true` = receive it. Setting `nil` = primary decides (may omit). Setting `false` = explicitly don't send.

| Config | Purpose | Our Value | Notes |
|--------|---------|-----------|-------|
| `SupportCallLogHistory` | Receive call log records (missed/answered/declined calls) | `true` | Call logs arrive during `NON_BLOCKING_DATA` sync phase, after the main message sync. |
| `SupportBotUserAgentChatHistory` | Receive conversations with WhatsApp bots/AI agents | `true` | Bot chats are treated as separate conversations. Without this, bot history may be excluded. |
| `SupportCagReactionsAndPolls` | Receive emoji reactions and poll messages in history | `true` | "CAG" = Community Activity Graph. Covers reactions (❤️ on messages) and poll vote messages. |
| `SupportBizHostedMsg` | Receive WhatsApp Business hosted messages | `true` | Business accounts can have server-hosted messages (templates, catalog, etc.). Without this, those messages may be excluded. |
| `SupportRecentSyncChunkMessageCountTuning` | Allow primary to dynamically adjust chunk sizes during RECENT sync | `true` | Performance optimization. Primary can send fewer/more messages per chunk based on device capacity. |
| `SupportHostedGroupMsg` | Receive server-hosted group messages | `true` | Some group messages are hosted server-side rather than E2E. Without this, those messages may be excluded from group history. |
| `SupportFbidBotChatHistory` | Receive Facebook-linked bot chat history | `true` | Bots identified by Facebook ID rather than phone number. Covers Meta AI and similar integrations. |
| `SupportAddOnHistorySyncMigration` | Enable receiving additional historical data via add-on migration | `true` | May cause the primary to send extra historical data that isn't part of the standard sync phases. Mechanism unclear but harmless to enable. |
| `SupportMessageAssociation` | Receive message association metadata (edit→original, revoke→original links) | `true` | Links related messages together. E.g., a message edit contains a reference to the original message ID. Without this, edits/revokes may lack association data. |
| `SupportGroupHistory` | Receive group conversation history | `true` | Without this, group chats may be excluded from history sync entirely. |
| `SupportGuestChat` | Receive guest chat session history | `nil` | Guest chats are temporary sessions that don't require WhatsApp accounts (e.g., business website chat widgets). Niche feature, safe to omit. |
| `SupportManusHistory` | Receive ManusAI integration history | `false` | ManusAI is an AI agent platform. Not relevant for standard consumer/business accounts. |
| `SupportHatchHistory` | Receive WhatsApp Hatch system history | `true` | Hatch is an internal WhatsApp system. Harmless to enable — if the account has no Hatch data, nothing is sent. |
| `SupportedBotChannelFbids` | List of specific bot channel Facebook IDs to receive history for | `nil` | Only needed if you want to limit bot sync to specific channels. nil = receive all supported bot channels. |
| `SupportInlineContacts` | Receive inline contact vCards embedded in history messages | `true` | Contact sharing messages include vCard data inline. Without this, shared contacts may arrive without the vCard payload. |

---

## 5. Configuration Consistency Rules

These configs must be consistent with each other. Mismatches cause silent failures — pairing succeeds but history sync is incomplete or absent.

| Rule | What must match | If violated |
|------|----------------|-------------|
| QR ↔ Platform | `QRClientType=PairClientMacOS` ↔ `UserAgent.Platform=MACOS` | Pairing may fail or device shows wrong type on primary |
| Platform ↔ PlatformType | `UserAgent.Platform=MACOS` → `DeviceProps.PlatformType=DESKTOP` | History depth may not match expectations |
| PlatformType = DESKTOP | `DeviceProps.PlatformType` must be `DESKTOP` (7) | Browser types (1-6) only get ~3 months of history instead of ~1 year |
| WebSubPlatform ↔ distribution | `APP_STORE` for macOS, `WIN_STORE`/`WIN_HYBRID` for Windows, `WEB_BROWSER` for web | Server may reject or misroute the connection |
| WebdPayload E2E flags | All `SupportsE2E*` must be `true` | **Primary silently omits media messages from history sync** |
| On-demand pair | Both `OnDemandReady` and `CompleteOnDemandReady` must be `true` | On-demand backfill requests are silently dropped |
| RequireFullSync | Must be `true` | Sync stops after RECENT (~90 days), FULL phase never sent |
| Product | Must be `WHATSAPP` (0) | `WHATSAPP_LID` is for Meta internal interop only |

---

## 6. whatsmeow Defaults vs Our Overrides

### Fields whatsmeow manages — do NOT set manually

| Field | What whatsmeow does | When |
|-------|---------------------|------|
| `DevicePairingData.*` | Fills with Signal protocol crypto keys | QR pairing |
| `Username` | Sets from stored device JID | Every login |
| `Device` | Sets device number from JID | Every login |
| `Passive` | `false` on registration, `true` on login | Connection |
| `Pull` | `false` on registration, `true` on login | Connection |
| `LidDbMigrated` | Set to `true` | Login |
| `Lc` | Set if needed | Login |
| `AppVersion` | Tracked via `store.GetWAVersion()` | Always |

### Fields where whatsmeow defaults are INSUFFICIENT for max sync

| Field | whatsmeow Default | Our Override | Why we override |
|-------|-------------------|-------------|-----------------|
| `UserAgent.Platform` | `WEB` (14) | `MACOS` (24) | WEB = ~3mo history. MACOS = ~1yr. |
| `WebInfo.WebSubPlatform` | `WEB_BROWSER` (0) | `APP_STORE` (1) | Must match macOS identity. |
| `WebdPayload.*` | All `nil` | All `true` | Primary may omit media from sync if nil. |
| `DeviceProps.PlatformType` | `UNKNOWN` (0) | `DESKTOP` (7) | UNKNOWN = ~3mo. DESKTOP = ~1yr. |
| `DeviceProps.RequireFullSync` | `false` | `true` | Without it, FULL sync phase may not be sent. |
| `FullSyncDaysLimit` | `nil` | `3650` | Server decides limit. We want maximum. |
| `OnDemandReady` | `nil` | `true` | Required for on-demand backfill. |
| `CompleteOnDemandReady` | `nil` | `true` | Required for multi-round on-demand. |
| `ThumbnailSyncDaysLimit` | `60` | `0` | We don't need thumbnails. Save bandwidth. |
| `InitialSyncMaxMessagesPerChat` | `nil` (server decides) | `1000` | Control initial sync batch size. |

---

---

## References

| Source | What it covers | Location |
|--------|---------------|----------|
| whatsmeow default `BaseClientPayload` | Default UserAgent, WebInfo, ConnectType values | `store/clientpayload.go` line 102 |
| whatsmeow default `DeviceProps` | Default HistorySyncConfig values (StorageQuotaMb=10240, ThumbnailSyncDaysLimit=60, InlineInitialPayloadInE2EeMsg=true, etc.) | `store/clientpayload.go` line 124 |
| whatsmeow `getRegistrationPayload()` | How DevicePairingData is auto-populated with crypto keys during QR pairing | `store/clientpayload.go` line 168 |
| whatsmeow `getLoginPayload()` | How Username, Device, Passive, Pull, LidDbMigrated are auto-set on login | `store/clientpayload.go` line 190 |
| whatsmeow `getQRClientType()` | Auto-detection logic: PlatformType → UserAgent.Platform → QRClientType | `pair.go` line 83 |
| whatsmeow `PairClientType` constants | All QR client type values ("0"-"9", "c", "e") | `pair-code.go` line 34 |
| Proto: `ClientPayload` struct | All BaseClientPayload fields and proto numbers | `proto/waWa6/WAWebProtobufsWa6.pb.go` line 1059 |
| Proto: `ClientPayload_UserAgent` struct | All UserAgent fields | `proto/waWa6/WAWebProtobufsWa6.pb.go` line 1795 |
| Proto: `ClientPayload_WebInfo` struct | WebInfo + WebdPayload fields | `proto/waWa6/WAWebProtobufsWa6.pb.go` line 1711 |
| Proto: `DeviceProps` struct | Os, Version, PlatformType, RequireFullSync | `proto/waCompanionReg/WACompanionReg.pb.go` line 150 |
| Proto: `DeviceProps_HistorySyncConfig` struct | All 24 HistorySyncConfig fields with proto numbers | `proto/waCompanionReg/WACompanionReg.pb.go` line 622 |
| Proto: `DeviceProps_PlatformType` enum | All 25 platform type values (0-24) | `proto/waCompanionReg/WACompanionReg.pb.go` |
| Our testing (August 2026) | History depth per PlatformType (~1yr for DESKTOP, ~3mo for browser types), on-demand sync behavior, WebdPayload impact | See `docs/HISTORY_SYNC_KNOWLEDGE.md` |

All file paths are relative to whatsmeow module root: `go.mau.fi/whatsmeow@v0.0.0-20260630180629-b572e5bcb92b/`

*Last updated: August 2026. Verified against whatsmeow v0.0.0-20260630180629.*
