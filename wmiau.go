package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"sync"

	"github.com/go-resty/resty/v2"
	"github.com/jmoiron/sqlx"
	"github.com/mdp/qrterminal/v3"
	"github.com/patrickmn/go-cache"
	"github.com/rs/zerolog/log"
	"github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWa6"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"golang.org/x/net/proxy"
	"google.golang.org/protobuf/proto"
)

// db field declaration as *sqlx.DB
type MyClient struct {
	WAClient         *whatsmeow.Client
	eventHandlerID   uint32
	userID           string
	token            string
	db               *sqlx.DB
	s                *server
	onDemandResponse chan string // signals backfill loop when ON_DEMAND response arrives (chat JID)
}

// safeGo runs fn in a new goroutine with a defer recover so a panic inside
// fire-and-forget side-effects (webhook delivery, MQ push) cannot crash
// the whole process. Losing one delivery is preferable to taking wuzapi
// down for every connected user.
func safeGo(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error().
					Str("goroutine", name).
					Interface("panic", r).
					Str("stack", string(debug.Stack())).
					Msg("panic recovered in goroutine")
			}
		}()
		fn()
	}()
}

// PendingPasskeyState holds the state of an in-progress passkey pairing.
type PendingPasskeyState struct {
	Request   *events.PairPasskeyRequest
	Client    *whatsmeow.Client
	CreatedAt time.Time
}

// passkeyStateTTL is how long a pending passkey request lives before being
// automatically cleaned up. WhatsApp challenges typically expire after
// ~10 minutes; we keep a generous margin.
const passkeyStateTTL = 15 * time.Minute

var (
	pendingPasskeyMu       sync.Mutex
	pendingPasskeyRequests = make(map[string]*PendingPasskeyState) // keyed by userID
)

// startPasskeyCleanup runs a background goroutine that periodically removes
// stale pending passkey states. Call this once during server initialization.
func startPasskeyCleanup() {
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			pendingPasskeyMu.Lock()
			now := time.Now()
			for userID, state := range pendingPasskeyRequests {
				if now.Sub(state.CreatedAt) > passkeyStateTTL {
					delete(pendingPasskeyRequests, userID)
					log.Info().Str("userID", userID).Msg("Passkey state expired and cleaned up")
				}
			}
			pendingPasskeyMu.Unlock()
		}
	}()
}

func storePendingPasskey(userID string, state *PendingPasskeyState) {
	state.CreatedAt = time.Now()
	pendingPasskeyMu.Lock()
	pendingPasskeyRequests[userID] = state
	pendingPasskeyMu.Unlock()
}

func getAndConsumePendingPasskey(userID string) *PendingPasskeyState {
	pendingPasskeyMu.Lock()
	state, ok := pendingPasskeyRequests[userID]
	if ok {
		delete(pendingPasskeyRequests, userID)
	}
	pendingPasskeyMu.Unlock()
	if !ok {
		return nil
	}
	return state
}

func deletePendingPasskey(userID string) {
	pendingPasskeyMu.Lock()
	delete(pendingPasskeyRequests, userID)
	pendingPasskeyMu.Unlock()
}

// peekPendingPasskey checks if there is a pending passkey request for this user
// WITHOUT consuming it. Used by /session/qr, /session/passkey-status, and
// /session/passkey-confirm.
func peekPendingPasskey(userID string) *PendingPasskeyState {
	pendingPasskeyMu.Lock()
	state, ok := pendingPasskeyRequests[userID]
	pendingPasskeyMu.Unlock()
	if !ok {
		return nil
	}
	return state
}

// ensureS3ClientForUser loads S3 config from DB and initializes client if not already present (lazy init for reconnect-after-restart)
func ensureS3ClientForUser(userID string) {
	GetS3Manager().EnsureClientFromDB(userID)
}

func sendToGlobalWebHook(jsonData []byte, token string, userID string) {
	jsonDataStr := string(jsonData)

	instance_name := ""
	userinfo, found := userinfocache.Get(token)
	if found {
		instance_name = userinfo.(Values).Get("Name")
	}

	if *globalWebhook != "" {
		log.Info().Str("url", *globalWebhook).Msg("Calling global webhook")
		// Add extra information for the global webhook
		globalData := map[string]string{
			"jsonData":     jsonDataStr,
			"userID":       userID,
			"instanceName": instance_name,
		}
		callHookWithHmac(*globalWebhook, globalData, userID, globalHMACKeyEncrypted)
	}
}

func sendToUserWebHook(webhookurl string, path string, jsonData []byte, userID string, token string) {
	sendToUserWebHookWithHmac(webhookurl, path, jsonData, userID, token, nil)
}

func sendToUserWebHookWithHmac(webhookurl string, path string, jsonData []byte, userID string, token string, encryptedHmacKey []byte) {

	instance_name := ""
	userinfo, found := userinfocache.Get(token)
	if found {
		instance_name = userinfo.(Values).Get("Name")
	}
	data := map[string]string{
		"jsonData":     string(jsonData),
		"userID":       userID,
		"instanceName": instance_name,
	}

	// log.Debug().Interface("webhookData", data).Msg("Data being sent to webhook")

	if webhookurl != "" {
		log.Info().Str("url", webhookurl).Msg("Calling user webhook")

		if path == "" {
			safeGo("callHookWithHmac", func() { callHookWithHmac(webhookurl, data, userID, encryptedHmacKey) })
		} else {
			if err := callHookFileWithHmac(webhookurl, data, userID, path, encryptedHmacKey); err != nil {
				log.Error().Err(err).Msg("Error calling hook file")
			}
		}
	} else {
		// log.Warn().Str("userid", userID).Msg("No webhook set for user")
	}
}

func updateAndGetUserSubscriptions(mycli *MyClient) ([]string, error) {
	// Get updated events from cache/database
	currentEvents := ""
	userinfo2, found2 := userinfocache.Get(mycli.token)
	if found2 {
		currentEvents = userinfo2.(Values).Get("Events")
	} else {
		// If not in cache, get from database
		if err := mycli.db.Get(&currentEvents, "SELECT events FROM users WHERE id=$1", mycli.userID); err != nil {
			log.Warn().Err(err).Str("userID", mycli.userID).Msg("Could not get events from DB")
			return nil, err // Propagate the error
		}
	}

	// Update client subscriptions if changed
	eventarray := strings.Split(currentEvents, ",")
	var subscribedEvents []string
	if len(eventarray) == 1 && eventarray[0] == "" {
		subscribedEvents = []string{}
	} else {
		for _, arg := range eventarray {
			arg = strings.TrimSpace(arg)
			if arg != "" && Find(supportedEventTypes, arg) {
				subscribedEvents = append(subscribedEvents, arg)
			}
		}
	}

	return subscribedEvents, nil
}

func getUserWebhookUrl(token string) string {
	webhookurl := ""
	myuserinfo, found := userinfocache.Get(token)
	if !found {
		log.Warn().Str("token", token).Msg("Could not call webhook as there is no user for this token")
	} else {
		webhookurl = myuserinfo.(Values).Get("Webhook")
	}
	return webhookurl
}

func sendEventWithWebHook(mycli *MyClient, postmap map[string]interface{}, path string) {
	webhookurl := getUserWebhookUrl(mycli.token)

	// Get updated events from cache/database
	subscribedEvents, err := updateAndGetUserSubscriptions(mycli)
	if err != nil {
		return
	}

	eventType, ok := postmap["type"].(string)
	if !ok {
		log.Error().Msg("Event type is not a string in postmap")
		return
	}

	// Log subscription details for debugging
	log.Debug().
		Str("userID", mycli.userID).
		Str("eventType", eventType).
		Strs("subscribedEvents", subscribedEvents).
		Msg("Checking event subscription")

	// Check if the current event is in the subscriptions
	checkIfSubscribedInEvent := checkIfSubscribedToEvent(subscribedEvents, postmap["type"].(string), mycli.userID)
	if !checkIfSubscribedInEvent {
		return
	}

	// In stdio mode, send as JSON-RPC notification instead of HTTP webhook
	if mycli.s != nil && mycli.s.mode == Stdio {
		mycli.s.SendNotification(eventType, postmap)
		return
	}

	// Prepare webhook data
	jsonData, err := json.Marshal(postmap)
	if err != nil {
		log.Error().Err(err).Msg("Failed to marshal postmap to JSON")
		return
	}

	// Get HMAC key for this user
	var encryptedHmacKey []byte
	if userinfo, found := userinfocache.Get(mycli.token); found {
		encryptedB64 := userinfo.(Values).Get("HmacKeyEncrypted")
		if encryptedB64 != "" {
			var err error
			encryptedHmacKey, err = base64.StdEncoding.DecodeString(encryptedB64)
			if err != nil {
				log.Error().Err(err).Msg("Failed to decode HMAC key from cache")
			}
		}
	}

	sendToUserWebHookWithHmac(webhookurl, path, jsonData, mycli.userID, mycli.token, encryptedHmacKey)

	// Get global webhook if configured
	safeGo("sendToGlobalWebHook", func() { sendToGlobalWebHook(jsonData, mycli.token, mycli.userID) })

	safeGo("sendToGlobalRabbit", func() { sendToGlobalRabbit(jsonData, mycli.token, mycli.userID) })
}

func checkIfSubscribedToEvent(subscribedEvents []string, eventType string, userId string) bool {
	if !Find(subscribedEvents, eventType) && !Find(subscribedEvents, "All") {
		log.Warn().
			Str("type", eventType).
			Strs("subscribedEvents", subscribedEvents).
			Str("userID", userId).
			Msg("Skipping webhook. Not subscribed for this type")
		return false
	}
	return true
}

