package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/astropods/messaging/internal/adapter"
	"github.com/astropods/messaging/internal/authz"
	"github.com/astropods/messaging/internal/store"
	"github.com/astropods/messaging/internal/store/chatstore"
	"github.com/astropods/messaging/internal/store/files"
	pb "github.com/astropods/messaging/pkg/gen/astro/messaging/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Handlers contains HTTP handlers for the web adapter
type Handlers struct {
	connManager      *ConnectionManager
	sessionManager   SessionManager
	authz            authz.Authorizer // nil = skip authz (dev convenience)
	msgHandler       adapter.MessageHandler
	feedbackHandler  adapter.FeedbackHandler
	audioForwarder   adapter.AudioForwarder
	threadStore      *store.ThreadHistoryStore
	agentConfigStore *store.AgentConfigStore
	agentReadiness   adapter.AgentReadiness
	// chatStore persists the platform chat UI thread (sidebar + bodies) in
	// the sidecar-local SQLite database on a shared persistent volume.
	chatStore *chatstore.Store

	cluster      Bus
	clusterState *clusterState
	// fileStore backs the agent files API (upload/download) on the shared
	// persistent volume. nil disables the feature (no FILES_DIR configured).
	fileStore files.FileStore
	// Zero means the default limit; see files.EffectiveLimit.
	fileLimit int64
	// turns tracks per-conversation streaming state so a client stop can drop
	// the agent's late output and persist the partial. Shared with WebAdapter.
	turns *turnTracker
	// freshSubscribeSettle: wait before the terminal fallback (see settleFreshSubscribe).
	freshSubscribeSettle time.Duration
	interactions         store.InteractionStore // shared with WebAdapter
	rooms                *roomChats
	// queueLocks order a conversation's dispatch against its enqueue-then-recheck, so no message is stranded as a turn ends.
	queueLocks [64]sync.Mutex
}

// NewHandlers creates a new Handlers instance
func NewHandlers(connManager *ConnectionManager, sessionManager SessionManager, threadStore *store.ThreadHistoryStore, agentConfigStore *store.AgentConfigStore) *Handlers {
	return &Handlers{
		connManager:      connManager,
		sessionManager:   sessionManager,
		threadStore:      threadStore,
		agentConfigStore: agentConfigStore,
		rooms:            newRoomChats(),
	}
}

// SetAuthorizer wires the authorizer used to gate every API request. nil
// disables the check (dev mode); production wiring sets a real Authorizer
// in main.
func (h *Handlers) SetAuthorizer(a authz.Authorizer) {
	h.authz = a
}

// authenticate runs both authn (session) and authz (allowed-to-use-this-deployment).
// On success it returns the session; on failure it has already written the
// response and returns nil — the caller should `return` immediately.
//
// Centralising authn+authz here keeps every protected handler a single guard
// line and makes it impossible to forget the authz check on a new endpoint.
func (h *Handlers) authenticate(w http.ResponseWriter, r *http.Request) *Session {
	return h.authenticateWithErrorWriter(w, r, http.Error)
}

// authenticateWithErrorWriter lets an API surface opt into its own error
// envelope without changing authentication or authorization semantics for
// existing adapters.
func (h *Handlers) authenticateWithErrorWriter(
	w http.ResponseWriter,
	r *http.Request,
	writeError func(http.ResponseWriter, string, int),
) *Session {
	ctx := r.Context()

	session, err := h.sessionManager.ValidateRequest(ctx, r)
	if err != nil {
		writeError(w, "Authentication error", http.StatusInternalServerError)
		return nil
	}
	if session == nil {
		writeError(w, "Unauthorized", http.StatusUnauthorized)
		return nil
	}

	if h.authz != nil {
		// Web identity is a globally-unique WorkOS user_id, so no scope.
		// The resolved user_id is the same value we sent in — no need to
		// thread it back through the handler.
		res, err := h.authz.Authorize(ctx, authz.IdentityTypeUser, session.UserID, authz.AdapterWeb, "")
		if err != nil {
			// Fail closed on authz transport errors — better to return a 503
			// than to silently drop the check.
			slog.Warn("[Web] authz check failed", "user_id", session.UserID, "err", err) //nolint:gosec // session.UserID is from a trusted ALB OIDC header
			writeError(w, "Authorization unavailable", http.StatusServiceUnavailable)
			return nil
		}
		if !res.Allowed {
			slog.Warn("[Web] authz denied", "user_id", session.UserID) //nolint:gosec // session.UserID is from a trusted ALB OIDC header
			writeError(w, "Forbidden", http.StatusForbidden)
			return nil
		}
	}

	return session
}

// SetMessageHandler sets the message handler
func (h *Handlers) SetMessageHandler(handler adapter.MessageHandler) {
	h.msgHandler = handler
}

// SetFeedbackHandler sets the handler that forwards platform feedback (the chat
// "stop generating" StreamControl) to the agent over the gRPC stream.
func (h *Handlers) SetFeedbackHandler(handler adapter.FeedbackHandler) {
	h.feedbackHandler = handler
}

// SetAudioForwarder sets the audio streaming forwarder
func (h *Handlers) SetAudioForwarder(fwd adapter.AudioForwarder) {
	h.audioForwarder = fwd
}

