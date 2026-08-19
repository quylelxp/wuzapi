package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/rs/zerolog/log"
	_ "modernc.org/sqlite"
)

type DatabaseConfig struct {
	Type     string
	Host     string
	Port     string
	User     string
	Password string
	Name     string
	Path     string
	SSLMode  string
}

func InitializeDatabase(exPath, dataDirFlag string) (*sqlx.DB, error) {
	config := getDatabaseConfig(exPath, dataDirFlag)

	if config.Type == "postgres" {
		return initializePostgres(config)
	}
	return initializeSQLite(config)
}

func getDatabaseConfig(exPath, dataDirFlag string) DatabaseConfig {
	dbUser := os.Getenv("DB_USER")
	dbPassword := os.Getenv("DB_PASSWORD")
	dbName := os.Getenv("DB_NAME")
	dbHost := os.Getenv("DB_HOST")
	dbPort := os.Getenv("DB_PORT")
	dbSSL := os.Getenv("DB_SSLMODE")

	sslMode := dbSSL
	if dbSSL == "true" {
		sslMode = "require"
	} else if dbSSL == "false" || dbSSL == "" {
		sslMode = "disable"
	}

	if dbUser != "" && dbPassword != "" && dbName != "" && dbHost != "" && dbPort != "" {
		return DatabaseConfig{
			Type:     "postgres",
			Host:     dbHost,
			Port:     dbPort,
			User:     dbUser,
			Password: dbPassword,
			Name:     dbName,
			SSLMode:  sslMode,
		}
	}

	// Use datadir flag if provided, otherwise fall back to executable directory
	dataPath := exPath
	if dataDirFlag != "" {
		dataPath = dataDirFlag
	}

	return DatabaseConfig{
		Type: "sqlite",
		Path: filepath.Join(dataPath, "dbdata"),
	}
}

func initializePostgres(config DatabaseConfig) (*sqlx.DB, error) {
	dsn := fmt.Sprintf(
		"user=%s password=%s dbname=%s host=%s port=%s sslmode=%s",
		config.User, config.Password, config.Name, config.Host, config.Port, config.SSLMode,
	)

	db, err := sqlx.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open postgres connection: %w", err)
	}

	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping postgres database: %w", err)
	}

	var databaseName, schemaName string
	if err := db.QueryRow("SELECT current_database(), current_schema()").Scan(&databaseName, &schemaName); err != nil {
		return nil, fmt.Errorf("failed to identify postgres database: %w", err)
	}
	log.Info().
		Str("driver", "postgres").
		Str("host", config.Host).
		Str("port", config.Port).
		Str("database", databaseName).
		Str("schema", schemaName).
		Str("user", config.User).
		Str("sslmode", config.SSLMode).
		Msg("Database connection established")

	return db, nil
}

func initializeSQLite(config DatabaseConfig) (*sqlx.DB, error) {
	if err := os.MkdirAll(config.Path, 0751); err != nil {
		return nil, fmt.Errorf("could not create dbdata directory: %w", err)
	}

	dbPath := filepath.ToSlash(filepath.Join(config.Path, "users.db"))
	db, err := sqlx.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite database: %w", err)
	}

	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping sqlite database: %w", err)
	}

	return db, nil
}

type HistoryMessage struct {
	ID              int       `json:"id" db:"id"`
	UserID          string    `json:"user_id" db:"user_id"`
	ChatJID         string    `json:"chat_jid" db:"chat_jid"`
	SenderJID       string    `json:"sender_jid" db:"sender_jid"`
	MessageID       string    `json:"message_id" db:"message_id"`
	Timestamp       time.Time `json:"timestamp" db:"timestamp"`
	MessageType     string    `json:"message_type" db:"message_type"`
	TextContent     string    `json:"text_content" db:"text_content"`
	MediaLink       string    `json:"media_link" db:"media_link"`
	QuotedMessageID string    `json:"quoted_message_id,omitempty" db:"quoted_message_id"`
	DataJson        string    `json:"data_json" db:"datajson"`
}

type AnchorCandidate struct {
	ID     string `json:"id"`
	TS     int64  `json:"ts"`
	FromMe bool   `json:"from_me"`
}