// Connects to Whatsapp Websocket on server startup if last state was connected
func (s *server) connectOnStartup() {
	rows, err := s.db.Queryx("SELECT id,name,token,jid,webhook,events,proxy_url,CASE WHEN s3_enabled THEN 'true' ELSE 'false' END AS s3_enabled,media_delivery,COALESCE(history, 0) as history,hmac_key FROM users WHERE connected=1")
	if err != nil {
		log.Error().Err(err).Msg("DB Problem")
		return
	}
	defer rows.Close()
	for rows.Next() {
		txtid := ""
		token := ""
		jid := ""
		name := ""
		webhook := ""
		events := ""
		proxy_url := ""
		s3_enabled := ""
		media_delivery := ""
		var history int
		var hmac_key []byte
		err = rows.Scan(&txtid, &name, &token, &jid, &webhook, &events, &proxy_url, &s3_enabled, &media_delivery, &history, &hmac_key)
		if err != nil {
			log.Error().Err(err).Msg("DB Problem")
			return
		} else {
			hmacKeyEncrypted := ""
			if len(hmac_key) > 0 {
				hmacKeyEncrypted = base64.StdEncoding.EncodeToString(hmac_key)
			}

			log.Info().Str("token", token).Msg("Connect to Whatsapp on startup")
			v := Values{map[string]string{
				"Id":               txtid,
				"Name":             name,
				"Jid":              jid,
				"Webhook":          webhook,
				"Token":            token,
				"Proxy":            proxy_url,
				"Events":           events,
				"S3Enabled":        s3_enabled,
				"MediaDelivery":    media_delivery,
				"History":          fmt.Sprintf("%d", history),
				"HmacKeyEncrypted": hmacKeyEncrypted,
			}}
			userinfocache.Set(token, v, cache.NoExpiration)
			// Gets and set subscription to webhook events
			eventarray := strings.Split(events, ",")

			var subscribedEvents []string
			if len(eventarray) == 1 && eventarray[0] == "" {
				subscribedEvents = []string{}
			} else {
				for _, arg := range eventarray {
					if !Find(supportedEventTypes, arg) {
						log.Warn().Str("Type", arg).Msg("Event type discarded")
						continue
					}
					if !Find(subscribedEvents, arg) {
						subscribedEvents = append(subscribedEvents, arg)
					}
				}

			}
			eventstring := strings.Join(subscribedEvents, ",")
			log.Info().Str("events", eventstring).Str("jid", jid).Msg("Attempt to connect")
			kill := make(chan bool, 1)
			setKillChannel(txtid, kill)
			go s.startClient(txtid, jid, token, kill)

			// Initialize S3 client if configured
			go func(userID string) {
				GetS3Manager().EnsureClientFromDB(userID)
			}(txtid)
		}
	}
	err = rows.Err()
	if err != nil {
		log.Error().Err(err).Msg("DB Problem")
	}
}

func parseJID(arg string) (types.JID, bool) {
	if arg[0] == '+' {
		arg = arg[1:]
	}
	if !strings.ContainsRune(arg, '@') {
		return types.NewJID(arg, types.DefaultUserServer), true
	} else {
		recipient, err := types.ParseJID(arg)
		if err != nil {
			log.Error().Err(err).Msg("Invalid JID")
			return recipient, false
		} else if recipient.User == "" {
			log.Error().Err(err).Msg("Invalid JID no server specified")
			return recipient, false
		}
		return recipient, true
	}
}

// getPlatformTypeEnum converts a platform type string to the corresponding DeviceProps enum
// Returns DESKTOP as default if the string doesn't match any known type
func getPlatformTypeEnum(platformType string) *waCompanionReg.DeviceProps_PlatformType {
	platformType = strings.ToUpper(strings.TrimSpace(platformType))

	switch platformType {
	case "UNKNOWN":
		return waCompanionReg.DeviceProps_UNKNOWN.Enum()
	case "CHROME":
		return waCompanionReg.DeviceProps_CHROME.Enum()
	case "FIREFOX":
		return waCompanionReg.DeviceProps_FIREFOX.Enum()
	case "IE":
		return waCompanionReg.DeviceProps_IE.Enum()
	case "OPERA":
		return waCompanionReg.DeviceProps_OPERA.Enum()
	case "SAFARI":
		return waCompanionReg.DeviceProps_SAFARI.Enum()
	case "EDGE":
		return waCompanionReg.DeviceProps_EDGE.Enum()
	case "DESKTOP":
		return waCompanionReg.DeviceProps_DESKTOP.Enum()
	case "IPAD":
		return waCompanionReg.DeviceProps_IPAD.Enum()
	case "ANDROID_TABLET":
		return waCompanionReg.DeviceProps_ANDROID_TABLET.Enum()
	case "OHANA":
		return waCompanionReg.DeviceProps_OHANA.Enum()
	case "ALOHA":
		return waCompanionReg.DeviceProps_ALOHA.Enum()
	case "CATALINA":
		return waCompanionReg.DeviceProps_CATALINA.Enum()
	case "TCL_TV":
		return waCompanionReg.DeviceProps_TCL_TV.Enum()
	case "IOS_PHONE":
		return waCompanionReg.DeviceProps_IOS_PHONE.Enum()
	case "IOS_CATALYST":
		return waCompanionReg.DeviceProps_IOS_CATALYST.Enum()
	case "ANDROID_PHONE":
		return waCompanionReg.DeviceProps_ANDROID_PHONE.Enum()
	case "ANDROID_AMBIGUOUS":
		return waCompanionReg.DeviceProps_ANDROID_AMBIGUOUS.Enum()
	case "WEAR_OS":
		return waCompanionReg.DeviceProps_WEAR_OS.Enum()
	case "AR_WRIST":
		return waCompanionReg.DeviceProps_AR_WRIST.Enum()
	case "AR_DEVICE":
		return waCompanionReg.DeviceProps_AR_DEVICE.Enum()
	case "UWP":
		return waCompanionReg.DeviceProps_UWP.Enum()
	case "VR":
		return waCompanionReg.DeviceProps_VR.Enum()
	default:
		log.Warn().Str("platformType", platformType).Msg("Unknown platform type, defaulting to DESKTOP")
		return waCompanionReg.DeviceProps_DESKTOP.Enum()
	}
}

