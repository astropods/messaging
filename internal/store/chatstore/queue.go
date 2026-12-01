package chatstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// QueueLane orders waiting messages: every steer row runs before any queue row.
type QueueLane string

const (
	LaneSteer QueueLane = "steer"
	LaneQueue QueueLane = "queue"
)

// MaxQueuedPerConversation bounds the messages waiting on one conversation.
const MaxQueuedPerConversation = 10

var (
	ErrQueueFull = errors.New("conversation queue full")
	// ErrQueueConversationGone refuses a waiting message for a conversation that is missing or deleted.
	ErrQueueConversationGone = errors.New("queued message conversation is gone")
	// ErrQueuedForwarded refuses a change to a steer the agent may already hold.
	ErrQueuedForwarded = errors.New("queued message already forwarded to the agent")
)

// QueuedMessage is a user message waiting for the conversation's current turn.
type QueuedMessage struct {
	ID              string
	ConversationID  string
	UserID          string
	Lane            QueueLane
	Seq             int64
	Content         string
	AttachmentsJSON string
	Model           string
	// SenderJSON is the sender's identity at enqueue time, replayed on dispatch.
	SenderJSON string
	// Forwarded is set while the agent holds the message as an in-turn steer.
	Forwarded bool
	CreatedAt time.Time
}

const queuedColumns = `id, conversation_id, user_id, lane, seq, content, attachments, model, sender, forwarded, created_at`

const queuedOrder = `ORDER BY CASE lane WHEN 'steer' THEN 0 ELSE 1 END, seq, id`

// Enqueue appends a waiting message, refusing past MaxQueuedPerConversation.
func (s *Store) Enqueue(ctx context.Context, m QueuedMessage) (QueuedMessage, error) {
	tx, err := s.db.beginConversation(ctx, m.ConversationID)
	if err != nil {
		return QueuedMessage{}, fmt.Errorf("chatstore enqueue begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if err := conversationLive(ctx, tx, m.ConversationID); err != nil {
		return QueuedMessage{}, err
	}
	var count int
	var maxSeq int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(MAX(seq), 0) FROM queued_messages WHERE conversation_id = ?`,
		m.ConversationID,
	).Scan(&count, &maxSeq); err != nil {
		return QueuedMessage{}, fmt.Errorf("chatstore enqueue count: %w", err)
	}
	if count >= MaxQueuedPerConversation {
		return QueuedMessage{}, ErrQueueFull
	}

	m.ID = uuid.NewString()
	m.CreatedAt = time.Now()
	// Time-based, so a popped message restored later still sorts before anything sent after it.
	m.Seq = max(maxSeq+1, m.CreatedAt.UnixMicro())
	m.Forwarded = false
	if m.Lane != LaneSteer {
		m.Lane = LaneQueue
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO queued_messages (`+queuedColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?)`,
		m.ID, m.ConversationID, m.UserID, string(m.Lane), m.Seq, m.Content, m.AttachmentsJSON, m.Model, m.SenderJSON, m.CreatedAt.UnixMilli(),
	); err != nil {
		return QueuedMessage{}, fmt.Errorf("chatstore enqueue insert: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return QueuedMessage{}, fmt.Errorf("chatstore enqueue commit: %w", err)
	}
	return m, nil
}

// ListQueued returns the waiting messages in dispatch order.
func (s *Store) ListQueued(ctx context.Context, conversationID string) ([]QueuedMessage, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+queuedColumns+` FROM queued_messages WHERE conversation_id = ? `+queuedOrder,
		conversationID,
	)
	if err != nil {
		return nil, fmt.Errorf("chatstore list queued: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []QueuedMessage
	for rows.Next() {
		m, err := scanQueued(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) GetQueued(ctx context.Context, conversationID, id string) (QueuedMessage, bool, error) {
	m, err := scanQueued(s.db.QueryRowContext(ctx,
		`SELECT `+queuedColumns+` FROM queued_messages WHERE conversation_id = ? AND id = ?`,
		conversationID, id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return QueuedMessage{}, false, nil
	}
	if err != nil {
		return QueuedMessage{}, false, err
	}
	return m, true, nil
}

// PopQueued takes the message id, or the next waiting one in dispatch order when id is empty; steerOnly skips the queue lane.
func (s *Store) PopQueued(ctx context.Context, conversationID, id string, steerOnly bool) (QueuedMessage, bool, error) {
	tx, err := s.db.beginConversation(ctx, conversationID)
	if err != nil {
		return QueuedMessage{}, false, fmt.Errorf("chatstore pop queued begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	filter := ` WHERE conversation_id = ?`
	args := []any{conversationID}
	if id != "" {
		filter += ` AND id = ?`
		args = append(args, id)
	} else {
		// A forwarded steer is the agent's until its outcome pops it by id.
		filter += ` AND forwarded = 0`
	}
	if steerOnly {
		filter += ` AND lane = 'steer'`
	}
	var pick string
	err = tx.QueryRowContext(ctx, `SELECT id FROM queued_messages`+filter+` `+queuedOrder+` LIMIT 1`, args...).Scan(&pick)
	if errors.Is(err, sql.ErrNoRows) {
		return QueuedMessage{}, false, nil
	}
	if err != nil {
		return QueuedMessage{}, false, fmt.Errorf("chatstore pop queued pick: %w", err)
	}
	// Remove, update and forward take no conversation lock, so the delete re-applies the filter and returns the row as deleted.
	m, err := scanQueued(tx.QueryRowContext(ctx,
		`DELETE FROM queued_messages`+filter+` AND id = ? RETURNING `+queuedColumns, append(args, pick)...))
	if errors.Is(err, sql.ErrNoRows) {
		return QueuedMessage{}, false, nil
	}
	if err != nil {
		return QueuedMessage{}, false, fmt.Errorf("chatstore pop queued delete: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return QueuedMessage{}, false, fmt.Errorf("chatstore pop queued commit: %w", err)
	}
	return m, true, nil
}

// RemoveQueued reports false when the message is gone, and ErrQueuedForwarded while the agent holds it.
func (s *Store) RemoveQueued(ctx context.Context, conversationID, userID, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM queued_messages WHERE conversation_id = ? AND id = ? AND user_id = ? AND forwarded = 0`,
		conversationID, id, userID,
	)
	if err != nil {
		return false, fmt.Errorf("chatstore remove queued: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return true, nil
	}
	return false, s.queuedRefusal(ctx, conversationID, userID, id)
}