type ConversationSyncStatus struct {
	UserID                   string  `db:"user_id"`
	ChatJID                  string  `db:"chat_jid"`
	ChatName                 *string `db:"chat_name"`
	ChatType                 string  `db:"chat_type"`
	EndOfHistoryTransferType int     `db:"end_of_history_transfer_type"`
	OldestSyncedMsgID        *string `db:"oldest_synced_msg_id"`
	OldestSyncedMsgTS        *int64  `db:"oldest_synced_msg_ts"`
	OldestSyncedMsgFromMe    bool    `db:"oldest_synced_msg_from_me"`
	NewestSyncedMsgID        *string `db:"newest_synced_msg_id"`
	NewestSyncedMsgTS        *int64  `db:"newest_synced_msg_ts"`
	SyncPhase                string  `db:"sync_phase"`
	PassiveMessageCount      int     `db:"passive_message_count"`
	OndemandMessageCount     int     `db:"ondemand_message_count"`
	OndemandAttempts         int     `db:"ondemand_attempts"`
	FailureReason            *string `db:"failure_reason"`
	LidResolved              bool    `db:"lid_resolved"`
}

func (s *server) upsertConversationSyncStatus(status ConversationSyncStatus) error {
	query := `
        INSERT INTO conversation_sync_status
            (user_id, chat_jid, chat_name, chat_type, end_of_history_transfer_type,
             oldest_synced_msg_id, oldest_synced_msg_ts, oldest_synced_msg_from_me,
             newest_synced_msg_id, newest_synced_msg_ts,
             sync_phase, passive_message_count, lid_resolved,
             passive_started_at,
             last_sync_at, updated_at)
        VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, NOW(), NOW(), NOW())
        ON CONFLICT (user_id, chat_jid) DO UPDATE SET
            chat_name = COALESCE(EXCLUDED.chat_name, conversation_sync_status.chat_name),
            end_of_history_transfer_type = EXCLUDED.end_of_history_transfer_type,
            oldest_synced_msg_id = CASE
                WHEN conversation_sync_status.oldest_synced_msg_ts IS NULL
                     OR EXCLUDED.oldest_synced_msg_ts < conversation_sync_status.oldest_synced_msg_ts
                THEN EXCLUDED.oldest_synced_msg_id
                ELSE conversation_sync_status.oldest_synced_msg_id
            END,
            oldest_synced_msg_ts = CASE
                WHEN conversation_sync_status.oldest_synced_msg_ts IS NULL
                     OR EXCLUDED.oldest_synced_msg_ts < conversation_sync_status.oldest_synced_msg_ts
                THEN EXCLUDED.oldest_synced_msg_ts
                ELSE conversation_sync_status.oldest_synced_msg_ts
            END,
            oldest_synced_msg_from_me = CASE
                WHEN conversation_sync_status.oldest_synced_msg_ts IS NULL
                     OR EXCLUDED.oldest_synced_msg_ts < conversation_sync_status.oldest_synced_msg_ts
                THEN EXCLUDED.oldest_synced_msg_from_me
                ELSE conversation_sync_status.oldest_synced_msg_from_me
            END,
            newest_synced_msg_id = CASE
                WHEN conversation_sync_status.newest_synced_msg_ts IS NULL
                     OR EXCLUDED.newest_synced_msg_ts > conversation_sync_status.newest_synced_msg_ts
                THEN EXCLUDED.newest_synced_msg_id
                ELSE conversation_sync_status.newest_synced_msg_id
            END,
            newest_synced_msg_ts = CASE
                WHEN conversation_sync_status.newest_synced_msg_ts IS NULL
                     OR EXCLUDED.newest_synced_msg_ts > conversation_sync_status.newest_synced_msg_ts
                THEN EXCLUDED.newest_synced_msg_ts
                ELSE conversation_sync_status.newest_synced_msg_ts
            END,
            sync_phase = EXCLUDED.sync_phase,
            passive_message_count = conversation_sync_status.passive_message_count + EXCLUDED.passive_message_count,
            passive_finished_at = CASE
                WHEN EXCLUDED.sync_phase IN ('complete', 'on_demand')
                     AND conversation_sync_status.passive_finished_at IS NULL
                THEN NOW()
                ELSE conversation_sync_status.passive_finished_at
            END,
            lid_resolved = EXCLUDED.lid_resolved OR conversation_sync_status.lid_resolved,
            last_sync_at = NOW(),
            updated_at = NOW()`
	_, err := s.db.Exec(query,
		status.UserID, status.ChatJID, status.ChatName, status.ChatType, status.EndOfHistoryTransferType,
		status.OldestSyncedMsgID, status.OldestSyncedMsgTS, status.OldestSyncedMsgFromMe,
		status.NewestSyncedMsgID, status.NewestSyncedMsgTS,
		status.SyncPhase, status.PassiveMessageCount, status.LidResolved)
	if err != nil {
		return fmt.Errorf("failed to upsert conversation sync status: %w", err)
	}
	return nil
}