func (s *server) startClient(userID string, textjid string, token string, kill chan bool) {
	log.Info().Str("userid", userID).Str("jid", textjid).Msg("Starting websocket connection to Whatsapp")

	// Connection retry constants
	const maxConnectionRetries = 3
	const connectionRetryBaseWait = 5 * time.Second

	var deviceStore *store.Device
	var err error

	// First handle the device store initialization
	if textjid != "" {
		jid, _ := parseJID(textjid)
		deviceStore, err = container.GetDevice(context.Background(), jid)
		if err != nil {
			log.Error().Err(err).Msg("Failed to get device")
			deviceStore = container.NewDevice()
		}
	} else {
		log.Warn().Msg("No jid found. Creating new device")
		deviceStore = container.NewDevice()
	}

	if deviceStore == nil {
		log.Warn().Msg("No store found. Creating new one")
		deviceStore = container.NewDevice()
	}

	clientLog := waLog.Stdout("Client", *waDebug, *colorOutput)

	// Create the client with initialized deviceStore
	var client *whatsmeow.Client
	if *waDebug != "" {
		client = whatsmeow.NewClient(deviceStore, clientLog)
	} else {
		client = whatsmeow.NewClient(deviceStore, nil)
	}

	// TODO[q]: WIP
	// Whatsapp Desktop: 26.31.74 (1035495070)
	// MacOS: 26.4.1 (25E253)
	client.QRClientType = whatsmeow.PairClientMacOS
	store.BaseClientPayload = &waWa6.ClientPayload{
		Username: nil,
		Passive:  nil,
		UserAgent: &waWa6.ClientPayload_UserAgent{
			Platform:                    waWa6.ClientPayload_UserAgent_MACOS.Enum(),
			AppVersion:                  store.GetWAVersion().ProtoAppVersion(),
			Mcc:                         proto.String("000"),
			Mnc:                         proto.String("000"),
			OsVersion:                   proto.String("26.4.1"),
			Manufacturer:                proto.String("Apple"),
			Device:                      proto.String("macOS"),
			OsBuildNumber:               proto.String("25E253"),
			ReleaseChannel:              waWa6.ClientPayload_UserAgent_RELEASE.Enum(),
			LocaleLanguageIso6391:       proto.String("en"),
			LocaleCountryIso31661Alpha2: proto.String("US"),
			// Device fingerprint
			PhoneID:             nil,
			DeviceBoard:         nil,
			DeviceExpID:         nil,
			DeviceType:          waWa6.ClientPayload_UserAgent_DESKTOP.Enum(),
			DeviceModelType:     nil,
			DistributionChannel: waWa6.ClientPayload_UserAgent_APPSTORE.Enum(),
		},
		WebInfo: &waWa6.ClientPayload_WebInfo{
			RefToken: nil,
			Version:  nil,
			WebdPayload: &waWa6.ClientPayload_WebInfo_WebdPayload{
				UsesParticipantInKey:     proto.Bool(true),
				SupportsStarredMessages:  proto.Bool(true),
				SupportsDocumentMessages: proto.Bool(true),
				SupportsURLMessages:      proto.Bool(true),
				SupportsMediaRetry:       proto.Bool(true),
				SupportsE2EImage:         proto.Bool(true),
				SupportsE2EVideo:         proto.Bool(true),
				SupportsE2EAudio:         proto.Bool(true),
				SupportsE2EDocument:      proto.Bool(true),
			},
			WebSubPlatform: waWa6.ClientPayload_WebInfo_APP_STORE.Enum(),
			Browser:        nil,
			BrowserVersion: nil,
		},
		PushName:      nil,
		SessionID:     nil,
		ShortConnect:  nil,
		ConnectType:   waWa6.ClientPayload_WIFI_UNKNOWN.Enum(),
		ConnectReason: waWa6.ClientPayload_USER_ACTIVATED.Enum(),
		Shards:        nil,
		DnsSource: &waWa6.ClientPayload_DNSSource{
			DnsMethod: nil,
			AppCached: nil,
		},
		ConnectAttemptCount: nil,
		Device:              nil,
		DevicePairingData: &waWa6.ClientPayload_DevicePairingRegistrationData{
			ERegid:      nil,
			EKeytype:    nil,
			EIdent:      nil,
			ESkeyID:     nil,
			ESkeyVal:    nil,
			ESkeySig:    nil,
			BuildHash:   nil,
			DeviceProps: nil,
		},
		Product:         waWa6.ClientPayload_WHATSAPP.Enum(), // Or use the newer ClientPayload_WHATSAPP_LID?
		FbCat:           nil,
		FbUserAgent:     nil,
		Oc:              nil,
		Lc:              nil,
		IosAppExtension: nil,
		FbAppID:         nil,
		FbDeviceID:      nil,
		Pull:            nil,
		PaddingBytes:    nil,
		YearClass:       nil,
		MemClass:        nil,
		InteropData: &waWa6.ClientPayload_InteropData{
			AccountID:          nil,
			Token:              nil,
			EnableReadReceipts: nil,
		},
		TrafficAnonymization:   waWa6.ClientPayload_STANDARD.Enum(),
		LidDbMigrated:          nil,
		AccountType:            nil,
		ConnectionSequenceInfo: nil,
		PaaLink:                nil,
		PreacksCount:           nil,
		ProcessingQueueSize:    nil,
		PairedPeripherals:      nil, // This can be used for device fingerprinting
		TestIsolationID:        nil,
	}
	store.DeviceProps = &waCompanionReg.DeviceProps{
		Os: proto.String("Mac OS 26"),
		Version: &waCompanionReg.DeviceProps_AppVersion{
			Primary:   proto.Uint32(26),
			Secondary: proto.Uint32(31),
			Tertiary:  proto.Uint32(74),
		},
		PlatformType:    waCompanionReg.DeviceProps_DESKTOP.Enum(),
		RequireFullSync: proto.Bool(true),
		HistorySyncConfig: &waCompanionReg.DeviceProps_HistorySyncConfig{
			FullSyncDaysLimit:                        proto.Uint32(3650),  // 10 years, should be dynamic per CPN/org
			FullSyncSizeMbLimit:                      proto.Uint32(10240), // 10GB to simulate unlimited, for us, we should measure the biggest sync object and decide the number (e.g.: <300Mb)
			StorageQuotaMb:                           proto.Uint32(10240), // Unlimited
			InlineInitialPayloadInE2EeMsg:            proto.Bool(true),    // I'm seeing a WebE2E message in each convo as first message, may disable this
			RecentSyncDaysLimit:                      proto.Uint32(90),
			SupportCallLogHistory:                    proto.Bool(true), // Receive on NON_BLOCKING_DATA
			SupportBotUserAgentChatHistory:           proto.Bool(true),
			SupportCagReactionsAndPolls:              proto.Bool(true),
			SupportBizHostedMsg:                      proto.Bool(true),
			SupportRecentSyncChunkMessageCountTuning: proto.Bool(true),
			SupportHostedGroupMsg:                    proto.Bool(true),
			SupportFbidBotChatHistory:                proto.Bool(true),
			SupportAddOnHistorySyncMigration:         proto.Bool(true),
			SupportMessageAssociation:                proto.Bool(true),
			SupportGroupHistory:                      proto.Bool(true),
			OnDemandReady:                            proto.Bool(true),
			SupportGuestChat:                         nil,
			CompleteOnDemandReady:                    proto.Bool(true),
			ThumbnailSyncDaysLimit:                   proto.Uint32(0), // We don't need thumbnail, so just disable it to save message size
			InitialSyncMaxMessagesPerChat:            proto.Uint32(1000),
			SupportManusHistory:                      proto.Bool(false), // ManusAI?
			SupportHatchHistory:                      proto.Bool(true),
			SupportedBotChannelFbids:                 nil,
			SupportInlineContacts:                    proto.Bool(true),
		},
	}

	// Now we can use the client with the manager
	clientManager.SetWhatsmeowClient(userID, client)

	//store.DeviceProps.PlatformType = getPlatformTypeEnum(*platformType)
	//store.DeviceProps.Os = osName

	mycli := MyClient{
		WAClient:         client,
		eventHandlerID:   1,
		userID:           userID,
		token:            token,
		db:               s.db,
		s:                s,
		onDemandResponse: make(chan string, 64),
	}
	mycli.eventHandlerID = mycli.WAClient.AddEventHandler(mycli.myEventHandler)

	// TODO[q]: WIP
	go func() {
		time.Sleep(30 * time.Second)

		log.Info().
			Str("userID", mycli.userID).
			Msg("Startup complete, starting backfill loop")

		mycli.startBackfillLoop()
	}()

	// Store the MyClient in clientManager
	clientManager.SetMyClient(userID, &mycli)

	// Webhook HTTP client for outgoing webhook deliveries.
	webhookClient := resty.New()
	webhookClient.SetRedirectPolicy(resty.FlexibleRedirectPolicy(15))
	if *waDebug == "DEBUG" {
		webhookClient.SetDebug(true)
	}
	webhookClient.SetTimeout(30 * time.Second)
	webhookClient.SetTLSClientConfig(&tls.Config{InsecureSkipVerify: true})
	webhookClient.OnError(func(req *resty.Request, err error) {
		if v, ok := err.(*resty.ResponseError); ok {
			// v.Response contains the last response from the server
			// v.Err contains the original error
			log.Debug().Str("response", v.Response.String()).Msg("resty error")
			log.Error().Err(v.Err).Msg("resty error")
		}
	})

	var proxyURL string
	webhookUseProxy := *globalWebhookUseProxy
	err = s.db.QueryRow(
		"SELECT proxy_url, COALESCE(webhook_use_proxy, true) FROM users WHERE id=$1",
		userID,
	).Scan(&proxyURL, &webhookUseProxy)
	if err != nil && err != sql.ErrNoRows {
		log.Error().Err(err).Str("user_id", userID).Msg("Failed to query proxy settings from database")
	}
	if err == nil && proxyURL != "" {
		parsed, perr := url.Parse(proxyURL)
		if perr != nil {
			log.Warn().Err(perr).Str("proxy", proxyURL).Msg("Invalid proxy URL, skipping proxy setup")
		} else {
			log.Info().Str("proxy", proxyURL).Bool("webhook_use_proxy", webhookUseProxy).Msg("Configuring proxy")

			if parsed.Scheme == "socks5" || parsed.Scheme == "socks5h" {
				dialer, derr := proxy.FromURL(parsed, nil)
				if derr != nil {
					log.Warn().Err(derr).Str("proxy", proxyURL).Msg("Failed to build SOCKS proxy dialer, skipping proxy setup")
				} else {
					client.SetSOCKSProxy(dialer, whatsmeow.SetProxyOptions{})
					log.Info().Msg("SOCKS proxy configured for WhatsApp connection")
				}
			} else {
				client.SetProxyAddress(parsed.String(), whatsmeow.SetProxyOptions{})
				log.Info().Msg("HTTP/HTTPS proxy configured for WhatsApp connection")
			}

			if webhookUseProxy {
				webhookClient.SetProxy(proxyURL)
				log.Info().Msg("Proxy configured for webhook delivery client")
			} else {
				log.Info().Msg("Webhook delivery client bypassing proxy")
			}
		}
	}
	clientManager.SetHTTPClient(userID, webhookClient)

	// Initialize S3 client if configured (needed when user reconnects after container restart - connectOnStartup only runs for connected=1)
	GetS3Manager().EnsureClientFromDB(userID)

	if client.Store.ID == nil {
		// No ID stored, new login
		qrChan, err := client.GetQRChannel(context.Background())
		if err != nil {
			// This error means that we're already logged in, so ignore it.
			if !errors.Is(err, whatsmeow.ErrQRStoreContainsID) {
				log.Error().Err(err).Msg("Failed to get QR channel")
				return
			}
		} else {
			err = client.Connect() // Must connect to generate QR code
			if err != nil {
				log.Error().Err(err).Msg("Failed to connect client")
				return
			}

			myuserinfo, found := userinfocache.Get(token)

			for evt := range qrChan {
				if evt.Event == "code" {
					// Display QR code in terminal (useful for testing/developing)
					// Skip in stdio mode to avoid breaking JSON-RPC
					if *logType != "json" && s.mode != Stdio {
						qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
						fmt.Println("QR code:\n", evt.Code)
					}
					// Store encoded/embeded base64 QR on database for retrieval with the /qr endpoint
					image, _ := qrcode.Encode(evt.Code, qrcode.Medium, 256)
					base64qrcode := "data:image/png;base64," + base64.StdEncoding.EncodeToString(image)
					sqlStmt := `UPDATE users SET qrcode=$1 WHERE id=$2`
					_, err := s.db.Exec(sqlStmt, base64qrcode, userID)
					if err != nil {
						log.Error().Err(err).Msg(sqlStmt)
					} else {
						if found {
							v := updateUserInfo(myuserinfo, "Qrcode", base64qrcode)
							userinfocache.Set(token, v, cache.NoExpiration)
							log.Info().Str("qrcode", base64qrcode).Msg("update cache userinfo with qr code")
						}
					}

					//send QR code with webhook
					postmap := make(map[string]interface{})
					postmap["event"] = evt.Event
					postmap["qrCodeBase64"] = base64qrcode
					postmap["type"] = "QR"

					sendEventWithWebHook(&mycli, postmap, "")

				} else if evt.Event == "timeout" {
					// Clear QR code from DB on timeout
					// Send webhook notifying QR timeout before cleanup
					postmap := make(map[string]interface{})
					postmap["event"] = evt.Event
					postmap["type"] = "QRTimeout"
					sendEventWithWebHook(&mycli, postmap, "")

					sqlStmt := `UPDATE users SET qrcode='' WHERE id=$1`
					_, err := s.db.Exec(sqlStmt, userID)
					if err != nil {
						log.Error().Err(err).Msg(sqlStmt)
					} else {
						if found {
							v := updateUserInfo(myuserinfo, "Qrcode", "")
							userinfocache.Set(token, v, cache.NoExpiration)
						}
					}
					log.Warn().Msg("QR timeout killing channel")
					clientManager.DeleteWhatsmeowClient(userID)
					clientManager.DeleteMyClient(userID)
					clientManager.DeleteHTTPClient(userID)
					signalKill(userID)
				} else if evt.Event == "success" {
					log.Info().Msg("QR pairing ok!")
					// Clear QR code after pairing
					sqlStmt := `UPDATE users SET qrcode='', connected=1 WHERE id=$1`
					_, err := s.db.Exec(sqlStmt, userID)
					if err != nil {
						log.Error().Err(err).Msg(sqlStmt)
					} else {
						if found {
							v := updateUserInfo(myuserinfo, "Qrcode", "")
							userinfocache.Set(token, v, cache.NoExpiration)
						}
					}
				} else if evt.Event == "passkey-request" {
					if evt.PasskeyRequest != nil {
						storePendingPasskey(userID, &PendingPasskeyState{
							Request: evt.PasskeyRequest,
							Client:  client,
						})
						postmap := make(map[string]interface{})
						postmap["event"] = "passkey-request"
						postmap["type"] = "PasskeyRequest"
						postmap["publicKey"] = evt.PasskeyRequest.PublicKey
						sendEventWithWebHook(&mycli, postmap, "")
						log.Info().Msg("Passkey request received, sent to frontend")
					}
				} else if evt.Event == "passkey-confirmation" {
					if evt.PasskeyConfirmation != nil {
						if evt.PasskeyConfirmation.SkipHandoffUX {
							log.Info().Msg("Passkey confirmation: SkipHandoffUX=true, auto-confirming")
							go func() {
								ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
								defer cancel()
								if err := client.SendPasskeyConfirmation(ctx); err != nil {
									log.Error().Err(err).Msg("Failed to auto-confirm passkey")
								} else {
									log.Info().Msg("Auto-confirmed passkey successfully")
								}
							}()
						} else {
							postmap := make(map[string]interface{})
							postmap["event"] = "passkey-confirmation"
							postmap["type"] = "PasskeyConfirmation"
							postmap["code"] = evt.PasskeyConfirmation.Code
							postmap["skipHandoffUX"] = evt.PasskeyConfirmation.SkipHandoffUX
							sendEventWithWebHook(&mycli, postmap, "")
							log.Info().Str("code", evt.PasskeyConfirmation.Code).Msg("Passkey confirmation code sent to frontend")
						}
					}
				} else if evt.Event == "error" {
					log.Error().Str("event", evt.Event).Interface("error", evt.Error).Msg("QR channel error")
					postmap := make(map[string]interface{})
					postmap["event"] = "error"
					postmap["type"] = "PairError"
					if evt.Error != nil {
						postmap["error"] = evt.Error.Error()
					}
					sendEventWithWebHook(&mycli, postmap, "")
				} else {
					log.Info().Str("event", evt.Event).Msg("Login event")
				}
			}
		}

	} else {
		// Already logged in, just connect
		log.Info().Msg("Already logged in, just connect")

		// Retry logic with linear backoff
		var lastErr error

		for attempt := 0; attempt < maxConnectionRetries; attempt++ {
			if attempt > 0 {
				waitTime := time.Duration(attempt) * connectionRetryBaseWait
				log.Warn().
					Int("attempt", attempt+1).
					Int("max_retries", maxConnectionRetries).
					Dur("wait_time", waitTime).
					Msg("Retrying connection after delay")
				time.Sleep(waitTime)
			}

			err = client.Connect()
			if err == nil {
				log.Info().
					Int("attempt", attempt+1).
					Msg("Successfully connected to WhatsApp")
				break
			}

			lastErr = err
			log.Warn().
				Err(err).
				Int("attempt", attempt+1).
				Int("max_retries", maxConnectionRetries).
				Msg("Failed to connect to WhatsApp")
		}

		if lastErr != nil {
			log.Error().
				Err(lastErr).
				Str("userid", userID).
				Int("attempts", maxConnectionRetries).
				Msg("Failed to connect to WhatsApp after all retry attempts")

			clientManager.DeleteWhatsmeowClient(userID)
			clientManager.DeleteMyClient(userID)
			clientManager.DeleteHTTPClient(userID)

			sqlStmt := `UPDATE users SET qrcode='', connected=0 WHERE id=$1`
			_, dbErr := s.db.Exec(sqlStmt, userID)
			if dbErr != nil {
				log.Error().Err(dbErr).Msg("Failed to update user status after connection error")
			}

			// Use the existing mycli instance from outer scope
			postmap := make(map[string]interface{})
			postmap["event"] = "ConnectFailure"
			postmap["error"] = lastErr.Error()
			postmap["type"] = "ConnectFailure"
			postmap["attempts"] = maxConnectionRetries
			postmap["reason"] = "Failed to connect after retry attempts"
			sendEventWithWebHook(&mycli, postmap, "")

			return
		}
	}

	// Keep the session goroutine alive until a kill signal arrives. Block on the
	// channel (passed in directly, so this goroutine always owns its own channel
	// even if a reconnect replaces the map entry) instead of polling — this parks
	// the goroutine with zero CPU and no per-second mutex access.
	<-kill
	log.Info().Str("userid", userID).Msg("Received kill signal")
	client.Disconnect()
	clientManager.DeleteWhatsmeowClient(userID)
	clientManager.DeleteMyClient(userID)
	clientManager.DeleteHTTPClient(userID)
	if _, err := s.db.Exec(`UPDATE users SET qrcode='', connected=0 WHERE id=$1`, userID); err != nil {
		log.Error().Err(err).Msg("failed to mark user disconnected on kill")
	}
	deleteKillChannel(userID, kill)
}

