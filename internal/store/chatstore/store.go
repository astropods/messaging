// Package sqlite is the deployment-local chat persistence for the messaging
// sidecar. It stores conversation metadata (sidebar: list, title, recency,
// soft-delete) and message bodies in an embedded SQLite database, keyed by the
// opaque WorkOS user id from the OIDC identity header.
//
// The database lives on the agent's shared persistent disk (mounted into the
// sidecar), so it survives pod reschedules and is itself the durable source of
// truth for chat history — there is no Langfuse restore. No chat content is
// written to astro-server or its RDS.
package chatstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

// MaxMessageContentRunes bounds a single stored message body.
const MaxMessageContentRunes = 128_000

// MaxMessagesPerConversation caps messages per thread.
const MaxMessagesPerConversation = 1000

// maxListedConversations bounds the conversation sidebar query so a user with a
// large history doesn't return an unbounded list on every load.
const maxListedConversations = 200

// ErrMessageLimitReached is returned when an append would exceed the per-thread cap.
var ErrMessageLimitReached = errors.New("conversation message limit reached")

// Conversation is one row of conversation metadata.
type Conversation struct {
	ConversationID     string
	UserID             string
	Title              string
	CreatedAt          time.Time
	UpdatedAt          time.Time
	AssistantStreaming bool // derived: the latest message is from the user (turn in flight)
	// Empty on conversations started here; set only by SaveConversation.
	SourceLabel string
	SourceURL   string
	// The room a room chat is bound to; empty for a personal chat.
	RoomID string
}

// Message is one chat turn row.
type Message struct {
	ID      string
	Role    string
	Content string
	Seq     int
	// Attachments is the JSON-encoded array of file attachments on this turn
	// (user uploads or agent-produced files). Empty string means none.
	Attachments string
	// Original sender's display name on a copied-in conversation, where every
	// human turn is role "user" but not every one is the owner's.
	Author string
	// This message and its alternatives, oldest first. Only PageMessages sets it.
	Branches []string
}

// Store is the chat database: a local SQLite file, or Postgres shared by every sidecar replica.
type Store struct {
	db        *conn
	reapGrace time.Duration
	podID     string
}

// SetPodID names this sidecar among those sharing the store. Call before use.
func (s *Store) SetPodID(id string) { s.podID = id }

// Open opens (creating if needed) the SQLite database at path and applies the
// schema. The pragmas enable WAL and a busy timeout for resilience.
func Open(path string) (*Store, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("chat sqlite open: %w", err)
	}
	// SQLite is a single-writer engine; one connection keeps writes serialized
	// and sidesteps lock contention for this low-volume store.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("chat sqlite ping: %w", err)
	}
	if err := createSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: &conn{DB: db, dialect: dialectSQLite}}, nil
}

