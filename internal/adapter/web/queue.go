package web

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/astropods/messaging/internal/authz"
	"github.com/astropods/messaging/internal/store/chatstore"
	pb "github.com/astropods/messaging/pkg/gen/astro/messaging/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// sendModeSteer joins the running turn when the agent supports it, else runs next.
	sendModeSteer     = "steer"
	sendModeQueue     = "queue"
	sendModeInterrupt = "interrupt"
)

const EventQueue = "queue"

func validSendMode(mode string) bool {
	switch mode {
	case "", sendModeSteer, sendModeQueue, sendModeInterrupt:
		return true
	}
	return false
}

// Room chats carry a grant the sidecar keeps only in memory, so a waiting room send could not replay it.
func (h *Handlers) queueable(req SendMessageRequest, roomID string) bool {
	return req.Mode != "" && h.chatStore != nil && req.EditOf == "" && roomID == ""
}

func (h *Handlers) queueSupported() bool {
	return h != nil && h.chatStore != nil && h.turns != nil
}

func (h *Handlers) steeringSupported() bool {
	if h.agentConfigStore == nil {
		return false
	}
	cfg := h.agentConfigStore.Get()
	return cfg != nil && cfg.GetSupportsSteering()
}

type queuedSender struct {
	UserID    string `json:"user_id"`
	Username  string `json:"username,omitempty"`
	Email     string `json:"email,omitempty"`
	AvatarURL string `json:"avatar_url,omitempty"`
}

type queuedSendResponse struct {
	Queued      bool   `json:"queued"`
	QueueItemID string `json:"queue_item_id"`
	// Delivery is "in_turn", "next_turn", or "now" (an interrupt).
	Delivery string `json:"delivery"`
}