func fileToBase64(filepath string) (string, string, error) {
	data, err := os.ReadFile(filepath)
	if err != nil {
		return "", "", err
	}
	mimeType := http.DetectContentType(data)
	return base64.StdEncoding.EncodeToString(data), mimeType, nil
}

// sendOnDemandAndWait sends an on-demand request and waits for the ON_DEMAND response.
// Returns true if a response was received, false on timeout.
func (mycli *MyClient) sendOnDemandAndWait(requestJID types.JID, anchor AnchorCandidate, timeout time.Duration) bool {
	msgInfo := &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     requestJID,
			IsFromMe: anchor.FromMe,
			IsGroup:  false,
		},
		ID:        anchor.ID,
		Timestamp: time.Unix(anchor.TS, 0),
	}

	historyMsg := mycli.WAClient.BuildHistorySyncRequest(msgInfo, 500)
	if historyMsg == nil {
		return false
	}

	// Drain any stale responses before sending
	for {
		select {
		case <-mycli.onDemandResponse:
		default:
			goto drained
		}
	}
drained:

	_, err := mycli.WAClient.SendMessage(
		context.Background(),
		mycli.WAClient.Store.ID.ToNonAD(),
		historyMsg,
		whatsmeow.SendRequestExtra{Peer: true},
	)
	if err != nil {
		log.Warn().Err(err).Str("chatJID", requestJID.String()).Msg("Failed to send on-demand sync request")
		return false
	}

	log.Info().
		Str("requestJID", requestJID.String()).
		Str("anchorID", anchor.ID).
		Int64("anchorTS", anchor.TS).
		Bool("anchorFromMe", anchor.FromMe).
		Msg("On-demand request sent, waiting for response")

	select {
	case <-mycli.onDemandResponse:
		return true
	case <-time.After(timeout):
		return false
	}
}

// startBackfillLoop queries incomplete conversations and dispatches them to a pool
// of workers that each run send-one-wait-for-response on-demand sync requests.
func (mycli *MyClient) startBackfillLoop() {
	if mycli.userID == "" {
		return
	}

	const (
		numWorkers      = 3
		responseTimeout = 10 * time.Second
	)

	for {
		incomplete, err := mycli.s.getIncompleteConversations(mycli.userID)
		if err != nil {
			log.Error().Err(err).Str("userID", mycli.userID).Msg("Failed to query incomplete conversations")
			return
		}

		if len(incomplete) == 0 {
			log.Info().Str("userID", mycli.userID).Msg("All conversations synced or failed, backfill complete")
			return
		}

		// Filter to actionable conversations and resolve JIDs
		type backfillJob struct {
			conv       ConversationSyncStatus
			requestJID types.JID
		}
		var jobs []backfillJob
		skipped := 0
		markFailed := func(userID, chatJID, reason string) {
			mycli.s.db.Exec(`UPDATE conversation_sync_status SET sync_phase='failed', failure_reason=$3, updated_at=NOW() WHERE user_id=$1 AND chat_jid=$2`,
				userID, chatJID, reason)
		}
		for _, conv := range incomplete {
			chatJID, err := types.ParseJID(conv.ChatJID)
			if err != nil {
				markFailed(mycli.userID, conv.ChatJID, "invalid_jid")
				skipped++
				continue
			}
			if chatJID.Server == types.GroupServer || chatJID.Server == types.BroadcastServer {
				skipped++
				continue
			}
			if conv.OldestSyncedMsgID == nil || conv.OldestSyncedMsgTS == nil {
				markFailed(mycli.userID, conv.ChatJID, "no_anchor")
				skipped++
				continue
			}
			requestJID := chatJID
			if chatJID.Server == types.HiddenUserServer {
				pnJID, err := mycli.WAClient.Store.LIDs.GetPNForLID(context.Background(), chatJID)
				if err != nil || pnJID.IsEmpty() {
					markFailed(mycli.userID, conv.ChatJID, "lid_unresolvable")
					skipped++
					continue
				}
				requestJID = pnJID
			}
			jobs = append(jobs, backfillJob{conv: conv, requestJID: requestJID})
		}

		log.Info().Str("userID", mycli.userID).
			Int("total", len(incomplete)).
			Int("actionable", len(jobs)).
			Int("skipped", skipped).
			Msg("Backfill loop: dispatching to worker pool")

		if len(jobs) == 0 {
			return
		}

		mycli.s.startSyncPhase(mycli.userID, "on_demand_backfill")

		jobCh := make(chan backfillJob, len(jobs))
		for _, j := range jobs {
			jobCh <- j
		}
		close(jobCh)

		var mu sync.Mutex
		succeeded := 0
		failed := 0

		var wg sync.WaitGroup
		for w := 0; w < numWorkers; w++ {
			wg.Add(1)
			go func(workerID int) {
				defer wg.Done()
				for job := range jobCh {
					if mycli.WAClient == nil || !mycli.WAClient.IsConnected() {
						return
					}

					chatName := ""
					if job.conv.ChatName != nil {
						chatName = *job.conv.ChatName
					}

					anchor := AnchorCandidate{
						ID:     *job.conv.OldestSyncedMsgID,
						TS:     *job.conv.OldestSyncedMsgTS,
						FromMe: job.conv.OldestSyncedMsgFromMe,
					}

					log.Info().
						Int("worker", workerID).
						Str("chatJID", job.conv.ChatJID).
						Str("requestJID", job.requestJID.String()).
						Str("chatName", chatName).
						Str("anchorID", anchor.ID).
						Int64("anchorTS", anchor.TS).
						Msg("Sending on-demand sync request")

					// Record on-demand attempt and start time
					mycli.s.db.Exec(`UPDATE conversation_sync_status SET ondemand_attempts = ondemand_attempts + 1, ondemand_started_at = COALESCE(ondemand_started_at, NOW()), updated_at=NOW() WHERE user_id=$1 AND chat_jid=$2`,
						mycli.userID, job.conv.ChatJID)

					if mycli.sendOnDemandAndWait(job.requestJID, anchor, responseTimeout) {
						log.Info().
							Int("worker", workerID).
							Str("chatJID", job.conv.ChatJID).
							Msg("On-demand sync response received")
						mycli.s.db.Exec(`UPDATE conversation_sync_status SET ondemand_finished_at=NOW(), updated_at=NOW() WHERE user_id=$1 AND chat_jid=$2`,
							mycli.userID, job.conv.ChatJID)
						mu.Lock()
						succeeded++
						mu.Unlock()
					} else {
						log.Warn().
							Int("worker", workerID).
							Str("chatJID", job.conv.ChatJID).
							Msg("No response, marking failed")
						mycli.s.db.Exec(`UPDATE conversation_sync_status SET sync_phase='failed', failure_reason='timeout', ondemand_finished_at=NOW(), updated_at=NOW() WHERE user_id=$1 AND chat_jid=$2`,
							mycli.userID, job.conv.ChatJID)
						mu.Lock()
						failed++
						mu.Unlock()
					}

					time.Sleep(1 * time.Second)
				}
			}(w)
		}
		wg.Wait()

		mycli.s.finishSyncPhase(mycli.userID, "on_demand_backfill", succeeded+failed, 0)

		log.Info().
			Str("userID", mycli.userID).
			Int("succeeded", succeeded).
			Int("failed", failed).
			Int("skipped", skipped).
			Msg("Backfill loop pass complete")

		if succeeded == 0 {
			log.Info().Str("userID", mycli.userID).Msg("No successful syncs this pass, stopping backfill")
			return
		}

		time.Sleep(3 * time.Second)
	}
}