// Close closes the underlying database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func createSchema(db *sql.DB) error {
	const schema = `
CREATE TABLE IF NOT EXISTS conversations (
	conversation_id TEXT PRIMARY KEY,
	user_id         TEXT NOT NULL,
	title           TEXT NOT NULL DEFAULT '',
	created_at      INTEGER NOT NULL,
	updated_at      INTEGER NOT NULL,
	deleted_at      INTEGER
);
CREATE INDEX IF NOT EXISTS idx_conversations_user
	ON conversations(user_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS messages (
	id              TEXT PRIMARY KEY,
	conversation_id TEXT NOT NULL,
	user_id         TEXT NOT NULL DEFAULT '',
	role            TEXT NOT NULL,
	content         TEXT NOT NULL,
	seq             INTEGER NOT NULL,
	created_at      INTEGER NOT NULL,
	attachments     TEXT NOT NULL DEFAULT '',
	UNIQUE(conversation_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_messages_conv
	ON messages(conversation_id, seq);

CREATE TABLE IF NOT EXISTS interactions (
	id              TEXT    NOT NULL,
	conversation_id TEXT    NOT NULL,
	user_id         TEXT    NOT NULL,
	seq             INTEGER NOT NULL,
	render_json     TEXT    NOT NULL,
	status          TEXT    NOT NULL DEFAULT 'pending',
	response_json   TEXT,
	created_at      INTEGER NOT NULL,
	responded_at    INTEGER,
	PRIMARY KEY (conversation_id, id),
	UNIQUE (conversation_id, seq)
);
CREATE INDEX IF NOT EXISTS idx_interactions_pending
	ON interactions(conversation_id, seq) WHERE status = 'pending';

CREATE TABLE IF NOT EXISTS queued_messages (
	id              TEXT    PRIMARY KEY,
	conversation_id TEXT    NOT NULL,
	user_id         TEXT    NOT NULL,
	lane            TEXT    NOT NULL,
	seq             INTEGER NOT NULL,
	content         TEXT    NOT NULL,
	attachments     TEXT    NOT NULL DEFAULT '',
	model           TEXT    NOT NULL DEFAULT '',
	sender          TEXT    NOT NULL DEFAULT '',
	forwarded       INTEGER NOT NULL DEFAULT 0,
	created_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_queued_messages_conv
	ON queued_messages(conversation_id, seq);
`
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("chat sqlite schema: %w", err)
	}
	// Migrate existing volumes: the messages.attachments column was added after
	// the initial schema shipped. There is no versioned migration framework, and
	// SQLite has no ADD COLUMN IF NOT EXISTS, so add it only when absent.
	if err := ensureColumn(db, "messages", "attachments", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	for _, c := range []struct{ table, column string }{
		{"conversations", "source_label"},
		{"conversations", "source_url"},
		{"messages", "author"},
		{"messages", "origin"},
		{"conversations", "saved_title"},
		{"conversations", "room_id"},
		{"messages", "parent_id"},
		{"conversations", "head_id"},
		{"conversations", "head_newest_id"},
		{"conversations", "agent_head_id"},
		{"conversations", "agent_pod"},
	} {
		if err := ensureColumn(db, c.table, c.column, "TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	return ensureColumn(db, "conversations", "queue_paused", "INTEGER NOT NULL DEFAULT 0")
}

// ensureColumn adds a column to a table if it is not already present. Used for
// additive migrations on volumes provisioned before the column existed.
func ensureColumn(db *sql.DB, table, column, definition string) error {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return fmt.Errorf("chat sqlite inspect %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			cid, notnull, pk int
			name, ctype      string
			dfltValue        sql.NullString
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			return fmt.Errorf("chat sqlite inspect %s: %w", table, err)
		}
		if name == column {
			return nil // already present
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("chat sqlite inspect %s: %w", table, err)
	}
	if _, err := db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition)); err != nil {
		return fmt.Errorf("chat sqlite add column %s.%s: %w", table, column, err)
	}
	return nil
}

// Upsert creates the conversation row if absent or, when it exists, bumps
// recency and (only when a non-empty title is supplied) renames it. An empty
// title is a pure recency "touch" that never clobbers an existing title. The
// update is scoped to the owning user.
func (s *Store) Upsert(ctx context.Context, conversationID, userID, title string) error {
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO conversations (conversation_id, user_id, title, created_at, updated_at)
		VALUES (?, ?, COALESCE(NULLIF(?, ''), ''), ?, ?)
		ON CONFLICT(conversation_id) DO UPDATE SET
			title      = COALESCE(NULLIF(?, ''), conversations.title),
			updated_at = ?,
			deleted_at = NULL
		WHERE conversations.user_id = ?`,
		conversationID, userID, title, now, now,
		title, now, userID,
	)
	if err != nil {
		return fmt.Errorf("chatstore upsert: %w", err)
	}
	return nil
}

// SetTitle renames an existing conversation owned by the user. Unlike Upsert it
// never creates a row: the UPDATE is scoped to an active, owned conversation, so
// a missing/foreign/deleted conversation affects no rows and returns false. This
// keeps the title-rename endpoint from being able to create or otherwise mutate
// conversations.
func (s *Store) SetTitle(ctx context.Context, conversationID, userID, title string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE conversations SET title = ?, updated_at = ?
		WHERE conversation_id = ? AND user_id = ? AND deleted_at IS NULL`,
		title, time.Now().UnixMilli(), conversationID, userID,
	)
	if err != nil {
		return false, fmt.Errorf("chatstore set title: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("chatstore set title rows: %w", err)
	}
	return n > 0, nil
}