// UpdateQueued replaces the owner's waiting message, with the same results as RemoveQueued.
func (s *Store) UpdateQueued(ctx context.Context, conversationID, userID, id, content, attachmentsJSON, model string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE queued_messages SET content = ?, attachments = ?, model = ?
		WHERE conversation_id = ? AND id = ? AND user_id = ? AND forwarded = 0`,
		content, attachmentsJSON, model, conversationID, id, userID,
	)
	if err != nil {
		return false, fmt.Errorf("chatstore update queued: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return true, nil
	}
	return false, s.queuedRefusal(ctx, conversationID, userID, id)
}

// queuedRefusal tells a held steer (ErrQueuedForwarded) from a message that is gone or another user's (nil).
func (s *Store) queuedRefusal(ctx context.Context, conversationID, userID, id string) error {
	m, ok, err := s.GetQueued(ctx, conversationID, id)
	if err != nil {
		return err
	}
	if ok && m.UserID == userID && m.Forwarded {
		return ErrQueuedForwarded
	}
	return nil
}

// RestoreQueued puts a popped message back in its place, waiting, after its dispatch failed.
// It skips the limit, since the message held its place before the pop.
func (s *Store) RestoreQueued(ctx context.Context, m QueuedMessage) error {
	tx, err := s.db.beginConversation(ctx, m.ConversationID)
	if err != nil {
		return fmt.Errorf("chatstore restore queued begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	if err := conversationLive(ctx, tx, m.ConversationID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO queued_messages (`+queuedColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?)`,
		m.ID, m.ConversationID, m.UserID, string(m.Lane), m.Seq, m.Content, m.AttachmentsJSON, m.Model, m.SenderJSON, m.CreatedAt.UnixMilli(),
	); err != nil {
		return fmt.Errorf("chatstore restore queued: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("chatstore restore queued commit: %w", err)
	}
	return nil
}

func conversationLive(ctx context.Context, tx *txn, conversationID string) error {
	var deletedAt sql.NullInt64
	err := tx.QueryRowContext(ctx,
		`SELECT deleted_at FROM conversations WHERE conversation_id = ?`, conversationID,
	).Scan(&deletedAt)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && deletedAt.Valid) {
		return ErrQueueConversationGone
	}
	if err != nil {
		return fmt.Errorf("chatstore queued conversation lookup: %w", err)
	}
	return nil
}

// SetQueuedForwarded flips an in-turn steer's hold and reports false when the message was gone or already in that state.
func (s *Store) SetQueuedForwarded(ctx context.Context, conversationID, id string, forwarded bool) (bool, error) {
	from, to := 0, 1
	if !forwarded {
		from, to = 1, 0
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE queued_messages SET forwarded = ? WHERE conversation_id = ? AND id = ? AND forwarded = ? AND lane = 'steer'`, to, conversationID, id, from,
	)
	if err != nil {
		return false, fmt.Errorf("chatstore set queued forwarded: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ClearForwarded returns every in-turn steer of a conversation to the waiting state.
func (s *Store) ClearForwarded(ctx context.Context, conversationID string) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE queued_messages SET forwarded = 0 WHERE conversation_id = ? AND forwarded = 1`, conversationID,
	); err != nil {
		return fmt.Errorf("chatstore clear forwarded: %w", err)
	}
	return nil
}

// SetQueuePaused stops or resumes dispatch of a conversation's waiting messages.
func (s *Store) SetQueuePaused(ctx context.Context, conversationID string, paused bool) error {
	v := 0
	if paused {
		v = 1
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE conversations SET queue_paused = ? WHERE conversation_id = ?`, v, conversationID,
	); err != nil {
		return fmt.Errorf("chatstore set queue paused: %w", err)
	}
	return nil
}

// QueuePaused reports whether dispatch of the conversation's waiting messages is stopped.
func (s *Store) QueuePaused(ctx context.Context, conversationID string) (bool, error) {
	var v int
	err := s.db.QueryRowContext(ctx,
		`SELECT queue_paused FROM conversations WHERE conversation_id = ?`, conversationID,
	).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("chatstore queue paused: %w", err)
	}
	return v != 0, nil
}

func scanQueued(row rowScanner) (QueuedMessage, error) {
	var (
		m         QueuedMessage
		lane      string
		forwarded int
		created   int64
	)
	if err := row.Scan(&m.ID, &m.ConversationID, &m.UserID, &lane, &m.Seq, &m.Content,
		&m.AttachmentsJSON, &m.Model, &m.SenderJSON, &forwarded, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return QueuedMessage{}, err
		}
		return QueuedMessage{}, fmt.Errorf("chatstore scan queued: %w", err)
	}
	m.Lane = QueueLane(lane)
	m.Forwarded = forwarded != 0
	m.CreatedAt = time.UnixMilli(created)
	return m, nil
}