func (mycli *MyClient) myEventHandler(rawEvt interface{}) {
	txtid := mycli.userID
	postmap := make(map[string]interface{})
	postmap["event"] = rawEvt
	dowebhook := 0
	path := ""

	switch evt := rawEvt.(type) {
	case *events.AppStateSyncComplete:
		if len(mycli.WAClient.Store.PushName) > 0 && evt.Name == appstate.WAPatchCriticalBlock {
			err := mycli.WAClient.SendPresence(context.Background(), types.PresenceAvailable)
			if err != nil {
				log.Warn().Err(err).Msg("Failed to send available presence")
			} else {
				log.Info().Msg("Marked self as available")
			}
		}
	case *events.Connected, *events.PushNameSetting:
		postmap["type"] = "Connected"
		dowebhook = 1
		if len(mycli.WAClient.Store.PushName) == 0 {
			break
		}
		// Send presence available when connecting and when the pushname is changed.
		// This makes sure that outgoing messages always have the right pushname.
		err := mycli.WAClient.SendPresence(context.Background(), types.PresenceAvailable)
		if err != nil {
			log.Warn().Err(err).Msg("Failed to send available presence")
		} else {
			log.Info().Msg("Marked self as available")
		}
		sqlStmt := `UPDATE users SET connected=1 WHERE id=$1`
		_, err = mycli.db.Exec(sqlStmt, mycli.userID)
		if err != nil {
			log.Error().Err(err).Msg(sqlStmt)
			return
		}
	case *events.PairSuccess:
		log.Info().Str("userid", mycli.userID).Str("token", mycli.token).Str("ID", evt.ID.String()).Str("BusinessName", evt.BusinessName).Str("Platform", evt.Platform).Msg("QR Pair Success")
		jid := evt.ID
		sqlStmt := `UPDATE users SET jid=$1 WHERE id=$2`
		_, err := mycli.db.Exec(sqlStmt, jid, mycli.userID)
		if err != nil {
			log.Error().Err(err).Msg(sqlStmt)
			return
		}

		postmap["type"] = "PairSuccess"
		dowebhook = 1

		myuserinfo, found := userinfocache.Get(mycli.token)
		if !found {
			log.Warn().Msg("No user info cached on pairing?")
		} else {
			txtid = myuserinfo.(Values).Get("Id")
			token := myuserinfo.(Values).Get("Token")
			v := updateUserInfo(myuserinfo, "Jid", fmt.Sprintf("%s", jid))
			userinfocache.Set(token, v, cache.NoExpiration)
			log.Info().Str("jid", jid.String()).Str("userid", txtid).Str("token", token).Msg("User information set")
		}

		// Start backfill loop after passive sync has time to complete
		go func() {
			// Wait for passive sync (INITIAL_BOOTSTRAP -> RECENT -> FULL) to deliver
			// The FULL sync typically arrives ~10s after pairing
			time.Sleep(60 * time.Second)

			log.Info().
				Str("userID", mycli.userID).
				Msg("Post-pairing delay complete, starting backfill loop")

			mycli.startBackfillLoop()
		}()
	case *events.StreamReplaced:
		log.Info().Msg("Received StreamReplaced event")
		return
	case *events.Message:

		// Check for FULL_HISTORY_SYNC_ON_DEMAND response
		if protoMsg := evt.Message.GetProtocolMessage(); protoMsg != nil {
			if peerResp := protoMsg.GetPeerDataOperationRequestResponseMessage(); peerResp != nil {
				if peerResp.GetPeerDataOperationRequestType() == waE2E.PeerDataOperationRequestType_FULL_HISTORY_SYNC_ON_DEMAND {
					for _, result := range peerResp.GetPeerDataOperationResult() {
						resp := result.GetFullHistorySyncOnDemandRequestResponse()
						if resp != nil {
							requestID := ""
							if meta := resp.GetRequestMetadata(); meta != nil {
								requestID = meta.GetRequestID()
							}
							log.Info().
								Str("userID", mycli.userID).
								Str("requestID", requestID).
								Int32("responseCode", int32(resp.GetResponseCode())).
								Str("responseCodeName", resp.GetResponseCode().String()).
								Msg("Received FULL_HISTORY_SYNC_ON_DEMAND response")
						}
					}
				}
			}
		}

		var s3Config struct {
			Enabled       string `db:"s3_enabled"`
			MediaDelivery string `db:"media_delivery"`
		}

		lastMessageCache.Set(mycli.userID, &evt.Info, cache.DefaultExpiration)
		myuserinfo, found := userinfocache.Get(mycli.token)
		if !found {
			err := mycli.db.Get(&s3Config, "SELECT CASE WHEN s3_enabled = 1 THEN 'true' ELSE 'false' END AS s3_enabled, media_delivery FROM users WHERE id = $1", txtid)
			if err != nil {
				log.Error().Err(err).Msg("onMessage Failed to get S3 config from DB as it was not on cache")
				s3Config.Enabled = "false"
				s3Config.MediaDelivery = "base64"
			}
		} else {
			s3Config.Enabled = myuserinfo.(Values).Get("S3Enabled")
			s3Config.MediaDelivery = myuserinfo.(Values).Get("MediaDelivery")
		}

		// Lazy init S3 client if needed (handles reconnect-after-restart when connectOnStartup skipped this user)
		if s3Config.Enabled == "true" && (s3Config.MediaDelivery == "s3" || s3Config.MediaDelivery == "both") {
			ensureS3ClientForUser(txtid)
		}

		postmap["type"] = "Message"
		dowebhook = 1
		metaParts := []string{fmt.Sprintf("pushname: %s", evt.Info.PushName), fmt.Sprintf("timestamp: %s", evt.Info.Timestamp)}
		if evt.Info.Type != "" {
			metaParts = append(metaParts, fmt.Sprintf("type: %s", evt.Info.Type))
		}
		if evt.Info.Category != "" {
			metaParts = append(metaParts, fmt.Sprintf("category: %s", evt.Info.Category))
		}
		if evt.IsViewOnce {
			metaParts = append(metaParts, "view once")
		}
		if evt.IsViewOnce {
			metaParts = append(metaParts, "ephemeral")
		}

		log.Info().Str("id", evt.Info.ID).Str("source", evt.Info.SourceString()).Str("parts", strings.Join(metaParts, ", ")).Msg("Message Received")

		// If this is a poll vote, decrypt the E2E-encrypted payload so the
		// webhook can expose which options were selected. Votes arrive as
		// SHA-256 hashes of the option text; we match those back to the
		// plaintext options remembered at send time (see SendPoll in
		// handlers.go). If the session was restarted between send and vote
		// we cannot resolve plaintext; hashes are still emitted so the
		// consumer can perform matching itself if it has stored options.
		if evt.Message.GetPollUpdateMessage() != nil {
			pollMsgID := evt.Message.GetPollUpdateMessage().GetPollCreationMessageKey().GetID()

			pollVote, perr := mycli.WAClient.DecryptPollVote(context.Background(), evt)
			if perr != nil {
				log.Warn().Err(perr).Str("pollMsgID", pollMsgID).Msg("DecryptPollVote failed")
			}

			if perr == nil && pollVote != nil {
				hashes := pollVote.GetSelectedOptions()
				hashB64 := make([]string, 0, len(hashes))
				for _, h := range hashes {
					hashB64 = append(hashB64, base64.StdEncoding.EncodeToString(h))
				}

				selected := make([]string, 0, len(hashes))
				if stored := clientManager.GetPollOptions(mycli.userID, pollMsgID); len(stored) > 0 {
					optionsByHash := make(map[string]string, len(stored))
					for _, opt := range stored {
						sum := sha256.Sum256([]byte(opt))
						optionsByHash[string(sum[:])] = opt
					}
					for _, h := range hashes {
						if opt, found := optionsByHash[string(h)]; found {
							selected = append(selected, opt)
						}
					}
				}

				postmap["pollVote"] = map[string]interface{}{
					"pollCreationMsgID": pollMsgID,
					"selectedOptions":   selected,
					"selectedHashesB64": hashB64,
				}
			}
		}

		if encMessage := evt.Message.GetSecretEncryptedMessage(); encMessage != nil {
			decrypted, derr := mycli.WAClient.DecryptSecretEncryptedMessage(context.Background(), evt)
			if derr != nil {
				log.Warn().
					Err(derr).
					Str("messageID", evt.Info.ID).
					Str("secretEncType", encMessage.GetSecretEncType().String()).
					Msg("DecryptSecretEncryptedMessage failed")
			} else if decrypted != nil {
				log.Info().
					Str("messageID", evt.Info.ID).
					Str("secretEncType", encMessage.GetSecretEncType().String()).
					Msg("Decrypted secretEncryptedMessage; swapping evt.Message")
				evt.Message = decrypted
			}
		}

		if !*skipMedia {

			isIncoming := !evt.Info.IsFromMe
			chatJID := evt.Info.Sender.String()
			if evt.Info.IsGroup {
				chatJID = evt.Info.Chat.String()
			}

			s3cfg := mediaS3Config{
				Enabled:       s3Config.Enabled,
				MediaDelivery: s3Config.MediaDelivery,
			}

			if img := evt.Message.GetImageMessage(); img != nil {
				mycli.processMedia(img, img.GetMimetype(), ".jpg",
					downloadTimeoutImage, isIncoming, chatJID,
					evt.Info.ID, s3cfg, postmap, nil)
			}

			if audio := evt.Message.GetAudioMessage(); audio != nil {
				mycli.processMedia(audio, audio.GetMimetype(), ".ogg",
					downloadTimeoutAudio, isIncoming, chatJID,
					evt.Info.ID, s3cfg, postmap, nil)
			}

			if doc := evt.Message.GetDocumentMessage(); doc != nil {
				ext := ".bin"
				if doc.FileName != nil {
					ext = filepath.Ext(*doc.FileName)
				}
				mycli.processMedia(doc, doc.GetMimetype(), ext,
					downloadTimeoutDocument, isIncoming, chatJID,
					evt.Info.ID, s3cfg, postmap, nil)
			}

			if video := evt.Message.GetVideoMessage(); video != nil {
				mycli.processMedia(video, video.GetMimetype(), ".mp4",
					downloadTimeoutVideo, isIncoming, chatJID,
					evt.Info.ID, s3cfg, postmap, nil)
			}

			if sticker := evt.Message.GetStickerMessage(); sticker != nil {
				mycli.processMedia(sticker, sticker.GetMimetype(), ".webp",
					downloadTimeoutSticker, isIncoming, chatJID,
					evt.Info.ID, s3cfg, postmap, map[string]interface{}{
						"isSticker":       true,
						"stickerAnimated": sticker.GetIsAnimated(),
					})
			}
		}

		// Save message to history regardless of skipMedia setting
		// Get user's history setting from cache
		var historyLimit int
		userinfo, found := userinfocache.Get(mycli.token)
		if found {
			historyStr := userinfo.(Values).Get("History")
			historyLimit, _ = strconv.Atoi(historyStr)
		} else {
			log.Warn().Str("userID", mycli.userID).Msg("User info not found in cache, skipping history")
			historyLimit = 0
		}

		if historyLimit > 0 {
			messageType := "text"
			textContent := ""
			mediaLink := ""
			caption := ""
			replyToMessageID := ""

			// Check for delete messages first
			if protocolMsg := evt.Message.GetProtocolMessage(); protocolMsg != nil && protocolMsg.GetType() == 0 {
				messageType = "delete"
				if protocolMsg.GetKey() != nil {
					textContent = protocolMsg.GetKey().GetID() // Store the deleted message ID
				}
				log.Info().Str("deletedMessageID", textContent).Str("messageID", evt.Info.ID).Msg("Delete message detected")
				// Check for reactions
			} else if reaction := evt.Message.GetReactionMessage(); reaction != nil {
				messageType = "reaction"
				replyToMessageID = reaction.GetKey().GetID()
				textContent = reaction.GetText() // This will be the emoji
			} else if img := evt.Message.GetImageMessage(); img != nil {
				messageType = "image"
				caption = img.GetCaption()
			} else if video := evt.Message.GetVideoMessage(); video != nil {
				messageType = "video"
				caption = video.GetCaption()
			} else if audio := evt.Message.GetAudioMessage(); audio != nil {
				messageType = "audio"
			} else if doc := evt.Message.GetDocumentMessage(); doc != nil {
				messageType = "document"
				caption = doc.GetCaption()
			} else if sticker := evt.Message.GetStickerMessage(); sticker != nil {
				messageType = "sticker"
			} else if contact := evt.Message.GetContactMessage(); contact != nil {
				messageType = "contact"
				textContent = contact.GetDisplayName()
			} else if location := evt.Message.GetLocationMessage(); location != nil {
				messageType = "location"
				textContent = location.GetName()
			}

			// Extract text content for non-reaction and non-delete messages
			if messageType != "reaction" && messageType != "delete" {
				if conv := evt.Message.GetConversation(); conv != "" {
					textContent = conv
				} else if ext := evt.Message.GetExtendedTextMessage(); ext != nil {
					textContent = ext.GetText()
					// Check if this is a reply to another message
					if contextInfo := ext.GetContextInfo(); contextInfo != nil && contextInfo.GetStanzaID() != "" {
						replyToMessageID = contextInfo.GetStanzaID()
					}
				} else {
					textContent = caption
				}

				// Set default text content for media messages without captions
				if textContent == "" {
					switch messageType {
					case "image":
						textContent = ":image:"
					case "video":
						textContent = ":video:"
					case "audio":
						textContent = ":audio:"
					case "document":
						textContent = ":document:"
					case "sticker":
						textContent = ":sticker:"
					case "contact":
						if textContent == "" {
							textContent = ":contact:"
						}
					case "location":
						if textContent == "" {
							textContent = ":location:"
						}
					}
				}
			}

			// Check for replies in regular conversation messages too
			if messageType == "text" && replyToMessageID == "" {
				// For regular text messages, check if there's context info indicating a reply
				// This might be available in the message context
				if conv := evt.Message.GetConversation(); conv != "" {
					// Check if the message has reply context (this depends on WhatsApp message structure)
					// For now, we'll rely on ExtendedTextMessage for reply detection
				}
			}

			// Try to get media link from S3 data if available
			if s3Data, ok := postmap["s3"].(map[string]interface{}); ok {
				if url, ok := s3Data["url"].(string); ok {
					mediaLink = url
				}
			}

			// Only save if there's meaningful content (including delete messages)
			if textContent != "" || mediaLink != "" || (messageType != "text" && messageType != "reaction") || messageType == "delete" {
				// Serializar evt para JSON
				evtJSON, err := json.Marshal(evt)
				if err != nil {
					log.Error().Err(err).Msg("Failed to marshal event to JSON")
					evtJSON = []byte("{}")
				}

				err = mycli.s.saveMessageToHistory(
					mycli.userID,
					evt.Info.Chat.String(),
					evt.Info.Sender.String(),
					evt.Info.ID,
					evt.Info.Timestamp,
					messageType,
					textContent,
					mediaLink,
					replyToMessageID,
					string(evtJSON),
					"live",
				)
				if err != nil {
					log.Error().Err(err).Msg("Failed to save message to history")
				} else {
					err = mycli.s.trimMessageHistory(mycli.userID, evt.Info.Chat.String(), historyLimit)
					if err != nil {
						log.Error().Err(err).Msg("Failed to trim message history")
					}
				}
			} else {
				log.Debug().Str("messageType", messageType).Str("messageID", evt.Info.ID).Msg("Skipping empty message from history")
			}
		}

	case *events.Receipt:
		postmap["type"] = "ReadReceipt"
		dowebhook = 1
		//if evt.Type == events.ReceiptTypeRead || evt.Type == events.ReceiptTypeReadSelf {
		if evt.Type == types.ReceiptTypeRead || evt.Type == types.ReceiptTypeReadSelf {
			log.Info().Strs("id", evt.MessageIDs).Str("source", evt.SourceString()).Str("timestamp", fmt.Sprintf("%v", evt.Timestamp)).Msg("Message was read")
			//if evt.Type == events.ReceiptTypeRead {
			if evt.Type == types.ReceiptTypeRead {
				postmap["state"] = "Read"
			} else {
				postmap["state"] = "ReadSelf"
			}
			//} else if evt.Type == events.ReceiptTypeDelivered {
		} else if evt.Type == types.ReceiptTypeDelivered {
			postmap["state"] = "Delivered"
			log.Info().Str("id", evt.MessageIDs[0]).Str("source", evt.SourceString()).Str("timestamp", fmt.Sprintf("%v", evt.Timestamp)).Msg("Message delivered")
		} else {
			// Discard webhooks for inactive or other delivery types
			return
		}
	case *events.Presence:
		postmap["type"] = "Presence"
		dowebhook = 1
		postmap["from"] = evt.From.String()
		if evt.Unavailable {
			postmap["state"] = "offline"
			if evt.LastSeen.IsZero() {
				log.Info().Str("from", evt.From.String()).Msg("User is now offline")
			} else {
				postmap["last_seen"] = evt.LastSeen.Unix()
				log.Info().Str("from", evt.From.String()).Str("lastSeen", fmt.Sprintf("%v", evt.LastSeen)).Msg("User is now offline")
			}
		} else {
			postmap["state"] = "online"
			log.Info().Str("from", evt.From.String()).Msg("User is now online")
		}
	case *events.HistorySync:
		postmap["type"] = "HistorySync"
		dowebhook = 1
		// Save HistorySync messages to message_history table
		if len(evt.Data.CallLogRecords) > 0 {
			log.Info().Msg("Found log records")
		}
		if evt.Data != nil && evt.Data.Conversations != nil {
			for _, con := range evt.Data.Conversations {
				if con.GetID() == "149250751127700@lid" {
					log.Info().Msg("Call conversation found")
				}
			}
			go func() {
				// Determine sync source for message_history tracking
				msgSyncSource := "unknown"
				switch evt.Data.GetSyncType() {
				case waHistorySync.HistorySync_INITIAL_BOOTSTRAP:
					msgSyncSource = "bootstrap"
				case waHistorySync.HistorySync_RECENT:
					msgSyncSource = "recent"
				case waHistorySync.HistorySync_FULL:
					msgSyncSource = "full"
				case waHistorySync.HistorySync_ON_DEMAND:
					msgSyncSource = "on_demand"
				}

				mycli.s.startSyncPhase(mycli.userID, msgSyncSource)

				// Get the account owner's JID for messages sent by the instance
				accountOwnerJID := ""
				if mycli.WAClient.Store != nil && mycli.WAClient.Store.ID != nil {
					accountOwnerJID = mycli.WAClient.Store.ID.ToNonAD().String()
				}

				savedCount := 0
				for _, conv := range evt.Data.Conversations {
					if conv == nil || conv.ID == nil || conv.Messages == nil {
						continue
					}

					chatJID, err := types.ParseJID(*conv.ID)
					if err != nil {
						log.Warn().Err(err).Str("convID", *conv.ID).Msg("Failed to parse conversation JID in HistorySync")
						continue
					}

					for _, msg := range conv.Messages {
						if msg == nil || msg.Message == nil {
							continue
						}

						// Extract message data
						messageKey := msg.Message.GetKey()
						if messageKey == nil {
							continue
						}

						messageID := messageKey.GetID()
						if messageID == "" {
							continue
						}

						// Determine sender - never use "me", always use actual JID
						// Use GetFromMe() from MessageKey to determine if message is from account owner
						// This is more reliable than checking GetParticipant()
						isFromMe := messageKey.GetFromMe()
						var senderJID string

						if isFromMe {
							// Message from account owner
							senderJID = accountOwnerJID
							if senderJID == "" {
								// Fallback: use "me" if account owner JID is not available
								senderJID = "me"
								log.Warn().Str("messageID", messageID).Msg("accountOwnerJID is not available for a message from me, using 'me' as senderJID")
							}
						} else {
							// Message from someone else
							participantJID := messageKey.GetParticipant()
							if participantJID == "" {
								participantJID = msg.Message.GetParticipant()
							}
							if chatJID.Server == types.GroupServer || chatJID.Server == types.BroadcastServer {
								// Group message: use participant JID
								senderJID = participantJID
							} else {
								// Direct message: sender is the chat itself (chat_jid)
								senderJID = chatJID.String()
							}
						}

						// If senderJID is still empty, skip this message
						if senderJID == "" {
							if b, err := json.Marshal(msg); err != nil {
								log.Error().Err(err).Str("messageID", messageID).Msg("Failed to marshal history sync message")
							} else {
								log.Warn().Str("messageID", messageID).Str("message", string(b)).Msg("Cannot determine sender JID, skipping message")
							}
							continue
						}

						// Get message content
						message := msg.Message.GetMessage()
						if message == nil {
							continue
						}

						// Extract message type and content
						messageType := "unknown"
						textContent := ""
						mediaLink := ""
						quotedMessageID := ""

						if message.GetConversation() != "" {
							messageType = "text"
							textContent = message.GetConversation()
						} else if ext := message.GetExtendedTextMessage(); ext != nil {
							messageType = "text"
							textContent = ext.GetText()
							if contextInfo := ext.GetContextInfo(); contextInfo != nil {
								quotedMessageID = contextInfo.GetStanzaID()
							}
						} else if img := message.GetImageMessage(); img != nil {
							messageType = "image"
							textContent = img.GetCaption()
						} else if vid := message.GetVideoMessage(); vid != nil {
							messageType = "video"
							textContent = vid.GetCaption()
						} else if audio := message.GetAudioMessage(); audio != nil {
							messageType = "audio"
						} else if doc := message.GetDocumentMessage(); doc != nil {
							messageType = "document"
							textContent = doc.GetCaption()
						} else if sticker := message.GetStickerMessage(); sticker != nil {
							messageType = "sticker"
						} else if location := message.GetLocationMessage(); location != nil {
							messageType = "location"
							textContent = location.GetName()
						} else if contact := message.GetContactMessage(); contact != nil {
							messageType = "contact"
							textContent = contact.GetDisplayName()
						} else if buttons := message.GetButtonsResponseMessage(); buttons != nil {
							messageType = "buttons_response"
							textContent = buttons.GetSelectedButtonID()
						} else if list := message.GetListResponseMessage(); list != nil {
							messageType = "list_response"
							textContent = list.GetSingleSelectReply().GetSelectedRowID()
						} else if reaction := message.GetReactionMessage(); reaction != nil {
							messageType = "reaction"
							textContent = reaction.GetText()
							if key := reaction.GetKey(); key != nil {
								quotedMessageID = key.GetID()
							}
						}

						// Set default text for media messages without captions
						if textContent == "" && messageType != "text" && messageType != "reaction" && messageType != "delete" {
							switch messageType {
							case "image":
								textContent = ":image:"
							case "video":
								textContent = ":video:"
							case "audio":
								textContent = ":audio:"
							case "document":
								textContent = ":document:"
							case "sticker":
								textContent = ":sticker:"
							case "contact":
								textContent = ":contact:"
							case "location":
								textContent = ":location:"
							}
						}

						// Get message timestamp
						msgTimestamp := time.Now()
						if timestamp := msg.Message.GetMessageTimestamp(); timestamp > 0 {
							msgTimestamp = time.Unix(int64(timestamp), 0)
						}

						// Parse sender JID for MessageInfo
						var senderJIDForInfo types.JID
						if isFromMe {
							if accountOwnerJID != "" {
								var pErr error
								senderJIDForInfo, pErr = types.ParseJID(accountOwnerJID)
								if pErr != nil {
									log.Warn().Err(pErr).Str("accountOwnerJID", accountOwnerJID).Msg("Failed to parse account owner JID in HistorySync")
								}
							}
						} else {
							if chatJID.Server == types.GroupServer || chatJID.Server == types.BroadcastServer {
								// Group: use participant JID
								participant := messageKey.GetParticipant()
								if participant != "" {
									var pErr error
									senderJIDForInfo, pErr = types.ParseJID(participant)
									if pErr != nil {
										log.Warn().Err(pErr).Str("participantJID", participant).Msg("Failed to parse participant JID in HistorySync")
									}
								}
							} else {
								// Direct message: sender is the chat
								senderJIDForInfo = chatJID
							}
						}

						// Try to get PushName from store if available
						pushName := ""
						if !isFromMe && senderJIDForInfo.User != "" {
							if mycli.WAClient != nil && mycli.WAClient.Store != nil {
								if contact, err := mycli.WAClient.Store.Contacts.GetContact(context.Background(), senderJIDForInfo); err == nil {
									pushName = contact.PushName
								}
							}
						}

						// Create MessageInfo structure matching events.Message format
						messageInfo := types.MessageInfo{
							MessageSource: types.MessageSource{
								Chat:     chatJID,
								Sender:   senderJIDForInfo,
								IsFromMe: isFromMe,
								IsGroup:  chatJID.Server == types.GroupServer || chatJID.Server == types.BroadcastServer,
							},
							ID:        messageID,
							Timestamp: msgTimestamp,
							Type:      messageType,
							PushName:  pushName,
						}

						// Create events.Message-like structure for datajson
						// This matches the format used in regular message events
						// RawMessage should be the full waE2E.Message structure
						messageEvent := map[string]interface{}{
							"Info":                  messageInfo,
							"Message":               message,
							"IsEphemeral":           false,
							"IsViewOnce":            false,
							"IsViewOnceV2":          false,
							"IsViewOnceV2Extension": false,
							"IsDocumentWithCaption": false,
							"IsLottieSticker":       false,
							"IsBotInvoke":           false,
							"IsEdit":                false,
							"SourceWebMsg":          nil,
							"UnavailableRequestID":  "",
							"RetryCount":            0,
							"NewsletterMeta":        nil,
							"RawMessage":            msg.Message,
						}

						// Serialize to JSON for datajson field
						evtJSON, err := json.Marshal(messageEvent)
						if err != nil {
							log.Error().Err(err).Msg("Failed to marshal HistorySync message event to JSON")
							evtJSON = []byte("{}")
						}

						// Save message to history
						// Only save if there's meaningful content
						// if textContent != "" || mediaLink != "" || (messageType != "text" && messageType != "reaction") {
						err = mycli.s.saveMessageToHistory(
							mycli.userID,
							chatJID.String(),
							senderJID,
							messageID,
							msgTimestamp,
							messageType,
							textContent,
							mediaLink,
							quotedMessageID,
							string(evtJSON),
							msgSyncSource,
						)
						if err != nil {
							log.Error().Err(err).
								Str("userID", mycli.userID).
								Str("chatJID", chatJID.String()).
								Str("messageID", messageID).
								Msg("Failed to save HistorySync message to history")
						} else {
							savedCount++
						}
						// }
					}
				}

				if savedCount > 0 {
					log.Info().
						Str("userID", mycli.userID).
						Int("savedCount", savedCount).
						Msg("Saved HistorySync messages to message_history")
				}

				// Track per-conversation sync status
				if mycli.s.db.DriverName() == "postgres" {
					syncType := evt.Data.GetSyncType()
					syncPhase := "pending"
					switch syncType {
					case waHistorySync.HistorySync_INITIAL_BOOTSTRAP:
						syncPhase = "bootstrap"
					case waHistorySync.HistorySync_RECENT:
						syncPhase = "recent"
					case waHistorySync.HistorySync_FULL:
						syncPhase = "full"
					case waHistorySync.HistorySync_ON_DEMAND:
						syncPhase = "on_demand"
					}

					for _, conv := range evt.Data.Conversations {
						if conv == nil || conv.ID == nil {
							continue
						}

						transferType := int(conv.GetEndOfHistoryTransferType())
						displayName := conv.GetName()
						if displayName == "" {
							displayName = conv.GetDisplayName()
						}

						var oldestMsgID, newestMsgID *string
						var oldestMsgTS, newestMsgTS *int64
						oldestFromMe := false
						for _, msg := range conv.Messages {
							if msg == nil || msg.Message == nil || msg.Message.GetKey() == nil {
								continue
							}
							ts := int64(msg.Message.GetMessageTimestamp())
							msgID := msg.Message.GetKey().GetID()
							if ts == 0 || msgID == "" {
								continue
							}
							if oldestMsgTS == nil || ts < *oldestMsgTS {
								oldestMsgID = &msgID
								oldestMsgTS = &ts
								oldestFromMe = msg.Message.GetKey().GetFromMe()
							}
							if newestMsgTS == nil || ts > *newestMsgTS {
								newestMsgID = &msgID
								newestMsgTS = &ts
							}
						}

						phase := syncPhase
						if transferType == int(waHistorySync.Conversation_COMPLETE_AND_NO_MORE_MESSAGE_REMAIN_ON_PRIMARY) {
							phase = "complete"
						} else if oldestMsgTS != nil {
							boundary := time.Now().AddDate(0, 0, -3650).Unix()
							if *oldestMsgTS <= boundary {
								phase = "complete"
							}
						}

						if displayName == "" {
							chatJIDParsed, parseErr := types.ParseJID(*conv.ID)
							if parseErr == nil {
								// Try contact store (push name, address book, business name)
								contactInfo, contactErr := mycli.WAClient.Store.Contacts.GetContact(context.Background(), chatJIDParsed)
								if contactErr == nil && contactInfo.Found {
									switch {
									case contactInfo.FullName != "":
										displayName = contactInfo.FullName
									case contactInfo.PushName != "":
										displayName = contactInfo.PushName
									case contactInfo.BusinessName != "":
										displayName = contactInfo.BusinessName
									case contactInfo.FirstName != "":
										displayName = contactInfo.FirstName
									}
								}
								// For LID JIDs, also try the resolved phone-number JID's contact
								if displayName == "" && chatJIDParsed.Server == types.HiddenUserServer {
									pnJID, lidErr := mycli.WAClient.Store.LIDs.GetPNForLID(context.Background(), chatJIDParsed)
									if lidErr == nil && !pnJID.IsEmpty() {
										pnContact, pnErr := mycli.WAClient.Store.Contacts.GetContact(context.Background(), pnJID)
										if pnErr == nil && pnContact.Found {
											switch {
											case pnContact.FullName != "":
												displayName = pnContact.FullName
											case pnContact.PushName != "":
												displayName = pnContact.PushName
											case pnContact.BusinessName != "":
												displayName = pnContact.BusinessName
											case pnContact.FirstName != "":
												displayName = pnContact.FirstName
											}
										}
										// Last resort: use the phone number itself
										if displayName == "" {
											displayName = "+" + pnJID.User
										}
									}
								}
								// For phone-number JIDs, use the number as last resort
								if displayName == "" && chatJIDParsed.Server == types.DefaultUserServer {
									displayName = "+" + chatJIDParsed.User
								}
							}
						}
						var chatName *string
						if displayName != "" {
							chatName = &displayName
						}

						// Derive chat_type and lid_resolved from JID
						chatType := "1:1"
						lidResolved := false
						if chatJIDParsed, parseErr := types.ParseJID(*conv.ID); parseErr == nil {
							switch chatJIDParsed.Server {
							case types.GroupServer:
								chatType = "group"
							case types.BroadcastServer:
								chatType = "broadcast"
							case types.HiddenUserServer:
								lidResolved = true
							}
						}

						// Count messages in this batch
						batchMsgCount := len(conv.Messages)
						passiveMsgCount := 0
						if msgSyncSource != "on_demand" {
							passiveMsgCount = batchMsgCount
						}

						status := ConversationSyncStatus{
							UserID:                   mycli.userID,
							ChatJID:                  *conv.ID,
							ChatName:                 chatName,
							ChatType:                 chatType,
							EndOfHistoryTransferType: transferType,
							OldestSyncedMsgID:        oldestMsgID,
							OldestSyncedMsgTS:        oldestMsgTS,
							OldestSyncedMsgFromMe:    oldestFromMe,
							NewestSyncedMsgID:        newestMsgID,
							NewestSyncedMsgTS:        newestMsgTS,
							SyncPhase:                phase,
							PassiveMessageCount:      passiveMsgCount,
							LidResolved:              lidResolved,
						}

						if err := mycli.s.upsertConversationSyncStatus(status); err != nil {
							log.Error().Err(err).
								Str("chatJID", *conv.ID).
								Msg("Failed to upsert conversation sync status")
						}

						// Signal backfill loop if this is an ON_DEMAND response
						if syncType == waHistorySync.HistorySync_ON_DEMAND {
							msgCount := len(conv.Messages)
							mycli.s.db.Exec(`UPDATE conversation_sync_status SET ondemand_message_count = ondemand_message_count + $3, updated_at=NOW() WHERE user_id=$1 AND chat_jid=$2`,
								mycli.userID, *conv.ID, msgCount)
							select {
							case mycli.onDemandResponse <- *conv.ID:
							default:
							}
						}
					}

					log.Info().
						Str("userID", mycli.userID).
						Str("syncType", syncType.String()).
						Int("conversations", len(evt.Data.Conversations)).
						Msg("Updated conversation sync status from HistorySync")
				}

				mycli.s.finishSyncPhase(mycli.userID, msgSyncSource, len(evt.Data.Conversations), savedCount)
			}()
		}

	case *events.AppState:
		log.Info().Str("index", fmt.Sprintf("%+v", evt.Index)).Str("actionValue", fmt.Sprintf("%+v", evt.SyncActionValue)).Msg("App state event received")
	case *events.LoggedOut:
		postmap["type"] = "LoggedOut"
		dowebhook = 1
		log.Info().Str("reason", evt.Reason.String()).Msg("Logged out")
		defer func() {
			// Use a non-blocking send to prevent a deadlock if the receiver has already terminated.
			signalKill(mycli.userID)
		}()
		sqlStmt := `UPDATE users SET connected=0 WHERE id=$1`
		_, err := mycli.db.Exec(sqlStmt, mycli.userID)
		if err != nil {
			log.Error().Err(err).Msg(sqlStmt)
			return
		}
	case *events.ChatPresence:
		postmap["type"] = "ChatPresence"
		dowebhook = 1
		log.Info().Str("state", fmt.Sprintf("%s", evt.State)).Str("media", fmt.Sprintf("%s", evt.Media)).Str("chat", evt.MessageSource.Chat.String()).Str("sender", evt.MessageSource.Sender.String()).Msg("Chat Presence received")
	case *events.CallOffer:
		postmap["type"] = "CallOffer"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call offer")
	case *events.CallAccept:
		postmap["type"] = "CallAccept"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call accept")
	case *events.CallTerminate:
		postmap["type"] = "CallTerminate"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call terminate")
	case *events.CallOfferNotice:
		postmap["type"] = "CallOfferNotice"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call offer notice")
	case *events.CallRelayLatency:
		postmap["type"] = "CallRelayLatency"
		dowebhook = 1
		log.Info().Str("event", fmt.Sprintf("%+v", evt)).Msg("Got call relay latency")
	case *events.Disconnected:
		postmap["type"] = "Disconnected"
		dowebhook = 1
		log.Info().Str("reason", fmt.Sprintf("%+v", evt)).Msg("Disconnected from Whatsapp")
	case *events.ConnectFailure:
		postmap["type"] = "ConnectFailure"
		dowebhook = 1
		log.Error().Str("reason", fmt.Sprintf("%+v", evt)).Msg("Failed to connect to Whatsapp")
	case *events.UndecryptableMessage:
		postmap["type"] = "UndecryptableMessage"
		dowebhook = 1
		log.Warn().Str("info", evt.Info.SourceString()).Msg("Undecryptable message received")
	case *events.MediaRetry:
		postmap["type"] = "MediaRetry"
		dowebhook = 1
		log.Info().Str("messageID", evt.MessageID).Msg("Media retry event")
	case *events.GroupInfo:
		postmap["type"] = "GroupInfo"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Group info updated")
	case *events.JoinedGroup:
		postmap["type"] = "JoinedGroup"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Joined group")
	case *events.Picture:
		postmap["type"] = "Picture"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Picture updated")
	case *events.BlocklistChange:
		postmap["type"] = "BlocklistChange"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Blocklist changed")
	case *events.Blocklist:
		postmap["type"] = "Blocklist"
		dowebhook = 1
		log.Info().Msg("Blocklist received")
	case *events.KeepAliveRestored:
		postmap["type"] = "KeepAliveRestored"
		dowebhook = 1
		log.Info().Msg("Keep alive restored")
	case *events.KeepAliveTimeout:
		postmap["type"] = "KeepAliveTimeout"
		dowebhook = 1
		log.Warn().Msg("Keep alive timeout")
	case *events.ClientOutdated:
		postmap["type"] = "ClientOutdated"
		dowebhook = 1
		log.Warn().Msg("Client outdated")
	case *events.TemporaryBan:
		postmap["type"] = "TemporaryBan"
		dowebhook = 1
		log.Info().Msg("Temporary ban")
	case *events.StreamError:
		postmap["type"] = "StreamError"
		dowebhook = 1
		log.Error().Str("code", evt.Code).Msg("Stream error")
	case *events.PairError:
		postmap["type"] = "PairError"
		dowebhook = 1
		log.Error().Msg("Pair error")
	case *events.PrivacySettings:
		postmap["type"] = "PrivacySettings"
		dowebhook = 1
		log.Info().Msg("Privacy settings updated")
	case *events.UserAbout:
		postmap["type"] = "UserAbout"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("User about updated")
	case *events.OfflineSyncCompleted:
		postmap["type"] = "OfflineSyncCompleted"
		dowebhook = 1
		log.Info().Msg("Offline sync completed")
	case *events.OfflineSyncPreview:
		postmap["type"] = "OfflineSyncPreview"
		dowebhook = 1
		log.Info().Msg("Offline sync preview")
	case *events.IdentityChange:
		postmap["type"] = "IdentityChange"
		dowebhook = 1
		log.Info().Str("jid", evt.JID.String()).Msg("Identity changed")
	case *events.NewsletterJoin:
		postmap["type"] = "NewsletterJoin"
		dowebhook = 1
		log.Info().Str("jid", evt.ID.String()).Msg("Newsletter joined")
	case *events.NewsletterLeave:
		postmap["type"] = "NewsletterLeave"
		dowebhook = 1
		log.Info().Str("jid", evt.ID.String()).Msg("Newsletter left")
	case *events.NewsletterMuteChange:
		postmap["type"] = "NewsletterMuteChange"
		dowebhook = 1
		log.Info().Str("jid", evt.ID.String()).Msg("Newsletter mute changed")
	case *events.NewsletterLiveUpdate:
		postmap["type"] = "NewsletterLiveUpdate"
		dowebhook = 1
		log.Info().Msg("Newsletter live update")
	case *events.FBMessage:
		postmap["type"] = "FBMessage"
		dowebhook = 1
		log.Info().Str("info", evt.Info.SourceString()).Msg("Facebook message received")
	case *events.PairPasskeyRequest:
		storePendingPasskey(mycli.userID, &PendingPasskeyState{
			Request: evt,
			Client:  mycli.WAClient,
		})
		postmap["type"] = "PasskeyRequest"
		postmap["publicKey"] = evt.PublicKey
		dowebhook = 1
		log.Info().Msg("Passkey request received (event handler)")
	case *events.PairPasskeyConfirmation:
		postmap["type"] = "PasskeyConfirmation"
		postmap["code"] = evt.Code
		postmap["skipHandoffUX"] = evt.SkipHandoffUX
		dowebhook = 1
		log.Info().Str("code", evt.Code).Bool("skipHandoffUX", evt.SkipHandoffUX).Msg("Passkey confirmation received")
	case *events.PairPasskeyError:
		postmap["type"] = "PairPasskeyError"
		postmap["error"] = evt.Error.Error()
		postmap["continuation"] = evt.Continuation
		dowebhook = 1
		log.Warn().Err(evt.Error).Bool("continuation", evt.Continuation).Msg("Passkey pairing error")
	default:
		log.Warn().Str("event", fmt.Sprintf("%+v", evt)).Msg("Unhandled event")
	}

	if dowebhook == 1 {
		sendEventWithWebHook(mycli, postmap, path)
	}
}