func (h *Handlers) handleQueuedSend(w http.ResponseWriter, r *http.Request, session *Session, conversationID string, req SendMessageRequest) {
	ctx := r.Context()
	conv, err := h.chatStore.Get(ctx, conversationID)
	if err != nil {
		slog.Error("[Web] chat queue owner lookup failed", "conversation", conversationID, "err", err)
		http.Error(w, "chat temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if conv == nil || conv.UserID != session.UserID {
		http.Error(w, "conversation not found", http.StatusNotFound)
		return
	}
	if conv.RoomID != "" {
		writeRoomMismatch(w)
		return
	}
	attachments, fail := h.resolveQueuedAttachments(ctx, req.Attachments, session.UserID)
	if fail != nil {
		fail.write(w)
		return
	}
	sender, err := json.Marshal(queuedSender{
		UserID: session.UserID, Username: session.Username, Email: session.Email, AvatarURL: session.AvatarURL,
	})
	if err != nil {
		http.Error(w, "chat temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	lane := chatstore.LaneQueue
	if req.Mode != sendModeQueue {
		lane = chatstore.LaneSteer
	}
	item, err := h.chatStore.Enqueue(ctx, chatstore.QueuedMessage{
		ConversationID:  conversationID,
		UserID:          session.UserID,
		Lane:            lane,
		Content:         req.Content,
		AttachmentsJSON: marshalAttachments(attachments),
		Model:           req.Model,
		SenderJSON:      string(sender),
	})
	if errors.Is(err, chatstore.ErrQueueConversationGone) {
		http.Error(w, "conversation not found", http.StatusNotFound)
		return
	}
	if errors.Is(err, chatstore.ErrQueueFull) {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":             "queue_full",
			"error_description": "too many messages are waiting on this conversation",
		})
		return
	}
	if err != nil {
		slog.Error("[Web] chat enqueue failed", "conversation", conversationID, "err", err)
		http.Error(w, "chat temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	delivery := "next_turn"
	user := &pb.User{Id: session.UserID, Username: session.Username}
	switch {
	case req.Mode == sendModeInterrupt:
		h.broadcastQueue(ctx, conversationID)
		if h.interruptWith(ctx, conversationID, item.ID, user) == dispatchStarted {
			delivery = "now"
		}
		writeJSON(w, http.StatusAccepted, queuedSendResponse{Queued: true, QueueItemID: item.ID, Delivery: delivery})
		return
	case req.Mode == sendModeSteer && len(attachments) == 0 && h.steeringSupported() && h.turns.hasStartedTurn(conversationID):
		if h.forwardSteer(ctx, conversationID, item, user) {
			delivery = "in_turn"
		}
	}
	h.broadcastQueue(ctx, conversationID)
	// The turn may have ended between the failed claim and the insert.
	h.startNextQueued(context.WithoutCancel(ctx), conversationID, "")
	writeJSON(w, http.StatusAccepted, queuedSendResponse{Queued: true, QueueItemID: item.ID, Delivery: delivery})
}

func (h *Handlers) resolveQueuedAttachments(ctx context.Context, in []sendAttachmentInput, owner string) ([]chatAttachment, *sendFailure) {
	if len(in) > maxAttachmentsPerMessage {
		return nil, httpFailure(http.StatusRequestEntityTooLarge, "too many attachments")
	}
	var out []chatAttachment
	for _, a := range in {
		att, ok := resolveAttachment(ctx, h.fileStore, a.Key, owner)
		if !ok {
			return nil, httpFailure(http.StatusBadRequest, "unknown attachment")
		}
		out = append(out, att)
	}
	return out, nil
}

type dispatch int

const (
	dispatchNone dispatch = iota
	dispatchStarted
	// dispatchBusy: another dispatch already started this conversation's next turn.
	dispatchBusy
)

func (h *Handlers) queueLock(conversationID string) *sync.Mutex {
	f := fnv.New32a()
	_, _ = f.Write([]byte(conversationID))
	return &h.queueLocks[f.Sum32()%uint32(len(h.queueLocks))]
}

// An empty id takes the next message and honors a pause; a named id runs that message regardless.
func (h *Handlers) startNextQueued(ctx context.Context, conversationID, id string) dispatch {
	if !h.queueSupported() {
		return dispatchNone
	}
	// Released before the forward: a synchronous transport delivers the reply's END, which dispatches again, before msgHandler returns.
	mu := h.queueLock(conversationID)
	mu.Lock()
	if !h.turns.claim(conversationID) {
		started := h.turns.hasStartedTurn(conversationID)
		mu.Unlock()
		if started {
			return dispatchBusy
		}
		return dispatchNone
	}
	release := func() { h.turns.release(conversationID) }
	item, ok := h.popForDispatch(ctx, conversationID, id)
	if !ok {
		// Under the lock, so an enqueue's recheck never meets a claim that is about to start nothing.
		release()
		mu.Unlock()
		return dispatchNone
	}
	mu.Unlock()
	defer release()

	var sender queuedSender
	_ = json.Unmarshal([]byte(item.SenderJSON), &sender)
	if sender.UserID == "" {
		sender.UserID = item.UserID
	}
	session := &Session{UserID: sender.UserID, Username: sender.Username, Email: sender.Email, AvatarURL: sender.AvatarURL}

	allowed, err := h.stillAuthorized(ctx, session.UserID)
	if err != nil {
		h.failDispatch(ctx, conversationID, item, "We couldn't check your access to this agent.")
		return dispatchNone
	}
	if !allowed {
		h.pauseQueue(ctx, conversationID)
		h.broadcastQueue(ctx, conversationID)
		h.sendErrorEvent(conversationID, "QUEUED_MESSAGE_REFUSED", "You no longer have access to this agent, so a waiting message was not sent.")
		return dispatchNone
	}

	req := SendMessageRequest{Content: item.Content, Model: item.Model}
	for _, a := range unmarshalAttachments(item.AttachmentsJSON) {
		req.Attachments = append(req.Attachments, sendAttachmentInput{Key: a.Key})
	}
	if !h.offersModel(req.Model) {
		req.Model = ""
	}
	_, fail := h.startUserTurn(ctx, conversationID, session, req, "", "", true)
	if fail != nil {
		// A persisted failure is a failed forward, which already paused the queue.
		if !fail.persisted {
			h.failDispatch(ctx, conversationID, item, fail.notice)
		}
		return dispatchNone
	}
	h.broadcastQueue(ctx, conversationID)
	return dispatchStarted
}

func (h *Handlers) popForDispatch(ctx context.Context, conversationID, id string) (chatstore.QueuedMessage, bool) {
	if owned, err := h.clusterClaim(ctx, conversationID); err != nil || !owned {
		return chatstore.QueuedMessage{}, false
	}
	if id == "" {
		paused, err := h.chatStore.QueuePaused(ctx, conversationID)
		if err != nil || paused {
			return chatstore.QueuedMessage{}, false
		}
	}
	item, ok, err := h.chatStore.PopQueued(ctx, conversationID, id, false)
	if err != nil {
		slog.Error("[Web] chat pop queued failed", "conversation", conversationID, "err", err)
	}
	return item, err == nil && ok
}

// failDispatch puts back a message that never reached the thread, so a failure pauses the queue without losing it.
func (h *Handlers) failDispatch(ctx context.Context, conversationID string, item chatstore.QueuedMessage, notice string) {
	if err := h.chatStore.RestoreQueued(ctx, item); err != nil {
		slog.Error("[Web] chat restore queued failed", "conversation", conversationID, "err", err)
	}
	h.pauseQueue(ctx, conversationID)
	if notice != "" {
		h.sendErrorEvent(conversationID, "QUEUED_MESSAGE_FAILED", "A waiting message could not be sent: "+notice)
	}
	h.broadcastQueue(ctx, conversationID)
}

// returnHeldSteers runs at a turn's END: an agent reports a delivered steer before END, so one still held was never delivered.
func (h *Handlers) returnHeldSteers(ctx context.Context, conversationID string) {
	if !h.queueSupported() {
		return
	}
	items, err := h.chatStore.ListQueued(ctx, conversationID)
	if err != nil || !slices.ContainsFunc(items, func(m chatstore.QueuedMessage) bool { return m.Forwarded }) {
		return
	}
	if err := h.chatStore.ClearForwarded(ctx, conversationID); err != nil {
		slog.Error("[Web] chat clear forwarded failed", "conversation", conversationID, "err", err)
		return
	}
	h.broadcastQueue(ctx, conversationID)
}

func (h *Handlers) stillAuthorized(ctx context.Context, userID string) (bool, error) {
	if h.authz == nil {
		return true, nil
	}
	res, err := h.authz.Authorize(ctx, authz.IdentityTypeUser, userID, authz.AdapterWeb, "")
	if err != nil {
		slog.Warn("[Web] authz check for queued message failed", "user_id", userID, "err", err) //nolint:gosec // userID comes from a trusted header at enqueue time
		return false, err
	}
	return res.Allowed, nil
}

func (h *Handlers) interruptWith(ctx context.Context, conversationID, id string, user *pb.User) dispatch {
	if owner := h.remoteOwner(ctx, conversationID); owner != "" {
		// The message waits in place: the owner runs it when its turn ends.
		return dispatchNone
	}
	h.haltTurn(ctx, conversationID, user)
	if err := h.chatStore.ClearForwarded(ctx, conversationID); err != nil {
		slog.Error("[Web] chat clear forwarded failed", "conversation", conversationID, "err", err)
	}
	return h.startNextQueued(context.WithoutCancel(ctx), conversationID, id)
}

func (h *Handlers) forwardSteer(ctx context.Context, conversationID string, item chatstore.QueuedMessage, user *pb.User) bool {
	if h.feedbackHandler == nil {
		return false
	}
	marked, err := h.chatStore.SetQueuedForwarded(ctx, conversationID, item.ID, true)
	if err != nil {
		slog.Error("[Web] chat mark steer forwarded failed", "conversation", conversationID, "err", err)
	}
	if !marked {
		return false
	}
	err = h.feedbackHandler(ctx, &pb.PlatformFeedback{
		ConversationId: conversationID,
		Timestamp:      timestamppb.Now(),
		Feedback: &pb.PlatformFeedback_Steer{
			Steer: &pb.SteerMessage{MessageId: item.ID, Content: item.Content},
		},
		User: user,
	})
	if err != nil {
		slog.Warn("[Web] steer not delivered to agent", "conversation", conversationID, "err", err)
		_, _ = h.chatStore.SetQueuedForwarded(ctx, conversationID, item.ID, false)
		return false
	}
	return true
}

// A delivered steer splits the reply: the partial is saved, then the user row, then a fresh bubble.
func (h *Handlers) applySteerOutcome(ctx context.Context, conversationID string, outcome *pb.SteerOutcome) {
	if h == nil || h.chatStore == nil || outcome.GetMessageId() == "" {
		return
	}
	if !outcome.GetDelivered() {
		if changed, _ := h.chatStore.SetQueuedForwarded(ctx, conversationID, outcome.GetMessageId(), false); changed {
			h.broadcastQueue(ctx, conversationID)
			// The turn may have ended while the agent held it; with no turn running this one starts it.
			h.startNextQueued(context.WithoutCancel(ctx), conversationID, "")
		}
		return
	}
	// An outcome for a steer no longer held belongs to a turn that was stopped or replaced.
	if held, ok, err := h.chatStore.GetQueued(ctx, conversationID, outcome.GetMessageId()); err != nil || !ok || !held.Forwarded {
		return
	}
	item, ok, err := h.chatStore.PopQueued(ctx, conversationID, outcome.GetMessageId(), false)
	if err != nil || !ok {
		return
	}
	if h.turns != nil {
		if buffered := h.turns.content(conversationID); buffered != "" {
			if _, err := h.chatStore.UpsertAssistantProgress(ctx, conversationID, buffered, ""); err != nil && !errors.Is(err, chatstore.ErrMessageLimitReached) {
				slog.Error("[Web] flush before steer failed", "conversation", conversationID, "err", err)
			}
		}
		h.turns.startFreshBuffer(conversationID)
	}
	h.persistInjected(ctx, conversationID, item.UserID, "user", item.Content)
	h.broadcastQueue(ctx, conversationID)
}

// The turn that held forwarded steers is over, so they return to waiting.
func (h *Handlers) pauseQueue(ctx context.Context, conversationID string) {
	if h == nil || h.chatStore == nil {
		return
	}
	items, err := h.chatStore.ListQueued(ctx, conversationID)
	if err != nil || len(items) == 0 {
		return
	}
	if err := h.chatStore.ClearForwarded(ctx, conversationID); err != nil {
		slog.Error("[Web] chat clear forwarded failed", "conversation", conversationID, "err", err)
	}
	if err := h.chatStore.SetQueuePaused(ctx, conversationID, true); err != nil {
		slog.Error("[Web] chat pause queue failed", "conversation", conversationID, "err", err)
		return
	}
	h.broadcastQueue(ctx, conversationID)
}

func (h *Handlers) resumeQueue(ctx context.Context, conversationID string) {
	if h == nil || h.chatStore == nil {
		return
	}
	paused, err := h.chatStore.QueuePaused(ctx, conversationID)
	if err != nil || !paused {
		return
	}
	if err := h.chatStore.SetQueuePaused(ctx, conversationID, false); err != nil {
		slog.Error("[Web] chat resume queue failed", "conversation", conversationID, "err", err)
		return
	}
	h.broadcastQueue(ctx, conversationID)
}

type queuedMessageData struct {
	ID          string           `json:"id"`
	Lane        string           `json:"lane"`
	Content     string           `json:"content"`
	Attachments []chatAttachment `json:"attachments,omitempty"`
	Model       string           `json:"model,omitempty"`
	Forwarded   bool             `json:"forwarded"`
	CreatedAt   string           `json:"created_at"`
}

type queueEventData struct {
	Type   string              `json:"type"`
	Items  []queuedMessageData `json:"items"`
	Paused bool                `json:"paused"`
}

func (h *Handlers) queueState(ctx context.Context, conversationID string) ([]queuedMessageData, bool) {
	if h.chatStore == nil {
		return nil, false
	}
	items, err := h.chatStore.ListQueued(ctx, conversationID)
	if err != nil {
		slog.Error("[Web] chat list queued failed", "conversation", conversationID, "err", err)
		return nil, false
	}
	paused, _ := h.chatStore.QueuePaused(ctx, conversationID)
	out := make([]queuedMessageData, 0, len(items))
	for _, m := range items {
		out = append(out, queuedMessageData{
			ID:          m.ID,
			Lane:        string(m.Lane),
			Content:     m.Content,
			Attachments: unmarshalAttachments(m.AttachmentsJSON),
			Model:       m.Model,
			Forwarded:   m.Forwarded,
			CreatedAt:   m.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	return out, paused && len(out) > 0
}

func (h *Handlers) broadcastQueue(ctx context.Context, conversationID string) {
	if h.connManager == nil {
		return
	}
	items, paused := h.queueState(ctx, conversationID)
	data, err := json.Marshal(queueEventData{Type: EventQueue, Items: items, Paused: paused})
	if err != nil {
		return
	}
	h.connManager.Broadcast(conversationID, SSEEvent{Event: EventQueue, Data: string(data)})
}

func (h *Handlers) ownedQueueConversation(w http.ResponseWriter, r *http.Request) (*Session, string, bool) {
	session := h.authenticate(w, r)
	if session == nil {
		return nil, "", false
	}
	conversationID := r.PathValue("id")
	if !h.queueSupported() {
		http.Error(w, "queue unavailable", http.StatusNotFound)
		return nil, "", false
	}
	conv, err := h.chatStore.Get(r.Context(), conversationID)
	if err != nil {
		http.Error(w, "chat temporarily unavailable", http.StatusServiceUnavailable)
		return nil, "", false
	}
	if conv == nil || conv.UserID != session.UserID {
		http.Error(w, "conversation not found", http.StatusNotFound)
		return nil, "", false
	}
	return session, conversationID, true
}

func writeQueuedForwarded(w http.ResponseWriter) {
	writeJSON(w, http.StatusConflict, map[string]string{
		"error":             "already_forwarded",
		"error_description": "the agent already has this message",
	})
}

// HandleDeleteQueued handles DELETE /api/conversations/{id}/queue/{itemId}.
func (h *Handlers) HandleDeleteQueued(w http.ResponseWriter, r *http.Request) {
	session, conversationID, ok := h.ownedQueueConversation(w, r)
	if !ok {
		return
	}
	removed, err := h.chatStore.RemoveQueued(r.Context(), conversationID, session.UserID, r.PathValue("itemId"))
	if errors.Is(err, chatstore.ErrQueuedForwarded) {
		writeQueuedForwarded(w)
		return
	}
	if err != nil {
		http.Error(w, "chat temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if !removed {
		http.Error(w, "queued message not found", http.StatusNotFound)
		return
	}
	h.broadcastQueue(r.Context(), conversationID)
	w.WriteHeader(http.StatusNoContent)
}

// HandleUpdateQueued handles PUT /api/conversations/{id}/queue/{itemId}.
func (h *Handlers) HandleUpdateQueued(w http.ResponseWriter, r *http.Request) {
	session, conversationID, ok := h.ownedQueueConversation(w, r)
	if !ok {
		return
	}
	var req SendMessageRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if req.Content == "" && len(req.Attachments) == 0 {
		http.Error(w, "Content or attachment is required", http.StatusBadRequest)
		return
	}
	if !h.offersModel(req.Model) {
		writeInvalidModel(w)
		return
	}
	attachments, fail := h.resolveQueuedAttachments(r.Context(), req.Attachments, session.UserID)
	if fail != nil {
		fail.write(w)
		return
	}
	updated, err := h.chatStore.UpdateQueued(r.Context(), conversationID, session.UserID, r.PathValue("itemId"),
		req.Content, marshalAttachments(attachments), req.Model)
	if errors.Is(err, chatstore.ErrQueuedForwarded) {
		writeQueuedForwarded(w)
		return
	}
	if err != nil {
		http.Error(w, "chat temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if !updated {
		http.Error(w, "queued message not found", http.StatusNotFound)
		return
	}
	h.broadcastQueue(r.Context(), conversationID)
	w.WriteHeader(http.StatusNoContent)
}

// HandleInterruptQueued handles POST /api/conversations/{id}/queue/{itemId}/interrupt, stopping any running turn.
func (h *Handlers) HandleInterruptQueued(w http.ResponseWriter, r *http.Request) {
	session, conversationID, ok := h.ownedQueueConversation(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	itemID := r.PathValue("itemId")
	item, found, err := h.chatStore.GetQueued(ctx, conversationID, itemID)
	if err != nil {
		http.Error(w, "chat temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if !found || item.UserID != session.UserID {
		http.Error(w, "queued message not found", http.StatusNotFound)
		return
	}
	if h.turns.isStreaming(conversationID) {
		h.interruptWith(ctx, conversationID, itemID, &pb.User{Id: session.UserID, Username: session.Username})
	} else {
		h.startNextQueued(context.WithoutCancel(ctx), conversationID, itemID)
	}
	w.WriteHeader(http.StatusAccepted)
}