// CreateConversationRequest represents a request to create a new conversation
type CreateConversationRequest struct {
	Title    string            `json:"title,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// CreateConversationResponse represents the response to a conversation creation
type CreateConversationResponse struct {
	ConversationID string `json:"conversation_id"`
	CreatedAt      string `json:"created_at"`
}

// maxAttachmentsPerMessage bounds how many files one message may reference,
// keeping a send from fanning out into unbounded metadata reads / storage.
const maxAttachmentsPerMessage = 16

// SendMessageRequest represents a request to send a message
type SendMessageRequest struct {
	Content string `json:"content"`
	// Attachments references files already uploaded via the files API (by key).
	// The bytes are not inlined — only the key + display metadata ride the send.
	Attachments []sendAttachmentInput `json:"attachments,omitempty"`
	// EditOf is a user message this one replaces, on a new branch.
	EditOf string `json:"edit_of,omitempty"`
	// ParentID is the newest message the client shows; a stale one gets 409 stale_branch.
	ParentID string `json:"parent_id,omitempty"`
	// Model must be one of the agent's AgentConfig.models; unset leaves the choice to the agent.
	Model string `json:"model,omitempty"`
	// Mode is "steer", "queue", or "interrupt"; unset, a send during a turn gets 409.
	Mode string `json:"mode,omitempty"`
}

// sendAttachmentInput is a client-declared attachment reference on a send. Only
// Key is trusted; the authoritative name/size/content-type are re-read from the
// file store so a client can't misrepresent a file it doesn't own metadata for.
type sendAttachmentInput struct {
	Key string `json:"key"`
}

// SendMessageResponse represents the response to a message send
type SendMessageResponse struct {
	MessageID string `json:"message_id"`
	Timestamp string `json:"timestamp"`
}

// HandleCreateConversation handles POST /api/conversations
func (h *Handlers) HandleCreateConversation(w http.ResponseWriter, r *http.Request) {
	// Authenticate the request (session) and authorize against this
	// deployment's grants. authenticate writes the response on failure.
	session := h.authenticate(w, r)
	if session == nil {
		return
	}

	// Parse request
	var req CreateConversationRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req) // Allow empty body
	}

	// Generate conversation ID
	conversationID := uuid.NewString()

	// Persist the conversation row (title is derived later, on first send).
	if h.chatStore != nil {
		if err := h.chatStore.Upsert(r.Context(), conversationID, session.UserID, ""); err != nil {
			slog.Error("[Web] chat persist create conversation failed", "err", err)
		}
	}
	if roomID := r.Header.Get(HeaderRoomID); roomID != "" {
		if err := h.bindRoom(r.Context(), conversationID, session.UserID, roomID); err != nil {
			slog.Error("[Web] chat bind room failed", "err", err)
			http.Error(w, "failed to create conversation", http.StatusInternalServerError)
			return
		}
		h.rooms.set(conversationID, roomID, r.Header.Get(HeaderRoomGrant), time.Now())
	}

	resp := CreateConversationResponse{
		ConversationID: conversationID,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Error(fmt.Sprintf("[Web] Encode error on create conversation: %v", err))
	}
	slog.Debug(fmt.Sprintf("[Web] Conversation created: id=%q, user=%q", conversationID, session.UserID)) //nolint:gosec // G706 false positive: %q escapes control characters
}

// HandleSendMessage handles POST /api/conversations/{id}/messages
func (h *Handlers) HandleSendMessage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Authenticate the request (session) and authorize against this
	// deployment's grants. authenticate writes the response on failure.
	session := h.authenticate(w, r)
	if session == nil {
		return
	}

	// Extract conversation ID from path
	conversationID := r.PathValue("id")
	if conversationID == "" {
		http.Error(w, "Missing conversation ID", http.StatusBadRequest)
		return
	}

	// Parse request
	var req SendMessageRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	// A message must carry text or at least one attachment (a file can be sent
	// with no accompanying prose, matching Claude-style attach-and-send).
	if req.Content == "" && len(req.Attachments) == 0 {
		http.Error(w, "Content or attachment is required", http.StatusBadRequest)
		return
	}

	if req.EditOf != "" && !h.editsSupported() {
		writeEditUnsupported(w)
		return
	}

	if !h.offersModel(req.Model) {
		writeInvalidModel(w)
		return
	}

	if !validSendMode(req.Mode) {
		http.Error(w, "Invalid mode", http.StatusBadRequest)
		return
	}

	roomID := r.Header.Get(HeaderRoomID)

	// One turn at a time, paused-on-interaction included; interaction responses forward directly, not through here.
	if h.turns != nil {
		if !h.turns.claim(conversationID) {
			if h.queueable(req, roomID) {
				h.handleQueuedSend(w, r, session, conversationID, req)
				return
			}
			writeTurnInProgress(w)
			return
		}
		owned, err := h.clusterClaim(r.Context(), conversationID)
		if err != nil || !owned {
			// Released first: a held local claim would make the other sidecar's turn look like this one's.
			h.turns.release(conversationID)
		}
		if err != nil {
			http.Error(w, "chat temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		if !owned {
			if h.queueable(req, roomID) {
				h.handleQueuedSend(w, r, session, conversationID, req)
				return
			}
			writeTurnInProgress(w)
			return
		}
		defer h.turns.release(conversationID)
	}

	resp, fail := h.startUserTurn(ctx, conversationID, session, req, roomID, r.Header.Get(HeaderRoomGrant), false)
	if fail != nil {
		if h.turns != nil && !h.turns.hasStartedTurn(conversationID) {
			// This claim started nothing, and it may have turned away a queued send's recheck.
			h.turns.release(conversationID)
			h.startNextQueued(context.WithoutCancel(ctx), conversationID, "")
		}
		fail.write(w)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Error(fmt.Sprintf("[Web] Encode error on send message: %v", err))
	}
	slog.Debug(fmt.Sprintf("[Web] Message sent: id=%q, conversation=%q, user=%q", resp.MessageID, conversationID, session.UserID)) //nolint:gosec // G706 false positive: %q escapes control characters
}

type sendFailure struct {
	write func(http.ResponseWriter)
	// notice is what a queued dispatch broadcasts instead; empty when the failure broadcast its own error.
	notice string
	// persisted: the user row was saved before the failure, so a queued dispatch must not restore the message.
	persisted bool
}

func httpFailure(status int, message string) *sendFailure {
	return &sendFailure{
		write:  func(w http.ResponseWriter) { http.Error(w, message, status) },
		notice: message,
	}
}

func jsonFailure(status int, code, description string) *sendFailure {
	return &sendFailure{
		write: func(w http.ResponseWriter) {
			writeJSON(w, status, map[string]string{"error": code, "error_description": description})
		},
		notice: description,
	}
}

// The caller holds the turn claim. injectUser broadcasts the user row, for a turn the client did not send.
func (h *Handlers) startUserTurn(ctx context.Context, conversationID string, session *Session, req SendMessageRequest, roomID, roomGrant string, injectUser bool) (SendMessageResponse, *sendFailure) {
	bound, exists, err := h.boundRoom(ctx, conversationID)
	if err != nil {
		slog.Error("[Web] chat read room binding failed", "err", err)
		return SendMessageResponse{}, httpFailure(http.StatusServiceUnavailable, "chat temporarily unavailable")
	}
	if exists && bound != roomID {
		return SendMessageResponse{}, &sendFailure{write: writeRoomMismatch, notice: "This conversation belongs to a different room."}
	}

	// Bound the attachment count so a single send can't fan out into thousands
	// of metadata reads + an oversized message/DB row (the proxy body cap alone
	// would still allow that many keys).
	if len(req.Attachments) > maxAttachmentsPerMessage {
		return SendMessageResponse{}, httpFailure(http.StatusRequestEntityTooLarge, "too many attachments")
	}

	// Resolve declared attachments to authoritative metadata from the file store,
	// scoped to the sender: an unknown key OR a key owned by another user is
	// rejected (a stale/forged chip, or an attempt to attach someone else's file).
	var (
		attachments  []chatAttachment
		protoAtts    []*pb.Attachment
		inlineBudget int64 = maxInlineImageBytes
	)
	for _, in := range req.Attachments {
		att, ok := resolveAttachment(ctx, h.fileStore, in.Key, session.UserID)
		if !ok {
			return SendMessageResponse{}, httpFailure(http.StatusBadRequest, "unknown attachment")
		}
		attachments = append(attachments, att)
		file := toProtoAttachment(att)
		protoAtts = append(protoAtts, file)
		if img := inlineImageAttachment(ctx, h.fileStore, att, inlineBudget); img != nil {
			protoAtts = append(protoAtts, img)
			inlineBudget -= img.SizeBytes
		} else if img := adapter.StagedImage(file); img != nil && att.Size > inlineBudget {
			protoAtts = append(protoAtts, img)
		}
	}

	// Create message
	messageID := uuid.NewString()
	now := time.Now()

	msg := &pb.Message{
		Id:        messageID,
		Timestamp: timestamppb.New(now),
		Platform:  "web",
		PlatformContext: &pb.PlatformContext{
			MessageId: messageID,
			ChannelId: conversationID,
			EventKind: pb.PlatformContext_EVENT_KIND_DM,
		},
		User: &pb.User{
			Id:        session.UserID,
			Username:  session.Username,
			Email:     session.Email,
			AvatarUrl: session.AvatarURL,
		},
		Content:        req.Content,
		ConversationId: conversationID,
		Attachments:    protoAtts,
		Model:          req.Model,
	}
	if roomID != "" {
		msg.PlatformContext.PlatformData = map[string]string{"mesh_scope": roomID}
	}

	if h.msgHandler == nil {
		slog.Warn("[Web] No message handler registered")
		return SendMessageResponse{}, httpFailure(http.StatusServiceUnavailable, "Service unavailable")
	}

	// Persist the user turn BEFORE forwarding: HandleAgentResponse runs on another
	// goroutine, so a fast agent could persist its reply before this write lands,
	// inverting turn order or dropping the reply. EnsureForSend also enforces
	// ownership, rejecting a foreign conversation before the agent runs. (See the
	// changelog for the full ordering/ownership rationale.)
	var turn chatstore.UserTurn
	if h.chatStore != nil {
		title := chatstore.TruncateRunes(req.Content, chatTitleMaxRunes)
		owned, err := h.chatStore.EnsureForSend(ctx, conversationID, session.UserID, title)
		if err != nil {
			// Couldn't verify ownership (transient store error) — fail closed with
			// a retryable 503, not an authz denial.
			slog.Error("[Web] chat ensure conversation failed", "err", err)
			return SendMessageResponse{}, httpFailure(http.StatusServiceUnavailable, "chat temporarily unavailable")
		}
		if !owned {
			// Missing or foreign conversation: 404 (not 403) to avoid leaking existence.
			return SendMessageResponse{}, httpFailure(http.StatusNotFound, "conversation not found")
		}
		if !exists && roomID != "" {
			if err := h.bindRoom(ctx, conversationID, session.UserID, roomID); err != nil {
				slog.Error("[Web] chat bind room failed", "err", err)
				return SendMessageResponse{}, httpFailure(http.StatusServiceUnavailable, "chat temporarily unavailable")
			}
		}
		// A failed user-turn write must not run the agent (would persist an
		// assistant-first / user-less turn).
		turn, err = h.chatStore.AppendUserTurn(ctx, conversationID, session.UserID, chatstore.TurnInput{
			Content:         req.Content,
			AttachmentsJSON: marshalAttachments(attachments),
			EditOf:          req.EditOf,
			Anchor:          req.ParentID,
		})
		if err != nil {
			if errors.Is(err, chatstore.ErrInvalidEdit) {
				return SendMessageResponse{}, &sendFailure{write: writeInvalidEdit, notice: "That message can't be edited."}
			}
			if errors.Is(err, chatstore.ErrStaleBranch) {
				return SendMessageResponse{}, jsonFailure(http.StatusConflict, "stale_branch",
					"the conversation changed since it was loaded; reload it and send again")
			}
			// The message cap is terminal, not transient — return 409 with a
			// machine-readable code so the client keys on it (not the bare status).
			if errors.Is(err, chatstore.ErrMessageLimitReached) {
				slog.Warn("[Web] chat conversation at message limit", "conversation", conversationID)
				return SendMessageResponse{}, jsonFailure(http.StatusConflict, "message_limit_reached",
					"conversation message limit reached; start a new chat")
			}
			slog.Error("[Web] chat persist user message failed", "err", err)
			return SendMessageResponse{}, httpFailure(http.StatusServiceUnavailable, "chat temporarily unavailable")
		}
		if turn.History != nil {
			msg.History = protoHistory(turn.History)
		}
		h.resumeQueue(ctx, conversationID)
		if injectUser {
			h.connManager.Broadcast(conversationID, NewInjectedUserEvent(turn.ID, req.Content, attachments, now.UTC().Format(time.RFC3339)))
		}
	}

	if roomID != "" {
		h.rooms.set(conversationID, roomID, roomGrant, time.Now())
	}

	// Before the forward: a synchronous transport routes the reply into the thread store before msgHandler returns.
	if h.threadStore != nil {
		if turn.History != nil {
			replaceThreadHistory(h.threadStore, conversationID, session, turn.History)
		}
		h.threadStore.AddMessage(conversationID, &pb.ThreadMessage{
			MessageId: messageID,
			User: &pb.User{
				Id:       session.UserID,
				Username: session.Username,
			},
			Content:   req.Content,
			Timestamp: timestamppb.New(now),
		})
	}

	// Arm the idle watchdog before forwarding, so the turn is tracked before any
	// agent response can arrive (arming after left a window where an END handled
	// first could resurrect a finished turn). A failed forward disarms it below.
	if h.turns != nil {
		h.turns.startTurn(conversationID)
	}

	if err := h.msgHandler(ctx, msg); err != nil {
		// No agent connected is expected and transient (agent restarting/not up),
		// so return 424, not 500 — a genuine forward error stays a 500.
		noAgent := errors.Is(err, adapter.ErrNoAgentStream)
		unreachable := errors.Is(err, adapter.ErrAgentUnreachable)
		if noAgent {
			slog.Warn("[Web] no agent connected; cannot forward message", "conversation", conversationID, "err", err)
		} else if unreachable {
			slog.Error("[Web] agent runtime unreachable; cannot forward message", "conversation", conversationID, "err", err)
		} else {
			slog.Error(fmt.Sprintf("[Web] Error forwarding message: %v", err))
		}
		// The forward failed, so the agent will never respond for this turn. Disarm
		// the watchdog just armed, and finalize the store — without the finalize the
		// latest row stays the user's and the thread derives assistant_streaming
		// forever. Mirror the AgentResponse_Error path (empty partial: nothing
		// streamed); FinalizeTerminal appends only when the last row is the user's.
		if h.turns != nil {
			h.turns.clear(conversationID)
		}
		if h.chatStore != nil {
			if _, ferr := h.chatStore.FinalizeTerminal(ctx, conversationID, ""); ferr != nil {
				slog.Error("[Web] chat finalize on forward failure failed", "conversation", conversationID, "err", ferr)
			}
		}
		defer h.pauseQueue(ctx, conversationID)
		if noAgent {
			h.sendErrorEvent(conversationID, "AGENT_UNAVAILABLE", "The agent is not available right now. You can try sending again.")
			return SendMessageResponse{}, &sendFailure{write: func(w http.ResponseWriter) {
				http.Error(w, "agent unavailable", http.StatusFailedDependency)
			}, persisted: true}
		}
		// A refused invocation is the deployment's fault; details stay in the log.
		if unreachable {
			h.sendErrorEvent(conversationID, "AGENT_UNREACHABLE", "The agent runtime did not accept the request. Check that the agent is running and serving its runtime contract.")
			return SendMessageResponse{}, &sendFailure{write: func(w http.ResponseWriter) {
				http.Error(w, "agent runtime unreachable", http.StatusFailedDependency)
			}, persisted: true}
		}
		h.sendErrorEvent(conversationID, "INTERNAL_ERROR", "Failed to process message")
		return SendMessageResponse{}, &sendFailure{write: func(w http.ResponseWriter) {
			http.Error(w, "Failed to process message", http.StatusInternalServerError)
		}, persisted: true}
	}

	return SendMessageResponse{
		MessageID: messageID,
		Timestamp: now.UTC().Format(time.RFC3339),
	}, nil
}

// HandleCancel handles POST /api/conversations/{id}/cancel — the chat
// "stop generating" action.
//
// The agent's model call runs in the agent process, so the sidecar cannot halt
// generation directly. Instead it (1) marks the turn stopped so the agent's
// remaining chunks are dropped until the next turn's START (see
// HandleAgentResponse), (2) persists the partial the client saw and flips the
// conversation out of the streaming state in the deployment-local chat store,
// (3) sends a terminal finish event and closes the conversation's SSE
// connections so the client turn ends promptly, and (4) forwards a StreamControl
// STOP to the agent as a best-effort signal for agents/SDKs that honor it.
// Agents that don't honor it keep running, but their output is discarded.
func (h *Handlers) HandleCancel(w http.ResponseWriter, r *http.Request) {
	// Authenticate the request (session) and authorize against this
	// deployment's grants. authenticate writes the response on failure.
	session := h.authenticate(w, r)
	if session == nil {
		return
	}

	// Extract conversation ID from path
	conversationID := r.PathValue("id")
	if conversationID == "" {
		http.Error(w, "Missing conversation ID", http.StatusBadRequest)
		return
	}

	// Enforce conversation ownership BEFORE any side effect, matching the
	// 404-on-foreign pattern used by send/rename/delete. FinalizeStopped is
	// already user-scoped, but the in-memory stop-gate and the SSE teardown below
	// act on the raw id — without this guard a deployment user who learned another
	// user's conversation UUID could drop their in-flight output and close their
	// stream. Without a chat store there is no ownership to check (dev
	// convenience); deployment-level authz above still applies.
	if h.chatStore != nil {
		conv, err := h.chatStore.Get(r.Context(), conversationID)
		if err != nil {
			slog.Error("[Web] chat cancel owner lookup failed", "conversation", conversationID, "err", err)
			http.Error(w, "chat temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		if conv == nil || conv.UserID != session.UserID {
			http.Error(w, "conversation not found", http.StatusNotFound)
			return
		}
	}

	user := &pb.User{Id: session.UserID, Username: session.Username}
	if owner := h.remoteOwner(r.Context(), conversationID); owner != "" {
		h.forwardStop(r.Context(), conversationID, owner, user)
	} else {
		h.stopTurn(r.Context(), conversationID, user)
	}

	slog.Debug(fmt.Sprintf("[Web] Conversation stopped: id=%q, user=%q", conversationID, session.UserID)) //nolint:gosec // G706 false positive: %q escapes control characters

	w.WriteHeader(http.StatusNoContent)
}

// stopTurn stops the conversation's turn in this sidecar, which must own it or have no live owner.
func (h *Handlers) stopTurn(ctx context.Context, conversationID string, user *pb.User) {
	h.haltTurn(ctx, conversationID, user)
	// End any live SSE turn: emit finish, then close the conversation's SSE
	// connections so the client turn ends promptly instead of lingering.
	h.connManager.Broadcast(conversationID, NewFinishEvent(""))
	h.pauseQueue(ctx, conversationID)
	h.connManager.CloseConversation(conversationID)
}

// haltTurn leaves the SSE stream open, for a turn that replaces the stopped one.
func (h *Handlers) haltTurn(ctx context.Context, conversationID string, user *pb.User) {
	// Mark the turn stopped and capture the partial the client has seen so far.
	partial := ""
	if h.turns != nil {
		partial = h.turns.stop(conversationID)
	}

	// Make the turn terminal in the deployment-local chat store so the chat page
	// stops showing it as streaming. Never shrinks an already-finished reply;
	// when the partial was progressively persisted this is a no-op.
	if h.chatStore != nil {
		if _, err := h.chatStore.FinalizeStopped(ctx, conversationID, user.GetId(), partial); err != nil {
			slog.Error("[Web] chat finalize stopped failed", "conversation", conversationID, "err", err)
		}
	}

	// Best-effort: signal the agent to stop generating. Honored by SDKs/agents
	// that consume StreamControl; ignored otherwise (their output is dropped).
	if h.feedbackHandler != nil {
		fb := &pb.PlatformFeedback{
			ConversationId: conversationID,
			Timestamp:      timestamppb.Now(),
			Feedback: &pb.PlatformFeedback_StreamControl{
				StreamControl: &pb.StreamControl{
					Action: pb.StreamControl_STOP,
					Reason: "user stopped generation",
				},
			},
			User: user,
		}
		if err := h.feedbackHandler(ctx, fb); err != nil {
			slog.Debug("[Web] stop signal not delivered to agent", "conversation", conversationID, "err", err)
		}
	}

}

// streamTurnTerminal reports whether the latest turn has finished — the assistant
// reply is persisted and this sidecar isn't streaming it. Mirrors the
// assistant_streaming derivation in HandleGetChatConversation. Returns false when
// the state is unknown or the turn may be live, so a finish is only replayed for a
// genuinely ended turn.
func (h *Handlers) streamTurnTerminal(ctx context.Context, conversationID string) bool {
	if h.chatStore == nil {
		return false
	}
	// An actively streaming turn delivers its finish over the live broadcast;
	// replaying one here would end the turn early.
	if h.streaming(ctx, conversationID) {
		return false
	}
	//nolint:dogsled // PageMessages returns (msgs, hasMore, oldestSeq, lastRole, err); only the last role and error matter here.
	_, _, _, lastRole, err := h.chatStore.PageMessages(ctx, conversationID, 1, 0)
	if err != nil {
		slog.Error("[Web] chat stream terminal-state check failed", "conversation", conversationID, "err", err)
		return false
	}
	// Latest message is the assistant's => the reply landed and the turn is over.
	// "user" (awaiting the first chunk) or "" (empty thread) => still in flight.
	return lastRole == "assistant"
}

// writeFinish emits a synthetic terminal finish so a client leaves its loading
// state (the reply is persisted and reconciled from history). It is tagged with
// seq — the conversation's latest buffered id — so a reconnecting EventSource
// advances its Last-Event-ID past it instead of replaying the same stale cursor
// and re-entering this release path.
func writeFinish(w http.ResponseWriter, flusher http.Flusher, seq uint64) {
	ev := NewFinishEvent("")
	if seq > 0 {
		ev.ID = strconv.FormatUint(seq, 10)
	}
	_, _ = fmt.Fprint(w, ev.Format()) //nolint:gosec // SSE event data is constructed internally, not from user input
	flusher.Flush()
}

// settleFreshSubscribe handles a no-cursor subscribe, where the store snapshot is
// ambiguous mid-race. It observes the wire for freshSubscribeSettle: a live chunk
// means the turn is live (return false), a finish ends it, and only silence falls
// back to the store-derived terminal replay. Returns true when a finish was sent.
func (h *Handlers) settleFreshSubscribe(
	ctx context.Context,
	w http.ResponseWriter,
	flusher http.Flusher,
	conn *SSEConnection,
	conversationID string,
) bool {
	timer := time.NewTimer(h.freshSubscribeSettle)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return true
		case <-conn.Done:
			// Drain enqueued events before returning: a cancel broadcasts finish then
			// closes Done, and select is random, so Done can win over the finish. Mirror
			// the event loop's drain so the terminal isn't dropped.
			for {
				select {
				case event := <-conn.EventChan:
					_, _ = fmt.Fprint(w, event.Format()) //nolint:gosec // buffered SSE events are internally constructed
					flusher.Flush()
				default:
					return true
				}
			}
		case event := <-conn.EventChan:
			_, _ = fmt.Fprint(w, event.Format()) //nolint:gosec // buffered SSE events are internally constructed
			flusher.Flush()
			switch event.Event {
			case EventFinish, EventError:
				return true
			case EventHeartbeat:
				continue // says nothing about the turn; keep settling
			default:
				return false // a content chunk: the turn is live
			}
		case <-timer.C:
			if h.streamTurnTerminal(ctx, conversationID) {
				writeFinish(w, flusher, h.connManager.LatestSeq(conversationID))
				return true
			}
			return false
		}
	}
}

// parseLastEventID reads the SSE resume cursor the browser replays on reconnect.
// Returns (0, false) when absent or unparseable — treated as a fresh subscribe.
func parseLastEventID(r *http.Request) (uint64, bool) {
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		return 0, false
	}
	seq, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return seq, true
}

// HandleStream handles GET /api/conversations/{id}/stream (SSE)
func (h *Handlers) HandleStream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Authenticate the request (session) and authorize against this
	// deployment's grants. authenticate writes the response on failure.
	session := h.authenticate(w, r)
	if session == nil {
		return
	}

	// Extract conversation ID from path
	conversationID := r.PathValue("id")
	if conversationID == "" {
		http.Error(w, "Missing conversation ID", http.StatusBadRequest)
		return
	}

	// Enforce conversation ownership before subscribing, matching the
	// send/cancel/get boundary. The SSE stream is a live read of the
	// conversation's agent output, so a caller who learned another user's
	// conversation UUID must not be able to subscribe and watch their turn. Done
	// before any SSE header/flush so a foreign request gets a clean 404 rather
	// than a hijacked stream. Without a chat store there is no ownership to check
	// (dev convenience); deployment-level authz above still applies.
	if h.chatStore != nil {
		conv, err := h.chatStore.Get(r.Context(), conversationID)
		if err != nil {
			slog.Error("[Web] chat stream owner lookup failed", "conversation", conversationID, "err", err)
			http.Error(w, "chat temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		if conv == nil || conv.UserID != session.UserID {
			http.Error(w, "conversation not found", http.StatusNotFound)
			return
		}
	}

	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // Disable nginx buffering

	// Flush headers
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}
	flusher.Flush()

	// Create connection
	connID := uuid.NewString()
	conn := &SSEConnection{
		ID:             connID,
		ConversationID: conversationID,
		EventChan:      make(chan SSEEvent, 100),
		Done:           make(chan struct{}),
		CreatedAt:      time.Now(),
		LastEventAt:    time.Now(),
	}

	if owner := h.remoteOwner(ctx, conversationID); owner != "" {
		h.watchRemote(ctx, conversationID, owner)
	}

	// With a Last-Event-ID, register + snapshot missed events atomically (see
	// AddWithResume); otherwise register a fresh subscribe.
	lastEventID, resuming := parseLastEventID(r)
	var missed []SSEEvent
	var caughtUp, crossedBoundary bool
	if resuming {
		missed, caughtUp, crossedBoundary = h.connManager.AddWithResume(conn, lastEventID)
	} else {
		h.connManager.Add(conn)
	}
	defer h.connManager.Remove(conversationID, connID)
	// A turn whose start was announced before this connection registered has an owner row by now.
	if h.cluster != nil && !h.clusterState.isWatching(conversationID) {
		if owner := h.remoteOwner(ctx, conversationID); owner != "" {
			go h.watchRemote(ctx, conversationID, owner)
		}
	}

	// Send connected event
	connectedEvent := NewConnectedEvent(conversationID, connID)
	_, _ = fmt.Fprint(w, connectedEvent.Format()) //nolint:gosec // SSE event data is constructed internally, not from user input
	flusher.Flush()

	slog.Debug(fmt.Sprintf("[Web] SSE stream started: connection=%q, conversation=%q, user=%q, resume=%v", connID, conversationID, session.UserID, resuming)) //nolint:gosec // G706 false positive: %q escapes control characters

	if resuming {
		if crossedBoundary {
			// Cursor predates the current turn — the client missed a turn boundary
			// while away. Release it with a finish so it reconciles from history and
			// re-subscribes for any live turn.
			writeFinish(w, flusher, h.connManager.LatestSeq(conversationID))
			return
		}
		// Replay missed events in order; their ids advance the client's cursor. A
		// live turn's remaining events then arrive via the loop below.
		replayedTerminal := false
		for _, ev := range missed {
			_, _ = fmt.Fprint(w, ev.Format()) //nolint:gosec // buffered SSE events are internally constructed
			if ev.Event == EventFinish || ev.Event == EventError {
				replayedTerminal = true
			}
		}
		flusher.Flush()
		if len(missed) > 0 {
			slog.Debug(fmt.Sprintf("[Web] SSE resumed: connection=%q, conversation=%q, replayed=%d", connID, conversationID, len(missed))) //nolint:gosec // G706 false positive
		}
		// Cursor predated the buffer and the replay carried no terminal, but the
		// store shows the turn ended — release the client. Skipped when caught up so
		// a terminal-cursor reconnect isn't sent a duplicate finish.
		if !replayedTerminal && !caughtUp && h.streamTurnTerminal(ctx, conversationID) {
			writeFinish(w, flusher, h.connManager.LatestSeq(conversationID))
			return
		}
	} else if h.settleFreshSubscribe(ctx, w, flusher, conn, conversationID) {
		return
	}

	// Event loop
	for {
		select {
		case <-ctx.Done():
			slog.Debug(fmt.Sprintf("[Web] SSE stream context cancelled: connection=%s", connID))
			return
		case <-conn.Done:
			// The connection was closed (e.g. HandleCancel broadcasts a terminal
			// finish and then closes in the same call). Because select picks a
			// ready case at random, Done can win over an already-enqueued finish;
			// drain and flush any buffered events before returning so that finish
			// isn't dropped.
			for {
				select {
				case event := <-conn.EventChan:
					_, _ = fmt.Fprint(w, event.Format())
					flusher.Flush()
				default:
					slog.Debug(fmt.Sprintf("[Web] SSE stream closed: connection=%s", connID))
					return
				}
			}
		case event := <-conn.EventChan:
			_, _ = fmt.Fprint(w, event.Format())
			flusher.Flush()
		}
	}
}

// HandleHistory handles GET /api/conversations/{id}/history
func (h *Handlers) HandleHistory(w http.ResponseWriter, r *http.Request) {
	// Authenticate the request (session) and authorize against this
	// deployment's grants. authenticate writes the response on failure.
	session := h.authenticate(w, r)
	if session == nil {
		return
	}

	// Extract conversation ID from path
	conversationID := r.PathValue("id")
	if conversationID == "" {
		http.Error(w, "Missing conversation ID", http.StatusBadRequest)
		return
	}

	// Get history from thread store
	var history *pb.ThreadHistoryResponse
	if h.threadStore != nil {
		history = h.threadStore.GetHistory(conversationID, 50, false)
	} else {
		history = &pb.ThreadHistoryResponse{
			ConversationId: conversationID,
			Messages:       []*pb.ThreadMessage{},
			IsComplete:     true,
			FetchedAt:      timestamppb.Now(),
		}
	}

	// Convert to JSON-friendly format
	messages := make([]map[string]interface{}, 0, len(history.Messages))
	for _, msg := range history.Messages {
		m := map[string]interface{}{
			"message_id": msg.MessageId,
			"content":    msg.Content,
			"timestamp":  msg.Timestamp.AsTime().Format(time.RFC3339),
			"was_edited": msg.WasEdited,
		}
		if msg.User != nil {
			m["user"] = map[string]interface{}{
				"id":       msg.User.Id,
				"username": msg.User.Username,
			}
		}
		messages = append(messages, m)
	}

	resp := map[string]interface{}{
		"conversation_id": history.ConversationId,
		"messages":        messages,
		"is_complete":     history.IsComplete,
		"fetched_at":      history.FetchedAt.AsTime().Format(time.RFC3339),
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Error(fmt.Sprintf("[Web] Encode error on get history: %v", err))
	}
}

// HandleHealth handles GET /health
func (h *Handlers) HandleHealth(w http.ResponseWriter, r *http.Request) {
	resp := map[string]interface{}{
		"status":      "healthy",
		"connections": h.connManager.GetTotalConnections(),
		"timestamp":   time.Now().UTC().Format(time.RFC3339),
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Error(fmt.Sprintf("[Web] Encode error on health: %v", err))
	}
}

// HandleAgentConfig handles GET /api/agent/config
// HandleReady reports whether the deployment will accept a send. An agent
// registers its stream some seconds after its container reports ready, and a
// send in that window fails with 424, so a client polls this to know when to
// enable its composer.
//
// Reports true when this sidecar has no way to observe the stream, so an
// unwired build can never be the reason a client keeps chat disabled.
func (h *Handlers) HandleReady(w http.ResponseWriter, r *http.Request) {
	if h.authenticate(w, r) == nil {
		return
	}

	connected := h.agentReadiness == nil || h.agentReadiness()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]bool{"agent_connected": connected}); err != nil {
		slog.Error("[Web] Error encoding readiness response", "err", err)
	}
}

func (h *Handlers) HandleAgentConfig(w http.ResponseWriter, r *http.Request) {
	// Authenticate the request (session) and authorize against this
	// deployment's grants. The agent config exposes the system prompt and
	// tool list — leaking it to a denied principal is a real disclosure.
	if h.authenticate(w, r) == nil {
		return
	}

	if h.agentConfigStore == nil {
		http.Error(w, "Agent config not available", http.StatusNotFound)
		return
	}

	config := h.agentConfigStore.Get()
	if config == nil {
		http.Error(w, "Agent config not yet received", http.StatusNotFound)
		return
	}

	// Build JSON response matching the web client's AgentConfig type
	type toolGraphNode struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Type string `json:"type"`
	}
	type toolGraphEdge struct {
		ID     string `json:"id"`
		Source string `json:"source"`
		Target string `json:"target"`
	}
	type toolGraph struct {
		Nodes []toolGraphNode `json:"nodes"`
		Edges []toolGraphEdge `json:"edges"`
	}
	type toolConfig struct {
		Name        string     `json:"name"`
		Title       string     `json:"title"`
		Description string     `json:"description"`
		Type        string     `json:"type"`
		Graph       *toolGraph `json:"graph,omitempty"`
	}
	type capabilitiesResp struct {
		// Files reports whether uploads are usable: the sidecar has a file store
		// wired AND the agent declared it consumes attachments. The client hides
		// the composer's upload affordance when false, so an agent that never wires
		// up the files API doesn't advertise an upload that would be ignored.
		Files  bool     `json:"files"`
		Edit   bool     `json:"edit"`
		Models []string `json:"models,omitempty"`
		// Queue: a send during a turn may set a mode instead of getting 409.
		Queue bool `json:"queue"`
		// SteerInTurn: a steer joins the running turn instead of waiting for it to end.
		SteerInTurn bool `json:"steer_in_turn"`
	}
	type agentConfigResp struct {
		SystemPrompt string           `json:"systemPrompt"`
		Tools        []toolConfig     `json:"tools"`
		Capabilities capabilitiesResp `json:"capabilities"`
	}

	tools := make([]toolConfig, 0, len(config.Tools))
	for _, t := range config.Tools {
		tc := toolConfig{
			Name:        t.Name,
			Title:       t.Title,
			Description: t.Description,
			Type:        t.Type,
		}
		if t.Graph != nil {
			g := &toolGraph{
				Nodes: make([]toolGraphNode, 0, len(t.Graph.Nodes)),
				Edges: make([]toolGraphEdge, 0, len(t.Graph.Edges)),
			}
			for _, n := range t.Graph.Nodes {
				g.Nodes = append(g.Nodes, toolGraphNode{ID: n.Id, Name: n.Name, Type: n.Type})
			}
			for _, e := range t.Graph.Edges {
				g.Edges = append(g.Edges, toolGraphEdge{ID: e.Id, Source: e.Source, Target: e.Target})
			}
			tc.Graph = g
		}
		tools = append(tools, tc)
	}

	resp := agentConfigResp{
		SystemPrompt: config.SystemPrompt,
		Tools:        tools,
		Capabilities: capabilitiesResp{
			Files:       h.fileStore != nil && config.GetSupportsFiles(),
			Edit:        h.editsSupported(),
			Models:      config.GetModels(),
			Queue:       h.queueSupported(),
			SteerInTurn: h.queueSupported() && config.GetSupportsSteering(),
		},
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Error(fmt.Sprintf("[Web] Encode error on agent config: %v", err))
	}
}

// sendErrorEvent broadcasts an error event to all connections for a conversation
func (h *Handlers) sendErrorEvent(conversationID, code, message string) {
	event := NewErrorEventFromMessage(code, message, false)
	h.connManager.Broadcast(conversationID, event)
}