func (s *server) getIncompleteConversations(userID string) ([]ConversationSyncStatus, error) {
	var results []ConversationSyncStatus
	query := `
        SELECT user_id, chat_jid, chat_name, chat_type, end_of_history_transfer_type,
               oldest_synced_msg_id, oldest_synced_msg_ts, oldest_synced_msg_from_me,
               newest_synced_msg_id, newest_synced_msg_ts, sync_phase,
               passive_message_count, ondemand_message_count, ondemand_attempts,
               failure_reason, lid_resolved
        FROM conversation_sync_status
        WHERE user_id = $1
          AND sync_phase NOT IN ('complete', 'failed')
          AND end_of_history_transfer_type IN (0, 2)
        ORDER BY updated_at ASC`
	err := s.db.Select(&results, query, userID)
	if err != nil {
		return nil, fmt.Errorf("failed to get incomplete conversations: %w", err)
	}
	return results, nil
}

func (s *server) startSyncPhase(userID, phase string) {
	if s.db.DriverName() != "postgres" {
		return
	}
	s.db.Exec(`INSERT INTO sync_phase_log (user_id, phase) VALUES ($1, $2)`, userID, phase)
}

func (s *server) finishSyncPhase(userID, phase string, conversationCount, messageCount int) {
	if s.db.DriverName() != "postgres" {
		return
	}
	s.db.Exec(`UPDATE sync_phase_log SET finished_at=NOW(), conversation_count=$3, message_count=$4
		WHERE id = (SELECT id FROM sync_phase_log WHERE user_id=$1 AND phase=$2 AND finished_at IS NULL ORDER BY started_at DESC LIMIT 1)`,
		userID, phase, conversationCount, messageCount)
}

func (s *server) saveMessageToHistory(userID, chatJID, senderJID, messageID string, timestamp time.Time, messageType, textContent, mediaLink, quotedMessageID, dataJson, syncSource string) error {
	query := s.db.Rebind(`INSERT INTO message_history (user_id, chat_jid, sender_jid, message_id, timestamp, message_type, text_content, media_link, quoted_message_id, datajson, sync_source)
              VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
              ON CONFLICT (user_id, message_id) DO NOTHING`)
	_, err := s.db.Exec(query, userID, chatJID, senderJID, messageID, timestamp, messageType, textContent, mediaLink, quotedMessageID, dataJson, syncSource)
	if err != nil {
		return fmt.Errorf("failed to save message to history: %w", err)
	}
	return nil
}

func (s *server) trimMessageHistory(userID, chatJID string, limit int) error {
	var queryHistory, querySecrets string

	if s.db.DriverName() == "postgres" {
		queryHistory = `
            DELETE FROM message_history
            WHERE id IN (
                SELECT id FROM message_history
                WHERE user_id = $1 AND chat_jid = $2
                ORDER BY timestamp DESC
                OFFSET $3
            )`

		querySecrets = `
            DELETE FROM whatsmeow_message_secrets
            WHERE message_id IN (
                SELECT message_id FROM message_history
                WHERE user_id = $1 AND chat_jid = $2
                ORDER BY timestamp DESC
                OFFSET $3
            )`
	} else { // sqlite
		queryHistory = `
            DELETE FROM message_history
            WHERE id IN (
                SELECT id FROM message_history
                WHERE user_id = ? AND chat_jid = ?
                ORDER BY timestamp DESC
                LIMIT -1 OFFSET ?
            )`

		querySecrets = `
            DELETE FROM whatsmeow_message_secrets
            WHERE message_id IN (
                SELECT message_id FROM message_history
                WHERE user_id = ? AND chat_jid = ?
                ORDER BY timestamp DESC
                LIMIT -1 OFFSET ?
            )`
	}

	if _, err := s.db.Exec(querySecrets, userID, chatJID, limit); err != nil {
		return fmt.Errorf("failed to trim message secrets: %w", err)
	}

	if _, err := s.db.Exec(queryHistory, userID, chatJID, limit); err != nil {
		return fmt.Errorf("failed to trim message history: %w", err)
	}

	return nil
}