// EnsureForSend creates the conversation on first send (using the derived title)
// and otherwise only bumps recency. It fills in the derived title when the row
// exists but is still untitled — the create-then-send flow (HandleCreateConversation)
// pre-creates the row with an empty title, so titling only on insert would leave
// those threads permanently blank in the sidebar. An already-set title is never
// overwritten.
//
// It returns whether the conversation is owned by userID: a brand-new one is
// (just created here), an existing owned one is, and one owned by another user
// is NOT — the upsert's `WHERE user_id = ?` no-ops on it. Callers use this to
// reject a send into a foreign conversation (a stored cross-user write).
//
// A soft-deleted conversation is never revived: the conflict update is scoped to
// active rows, so a send to a deleted id is a no-op and reports not-owned (404),
// keeping deletes terminal.
func (s *Store) EnsureForSend(ctx context.Context, conversationID, userID, title string) (bool, error) {
	now := time.Now().UnixMilli()
	// RETURNING yields no row when the conflict update's WHERE fails: foreign or deleted.
	var owner string
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO conversations (conversation_id, user_id, title, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(conversation_id) DO UPDATE SET
			title      = CASE WHEN conversations.title = '' THEN excluded.title ELSE conversations.title END,
			updated_at = ?
		WHERE conversations.user_id = ? AND conversations.deleted_at IS NULL
		RETURNING user_id`,
		conversationID, userID, title, now, now,
		now, userID,
	).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("chatstore ensure: %w", err)
	}
	return owner == userID, nil
}

// BindRoom binds a new, owned conversation to roomID. It reports false when the
// conversation is foreign, deleted, already bound, or already has messages.
func (s *Store) BindRoom(ctx context.Context, conversationID, userID, roomID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE conversations SET room_id = ?
		WHERE conversation_id = ? AND user_id = ? AND deleted_at IS NULL AND room_id = ''
		  AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.conversation_id = conversations.conversation_id)`,
		roomID, conversationID, userID,
	)
	if err != nil {
		return false, fmt.Errorf("chatstore bind room: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("chatstore bind room rows: %w", err)
	}
	return n == 1, nil
}

// Get returns one active conversation, or nil if it does not exist or is deleted.
func (s *Store) Get(ctx context.Context, conversationID string) (*Conversation, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT conversation_id, user_id, title, created_at, updated_at, source_label, source_url, room_id
		FROM conversations
		WHERE conversation_id = ? AND deleted_at IS NULL`,
		conversationID,
	)
	var (
		conv             Conversation
		createdMs, updMs int64
	)
	err := row.Scan(&conv.ConversationID, &conv.UserID, &conv.Title, &createdMs, &updMs, &conv.SourceLabel, &conv.SourceURL, &conv.RoomID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("chatstore get: %w", err)
	}
	conv.CreatedAt = time.UnixMilli(createdMs)
	conv.UpdatedAt = time.UnixMilli(updMs)
	return &conv, nil
}

// ListByUser returns the user's active conversations, most-recent first, with
// AssistantStreaming derived from whether the latest message is still the user's.
// Conversations with no messages (e.g. a pre-created "new chat" that was never
// sent to) are excluded, and the result is capped at maxListedConversations —
// both served by the (user_id, updated_at DESC) index.
func (s *Store) ListByUser(ctx context.Context, userID string) ([]Conversation, error) {
	return s.list(ctx, userID, "")
}

// ListByRoom returns the user's chats bound to roomID, in ListByUser's order.
func (s *Store) ListByRoom(ctx context.Context, userID, roomID string) ([]Conversation, error) {
	return s.list(ctx, userID, roomID)
}

func (s *Store) list(ctx context.Context, userID, roomID string) ([]Conversation, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.conversation_id, c.user_id, c.title, c.created_at, c.updated_at,
			c.source_label, c.source_url, c.room_id,
			COALESCE((
				SELECT CASE WHEN m.origin = 'save' THEN '' ELSE m.role END
				FROM messages m
				WHERE m.conversation_id = c.conversation_id
				ORDER BY m.seq DESC LIMIT 1
			), '') AS last_role
		FROM conversations c
		WHERE c.user_id = ? AND c.room_id = ? AND c.deleted_at IS NULL
			AND EXISTS (SELECT 1 FROM messages m WHERE m.conversation_id = c.conversation_id)
		ORDER BY c.updated_at DESC
		LIMIT ?`,
		userID, roomID, maxListedConversations,
	)
	if err != nil {
		return nil, fmt.Errorf("chatstore list: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	out := make([]Conversation, 0, 16)
	for rows.Next() {
		var (
			conv             Conversation
			createdMs, updMs int64
			lastRole         string
		)
		if err := rows.Scan(&conv.ConversationID, &conv.UserID, &conv.Title, &createdMs, &updMs,
			&conv.SourceLabel, &conv.SourceURL, &conv.RoomID, &lastRole); err != nil {
			return nil, fmt.Errorf("chatstore list scan: %w", err)
		}
		conv.CreatedAt = time.UnixMilli(createdMs)
		conv.UpdatedAt = time.UnixMilli(updMs)
		conv.AssistantStreaming = lastRole == "user"
		out = append(out, conv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chatstore list rows: %w", err)
	}
	return out, nil
}

// SoftDelete marks a conversation deleted for its owner and, in the same
// transaction, cancels its pending interactions so a suspended agent doesn't hang
// on an interaction the user can no longer answer. It returns the ids of the
// interactions it cancelled (for the caller to deliver a CANCEL response to the
// agent) and whether the conversation was deleted.
//
// The message bodies are left in place locally and the conversation's Langfuse
// traces are intentionally NOT erased — see the conundrum note in
// HandleDeleteChatConversation.
func (s *Store) SoftDelete(ctx context.Context, conversationID, userID string) (cancelled []string, deleted bool, err error) {
	tx, err := s.db.beginConversation(ctx, conversationID)
	if err != nil {
		return nil, false, fmt.Errorf("chatstore soft delete begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after a successful commit

	res, err := tx.ExecContext(ctx, `
		UPDATE conversations SET deleted_at = ?
		WHERE conversation_id = ? AND user_id = ? AND deleted_at IS NULL`,
		time.Now().UnixMilli(), conversationID, userID,
	)
	if err != nil {
		return nil, false, fmt.Errorf("chatstore soft delete: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, false, fmt.Errorf("chatstore soft delete rows: %w", err)
	}
	if n == 0 {
		return nil, false, nil
	}

	rows, err := tx.QueryContext(ctx, `
		UPDATE interactions SET status = 'cancelled', responded_at = ?
		WHERE conversation_id = ? AND status = 'pending'
		RETURNING id`,
		time.Now().UnixMilli(), conversationID,
	)
	if err != nil {
		return nil, false, fmt.Errorf("chatstore soft delete cancel interactions: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, false, fmt.Errorf("chatstore soft delete cancel scan: %w", err)
		}
		cancelled = append(cancelled, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, false, fmt.Errorf("chatstore soft delete cancel rows: %w", err)
	}
	_ = rows.Close()

	if _, err := tx.ExecContext(ctx, `DELETE FROM queued_messages WHERE conversation_id = ?`, conversationID); err != nil {
		return nil, false, fmt.Errorf("chatstore soft delete queued: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("chatstore soft delete commit: %w", err)
	}
	return cancelled, true, nil
}

// ListMessages returns the full ordered thread for one conversation.
func (s *Store) ListMessages(ctx context.Context, conversationID string) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, role, content, seq, attachments, author
		FROM messages
		WHERE conversation_id = ?
		ORDER BY seq ASC`,
		conversationID,
	)
	if err != nil {
		return nil, fmt.Errorf("chatstore list messages: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	out := make([]Message, 0, 32)
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.Role, &m.Content, &m.Seq, &m.Attachments, &m.Author); err != nil {
			return nil, fmt.Errorf("chatstore list messages scan: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chatstore list messages rows: %w", err)
	}
	return out, nil
}

// AppendMessage appends one message to a conversation, assigning the next
// sequence number. Content is truncated to MaxMessageContentRunes.
func (s *Store) AppendMessage(ctx context.Context, conversationID, userID, role, content, attachmentsJSON string) (Message, error) {
	tx, err := s.db.beginConversation(ctx, conversationID)
	if err != nil {
		return Message{}, fmt.Errorf("chatstore append begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after a successful commit

	msg, err := appendMessageTx(ctx, tx, conversationID, userID, role, content, attachmentsJSON)
	if err != nil {
		return Message{}, err
	}
	if err := tx.Commit(); err != nil {
		return Message{}, fmt.Errorf("chatstore append commit: %w", err)
	}
	return msg, nil
}

// nextSeqTx allocates across messages and interactions, which share one seq space.
// The caller's transaction must hold the conversation lock.
func nextSeqTx(ctx context.Context, tx *txn, conversationID string) (int, error) {
	var nextSeq int
	if err := tx.QueryRowContext(ctx, `SELECT `+tx.dialect.nextSeqExpr(),
		conversationID, conversationID,
	).Scan(&nextSeq); err != nil {
		return 0, fmt.Errorf("chatstore next seq: %w", err)
	}
	return nextSeq, nil
}

// appendMessageTx needs a transaction that holds the conversation lock.
func appendMessageTx(ctx context.Context, tx *txn, conversationID, userID, role, content, attachmentsJSON string) (Message, error) {
	return insertMessageTx(ctx, tx, conversationID, userID, role, content, attachmentsJSON, "")
}

// insertMessageTx takes parentID already encoded by storedParent.
func insertMessageTx(ctx context.Context, tx *txn, conversationID, userID, role, content, attachmentsJSON, parentID string) (Message, error) {
	content = TruncateRunes(content, MaxMessageContentRunes)

	var nextSeq, msgCount int
	if err := tx.QueryRowContext(ctx,
		`SELECT `+tx.dialect.nextSeqExpr()+`, (SELECT COUNT(*) FROM messages WHERE conversation_id = ?)`,
		conversationID, conversationID, conversationID,
	).Scan(&nextSeq, &msgCount); err != nil {
		return Message{}, fmt.Errorf("chatstore next seq: %w", err)
	}
	// Cap on the message count, not the shared seq: interactions share the seq
	// space for ordering but must not consume the message budget. A user turn is
	// admitted only while the following assistant reply still fits, so the final
	// slot is reserved for that reply: otherwise a user turn could land in the last
	// slot, its reply would exceed the cap and go unpersisted, and the thread would
	// derive assistant_streaming=true forever. Assistant/finalize appends may use
	// the full cap.
	limit := MaxMessagesPerConversation
	if role == "user" {
		limit = MaxMessagesPerConversation - 1
	}
	if msgCount+1 > limit {
		return Message{}, ErrMessageLimitReached
	}

	msg := Message{ID: uuid.NewString(), Role: role, Content: content, Seq: nextSeq, Attachments: attachmentsJSON}
	const insert = `
		INSERT INTO messages (id, conversation_id, user_id, role, content, seq, created_at, attachments, parent_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
	args := []any{msg.ID, conversationID, userID, role, content, nextSeq, time.Now().UnixMilli(), attachmentsJSON, parentID}
	if tx.dialect == dialectPostgres {
		if _, err := tx.ExecContext(ctx, `WITH ins AS (`+insert+` RETURNING conversation_id)
			UPDATE conversations SET head_id = '' WHERE conversation_id = (SELECT conversation_id FROM ins) AND head_id <> ''`,
			args...,
		); err != nil {
			return Message{}, fmt.Errorf("chatstore append message: %w", err)
		}
		return msg, nil
	}
	if _, err := tx.ExecContext(ctx, insert, args...); err != nil {
		return Message{}, fmt.Errorf("chatstore append message: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE conversations SET head_id = '' WHERE conversation_id = ? AND head_id <> ''`, conversationID,
	); err != nil {
		return Message{}, fmt.Errorf("chatstore reset head: %w", err)
	}
	return msg, nil
}

// UpsertAssistantProgress mirrors a streaming assistant reply into a single row
// for the current turn: it updates the trailing assistant message in place, or
// appends a new assistant message when the latest row is the user's. Returns the
// assistant message id.
func (s *Store) UpsertAssistantProgress(ctx context.Context, conversationID, content, attachmentsJSON string) (string, error) {
	return s.upsertAssistant(ctx, conversationID, content, attachmentsJSON, false)
}

// FinishAssistantReply is UpsertAssistantProgress for the END chunk; it also sets the agent head.
func (s *Store) FinishAssistantReply(ctx context.Context, conversationID, content, attachmentsJSON string) (string, error) {
	return s.upsertAssistant(ctx, conversationID, content, attachmentsJSON, true)
}

func (s *Store) upsertAssistant(ctx context.Context, conversationID, content, attachmentsJSON string, final bool) (string, error) {
	content = TruncateRunes(content, MaxMessageContentRunes)

	tx, err := s.db.beginConversation(ctx, conversationID)
	if err != nil {
		return "", fmt.Errorf("chatstore assistant progress begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after a successful commit

	if tx.dialect == dialectPostgres {
		id, err := updateTrailingAssistant(ctx, tx, conversationID, content, attachmentsJSON, s.podID, final)
		if err != nil {
			return "", err
		}
		if id != "" {
			if err := tx.Commit(); err != nil {
				return "", fmt.Errorf("chatstore assistant progress commit: %w", err)
			}
			return id, nil
		}
	}

	// Never create message rows for a conversation that doesn't exist in the
	// store. Real user conversations are created on send (EnsureForSend) before
	// any assistant turn is persisted, so this only filters internal agent
	// stream traffic (e.g. the SDK handshake "agent-registration"), which would
	// otherwise leave orphan message rows with no owning conversation.
	var one int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM conversations WHERE conversation_id = ? AND deleted_at IS NULL`,
		conversationID,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("chatstore assistant progress conv check: %w", err)
	}

	var (
		lastID   string
		lastRole string
	)
	err = tx.QueryRowContext(ctx, `
		SELECT id, role FROM messages
		WHERE conversation_id = ?
		ORDER BY seq DESC LIMIT 1`,
		conversationID,
	).Scan(&lastID, &lastRole)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("chatstore assistant progress read: %w", err)
	}

	id := lastID
	if lastRole == "assistant" {
		// Attachments arrive on the END chunk; a mid-stream text update carries
		// none, and must not clobber attachments already written on a prior call.
		if attachmentsJSON != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET content = ?, attachments = ? WHERE id = ?`, content, attachmentsJSON, lastID); err != nil {
				return "", fmt.Errorf("chatstore assistant progress update: %w", err)
			}
		} else if _, err := tx.ExecContext(ctx, `UPDATE messages SET content = ? WHERE id = ?`, content, lastID); err != nil {
			return "", fmt.Errorf("chatstore assistant progress update: %w", err)
		}
	} else {
		msg, appendErr := appendMessageTx(ctx, tx, conversationID, "", "assistant", content, attachmentsJSON)
		if appendErr != nil {
			return "", appendErr
		}
		id = msg.ID
	}
	if final {
		err = touchAgentReplyTx(ctx, tx, conversationID, id, s.podID)
	} else {
		err = touchConversationTx(ctx, tx, conversationID)
	}
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("chatstore assistant progress commit: %w", err)
	}
	return id, nil
}

// updateTrailingAssistant grows the latest message in one statement when it is an
// assistant reply, and returns "" when the caller must take the general path.
func updateTrailingAssistant(ctx context.Context, tx *txn, conversationID, content, attachmentsJSON, podID string, final bool) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, `
		WITH last AS (
			SELECT m.id, m.role FROM messages m
			WHERE m.conversation_id = ?
				AND EXISTS (SELECT 1 FROM conversations c WHERE c.conversation_id = m.conversation_id AND c.deleted_at IS NULL)
			ORDER BY m.seq DESC LIMIT 1
		), upd AS (
			UPDATE messages SET content = ?, attachments = CASE WHEN ? = '' THEN attachments ELSE ? END
			WHERE id = (SELECT id FROM last WHERE role = 'assistant')
			RETURNING id
		), touched AS (
			UPDATE conversations
			SET updated_at = ?,
				agent_head_id = CASE WHEN ? THEN (SELECT id FROM upd) ELSE agent_head_id END,
				agent_pod = CASE WHEN ? THEN ? ELSE agent_pod END
			WHERE conversation_id = ? AND EXISTS (SELECT 1 FROM upd)
			RETURNING 1
		)
		SELECT id FROM upd`,
		conversationID, content, attachmentsJSON, attachmentsJSON,
		time.Now().UnixMilli(), final, final, podID, conversationID,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("chatstore assistant progress update: %w", err)
	}
	return id, nil
}

// FinalizeStopped makes an interrupted turn terminal for a conversation owned by
// userID, using `partial` — the full text the client saw at stop time. If no
// assistant row exists yet (latest message is the user's), it appends one so
// AssistantStreaming (derived as "latest message is the user's") resolves to
// false. If an assistant row already exists (progressively persisted), it grows
// that row to `partial` when `partial` is longer — the progressive snapshot lags
// the buffer by up to one throttle interval, so this recovers the tail the user
// saw. It never shrinks a reply. A missing, deleted, or foreign conversation is a
// no-op. Returns true when a row was written.
//
// Ownership + role-check + write run in one transaction, both to scope the write
// to the caller and to serialize against UpsertAssistantProgress so a concurrent
// stop can't produce a second assistant row.
func (s *Store) FinalizeStopped(ctx context.Context, conversationID, userID, partial string) (bool, error) {
	partial = TruncateRunes(partial, MaxMessageContentRunes)

	tx, err := s.db.beginConversation(ctx, conversationID)
	if err != nil {
		return false, fmt.Errorf("chatstore finalize begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after a successful commit

	// The latest message (id/role/content) of the conversation, but only when it
	// exists, is owned by userID, and is not deleted. NULLs (no messages) coalesce
	// to empty strings.
	var lastID, lastRole, lastContent string
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(m.id, ''), COALESCE(m.role, ''), COALESCE(m.content, '')
		FROM conversations c
		LEFT JOIN messages m ON m.id = (
			SELECT id FROM messages
			WHERE conversation_id = c.conversation_id
			ORDER BY seq DESC LIMIT 1
		)
		WHERE c.conversation_id = ? AND c.user_id = ? AND c.deleted_at IS NULL`,
		conversationID, userID,
	).Scan(&lastID, &lastRole, &lastContent)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("chatstore finalize stopped read: %w", err)
	}

	switch {
	case lastRole == "user":
		if _, err := appendMessageTx(ctx, tx, conversationID, "", "assistant", partial, ""); err != nil {
			return false, err
		}
	case lastRole == "assistant" && len(partial) > len(lastContent):
		// Grow the progressively-persisted row to the fuller partial (never shrink).
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET content = ? WHERE id = ?`, partial, lastID); err != nil {
			return false, fmt.Errorf("chatstore finalize grow: %w", err)
		}
	default:
		// No messages, or the persisted reply already covers the partial.
		return false, nil
	}

	if err := touchConversationTx(ctx, tx, conversationID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("chatstore finalize commit: %w", err)
	}
	return true, nil
}

// FinalizeTerminal makes a turn terminal from the agent-response path (an errored
// or otherwise abnormally-ended turn that never wrote an assistant row). Like
// FinalizeStopped it appends `partial` as an assistant row ONLY when the latest
// message is still the user's, so it never shrinks or blanks a completed /
// progressively-persisted reply — important because a spurious error can arrive
// after a turn already reached END (its buffer cleared, so partial is empty).
// Unlike FinalizeStopped it is not ownership-scoped: it runs on the internal
// stream handler, not a user request. No-op for a missing/deleted conversation.
func (s *Store) FinalizeTerminal(ctx context.Context, conversationID, partial string) (bool, error) {
	tx, err := s.db.beginConversation(ctx, conversationID)
	if err != nil {
		return false, fmt.Errorf("chatstore finalize terminal begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after a successful commit

	var lastRole string
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE((
			SELECT role FROM messages m
			WHERE m.conversation_id = c.conversation_id
			ORDER BY m.seq DESC LIMIT 1
		), '')
		FROM conversations c
		WHERE c.conversation_id = ? AND c.deleted_at IS NULL`,
		conversationID,
	).Scan(&lastRole)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("chatstore finalize terminal read: %w", err)
	}
	if lastRole != "user" {
		return false, nil
	}
	if _, err := appendMessageTx(ctx, tx, conversationID, "", "assistant", partial, ""); err != nil {
		return false, err
	}
	if err := touchConversationTx(ctx, tx, conversationID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("chatstore finalize terminal commit: %w", err)
	}
	return true, nil
}

// ReapDanglingUserTurns finalizes active conversations whose latest message is
// still the user's. It is meant to run once on startup, when no turn can be in
// flight and the in-memory turn tracker is empty — so a user-last conversation is
// definitionally a turn that was interrupted before any assistant row was
// persisted (agent crash, or a reschedule between the user append and the first
// progressive write). Appending a terminal (empty) assistant row flips it out of
// the derived assistant_streaming state. Returns the number finalized.
// On a shared store, rows this pod id holds are a previous run's, so they don't protect a turn.
func (s *Store) ReapDanglingUserTurns(ctx context.Context) (int, error) {
	return s.reap(ctx, true)
}

// ReapOrphanedTurns finalizes user-last turns that no live owner holds. Shared stores run it periodically.
func (s *Store) ReapOrphanedTurns(ctx context.Context) (int, error) {
	return s.reap(ctx, false)
}

func (s *Store) reap(ctx context.Context, ownRowsStale bool) (int, error) {
	// Drain the cursor before finalizing: SQLite has one connection.
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.conversation_id
		FROM conversations c
		WHERE c.deleted_at IS NULL AND c.updated_at <= ?
			AND (
				SELECT CASE WHEN m.origin = 'save' THEN '' ELSE m.role END
				FROM messages m
				WHERE m.conversation_id = c.conversation_id
				ORDER BY m.seq DESC LIMIT 1
			) = 'user'`+s.liveOwnerExclusion(ownRowsStale), s.reapArgs(ownRowsStale)...)
	if err != nil {
		return 0, fmt.Errorf("chatstore reap query: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("chatstore reap scan: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("chatstore reap rows: %w", err)
	}
	_ = rows.Close()

	finalized := 0
	for _, id := range ids {
		ok, err := s.FinalizeTerminal(ctx, id, "")
		if err != nil {
			return finalized, fmt.Errorf("chatstore reap finalize %q: %w", id, err)
		}
		if ok {
			finalized++
		}
	}
	return finalized, nil
}

func touchAgentReplyTx(ctx context.Context, tx *txn, conversationID, replyID, podID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE conversations SET updated_at = ?, agent_head_id = ?, agent_pod = ? WHERE conversation_id = ?`,
		time.Now().UnixMilli(), replyID, podID, conversationID); err != nil {
		return fmt.Errorf("chatstore touch conversation: %w", err)
	}
	return nil
}

func touchConversationTx(ctx context.Context, tx *txn, conversationID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE conversations SET updated_at = ? WHERE conversation_id = ?`,
		time.Now().UnixMilli(), conversationID); err != nil {
		return fmt.Errorf("chatstore touch conversation: %w", err)
	}
	return nil
}

// TruncateRunes returns s capped to max runes (never splitting a multi-byte
// rune). Exported so the web adapter can enforce its own caps (titles, message
// bodies) with the same logic the store applies.
func TruncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}
