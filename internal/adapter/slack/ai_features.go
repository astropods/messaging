package slack

import (
	"context"
	"fmt"
	"strings"

	"github.com/astropods/messaging/internal/logctx"
	"github.com/astropods/messaging/internal/metrics"
	pb "github.com/astropods/messaging/pkg/gen/astro/messaging/v1"
	"github.com/slack-go/slack"
)

// HandleAgentResponse processes agent responses and routes them to the appropriate handler
func (a *SlackAdapter) HandleAgentResponse(ctx context.Context, response *pb.AgentResponse) error {
	if response == nil {
		return fmt.Errorf("nil response")
	}
	if response.TraceContext != nil {
		ctx = logctx.WithTraceparent(ctx, response.TraceContext.Traceparent)
	}
	if a.dropStopped(response) {
		return nil
	}

	switch payload := response.Payload.(type) {
	case *pb.AgentResponse_Status:
		return a.setSlackStatus(ctx, response.ConversationId, payload.Status)
	case *pb.AgentResponse_Content:
		return a.handleContentChunk(ctx, response.ConversationId, payload.Content, response.TraceContext)
	case *pb.AgentResponse_Prompts:
		return a.setSlackPrompts(ctx, response.ConversationId, payload.Prompts)
	case *pb.AgentResponse_ThreadMetadata:
		return a.handleThreadMetadata(ctx, payload.ThreadMetadata)
	case *pb.AgentResponse_Error:
		a.clearResponseBuffers(response.ConversationId)
		return a.handleError(ctx, response.ConversationId, payload.Error)
	default:
		logctx.FromContext(ctx).Warn(fmt.Sprintf("[Slack] Unknown response payload type: %T", payload))
		return nil
	}
}

// setSlackStatus updates the thread status using Slack AI APIs
func (a *SlackAdapter) setSlackStatus(ctx context.Context, conversationID string, status *pb.StatusUpdate) error {
	if status == nil {
		return fmt.Errorf("nil status update")
	}

	// Parse conversationID to get channel and thread
	channelID, threadTS, err := a.parseConversationID(conversationID)
	if err != nil {
		return fmt.Errorf("failed to parse conversation ID: %w", err)
	}
	// assistant.threads.setStatus rejects the empty thread_ts of a top-level DM (invalid_thread_ts).
	if threadTS == "" {
		logctx.FromContext(ctx).Debug("[Slack] Skipping status update without a thread", "conversation_id", conversationID)
		return nil
	}

	// Map proto status to Slack status message
	statusMessage := a.mapStatusToMessage(status)
	emoji := status.Emoji
	if emoji == "" {
		emoji = a.getDefaultEmojiForStatus(status.Status)
	}

	// Apply rate limiting
	if err := a.rateLimiter.Wait(ctx); err != nil {
		return fmt.Errorf("rate limit wait failed: %w", err)
	}
	if a.statusesStopped(conversationID) {
		return nil
	}

	// Call Slack AI API to set thread status
	if err := a.aiClient.SetThreadStatus(ctx, channelID, threadTS, statusMessage, emoji); err != nil {
		return fmt.Errorf("failed to set Slack status: %w", err)
	}

	logctx.FromContext(ctx).Debug(fmt.Sprintf("[Slack] Set status for %s: %s %s", conversationID, emoji, statusMessage))
	return nil
}

// clearSlackStatus clears the thread's status indicator; Slack clears it by itself only when the bot replies.
func (a *SlackAdapter) clearSlackStatus(ctx context.Context, conversationID string) {
	channelID, threadTS, err := a.parseConversationID(conversationID)
	if err != nil || threadTS == "" {
		return
	}
	if err := a.rateLimiter.Wait(ctx); err != nil {
		return
	}
	if err := a.aiClient.SetThreadStatus(ctx, channelID, threadTS, "", ""); err != nil {
		logctx.FromContext(ctx).Warn("[Slack] Clear status failed", "conversation_id", conversationID, "err", err)
	}
}

// setSlackPrompts sets suggested prompts using Slack AI APIs
func (a *SlackAdapter) setSlackPrompts(ctx context.Context, conversationID string, prompts *pb.SuggestedPrompts) error {
	if prompts == nil || len(prompts.Prompts) == 0 {
		return fmt.Errorf("nil or empty prompts")
	}

	// Parse conversationID to get channel and thread
	channelID, threadTS, err := a.parseConversationID(conversationID)
	if err != nil {
		return fmt.Errorf("failed to parse conversation ID: %w", err)
	}

	// Map proto prompts to Slack prompts format
	slackPrompts := make([]SuggestedPrompt, 0, len(prompts.Prompts))
	for _, prompt := range prompts.Prompts {
		slackPrompts = append(slackPrompts, SuggestedPrompt{
			Title:   prompt.Title,
			Message: prompt.Message,
		})
	}

	// Apply rate limiting
	if err := a.rateLimiter.Wait(ctx); err != nil {
		return fmt.Errorf("rate limit wait failed: %w", err)
	}

	// Call Slack AI API to set suggested prompts
	if err := a.aiClient.SetSuggestedPrompts(ctx, channelID, threadTS, slackPrompts); err != nil {
		return fmt.Errorf("failed to set Slack prompts: %w", err)
	}

	logctx.FromContext(ctx).Debug(fmt.Sprintf("[Slack] Set %d suggested prompts for %s", len(prompts.Prompts), conversationID))
	return nil
}

// handleContentChunk buffers DELTA chunks and sends a single message to Slack on END.
func (a *SlackAdapter) handleContentChunk(ctx context.Context, conversationID string, content *pb.ContentChunk, responseTrace *pb.TraceContext) error {
	if content == nil {
		return fmt.Errorf("nil content chunk")
	}
	if conversationID == "" {
		return fmt.Errorf("empty conversation ID")
	}

	switch content.Type {
	case pb.ContentChunk_START:
		// Reset buffer for this conversation
		a.bufferMu.Lock()
		if a.contentBuffers == nil {
			a.contentBuffers = make(map[string]string)
		}
		if a.traceBuffers == nil {
			a.traceBuffers = make(map[string]*pb.TraceContext)
		}
		a.contentBuffers[conversationID] = ""
		if traceContext := firstTraceContext(responseTrace); traceContext != nil {
			a.traceBuffers[conversationID] = traceContext
		} else {
			delete(a.traceBuffers, conversationID)
		}
		a.bufferMu.Unlock()
		return nil

	case pb.ContentChunk_DELTA:
		// Accumulate content
		a.bufferMu.Lock()
		if traceContext := firstTraceContext(responseTrace); traceContext != nil {
			if a.traceBuffers == nil {
				a.traceBuffers = make(map[string]*pb.TraceContext)
			}
			a.traceBuffers[conversationID] = traceContext
		}
		a.contentBuffers[conversationID] += content.Content
		a.bufferMu.Unlock()
		return nil

	case pb.ContentChunk_END:
		// Snapshot and clear the buffers while locked, then release the lock
		// before parsing, rate limiting, or making Slack API calls.
		a.bufferMu.Lock()
		fullContent := a.contentBuffers[conversationID]
		traceContext := firstTraceContext(responseTrace, a.traceBuffers[conversationID])
		delete(a.contentBuffers, conversationID)
		delete(a.traceBuffers, conversationID)
		a.bufferMu.Unlock()

		if traceContext != nil {
			ctx = logctx.WithTraceparent(ctx, traceContext.Traceparent)
		}

		channelID, threadTS, err := a.parseConversationID(conversationID)
		if err != nil {
			return fmt.Errorf("failed to parse conversation ID: %w", err)
		}
		defer a.endSession(ctx, channelID, threadTS)

		if fullContent == "" && len(content.Attachments) == 0 {
			logctx.FromContext(ctx).Debug(fmt.Sprintf("[Slack] Skipping empty message for %s", conversationID))
			a.clearSlackStatus(ctx, conversationID)
			return nil
		}

		if !a.canPostToThread(ctx, channelID, threadTS) {
			return nil
		}

		if fullContent != "" {
			if err := a.rateLimiter.Wait(ctx); err != nil {
				return fmt.Errorf("rate limit wait failed: %w", err)
			}
		}
		// A stop can arrive while the reply waits on the thread lookup or the rate limiter.
		if a.turnStopped(conversationID) {
			return nil
		}

		if fullContent != "" {
			_, err = a.aiClient.PostMessageWithFeedback(ctx, channelID, fullContent, threadTS, traceContext)
			if err != nil {
				return fmt.Errorf("failed to send message: %w", err)
			}

			logctx.FromContext(ctx).Debug(fmt.Sprintf("[Slack] Sent content to %s (%d chars)", conversationID, len(fullContent)))
		}

		// Post any card and file attachments that came with the END chunk.
		var notSent []fileSkip
		for _, att := range content.Attachments {
			if card := att.GetCard(); card != nil {
				if cardErr := a.handleCardAttachment(ctx, channelID, threadTS, card); cardErr != nil {
					logctx.FromContext(ctx).Error(fmt.Sprintf("[Slack] Error posting card attachment to %s: %v", conversationID, cardErr))
				}
			}
			if file := att.GetFile(); file != nil {
				if reason, fileErr := a.postResponseFile(ctx, channelID, threadTS, threadOwner(conversationID), file); fileErr != nil {
					logctx.FromContext(ctx).Error(fmt.Sprintf("[Slack] Error posting file attachment to %s: %v", conversationID, fileErr))
					notSent = append(notSent, fileSkip{file.GetFilename(), reason})
				}
			}
		}
		if len(notSent) > 0 {
			a.postFilesNotSent(ctx, channelID, threadTS, notSent)
		}

		return nil

	case pb.ContentChunk_REPLACE:
		// REPLACE sends content directly (used for editing messages)
		channelID, threadTS, err := a.parseConversationID(conversationID)
		if err != nil {
			return fmt.Errorf("failed to parse conversation ID: %w", err)
		}

		if err := a.rateLimiter.Wait(ctx); err != nil {
			return fmt.Errorf("rate limit wait failed: %w", err)
		}

		if !a.canPostToThread(ctx, channelID, threadTS) {
			return nil
		}

		text := content.Content
		if a.config.DevMode {
			text = text + "\n\n:test_tube: _Sent from dev environment_"
		}

		_, _, err = a.client.PostMessageContext(ctx, channelID, slack.MsgOptionText(text, false), slack.MsgOptionTS(threadTS))
		if err != nil {
			return fmt.Errorf("failed to send message: %w", err)
		}

		logctx.FromContext(ctx).Debug(fmt.Sprintf("[Slack] Sent replace content to %s (%d chars)", conversationID, len(content.Content)))
		return nil

	default:
		logctx.FromContext(ctx).Warn(fmt.Sprintf("[Slack] Unknown content chunk type: %v", content.Type))
		return nil
	}
}

func firstTraceContext(candidates ...*pb.TraceContext) *pb.TraceContext {
	for _, c := range candidates {
		if c == nil {
			continue
		}
		if c.Traceparent != "" {
			return c
		}
	}
	return nil
}

// clearResponseBuffers atomically evicts all buffered state for a conversation.
// Agent errors are terminal even when no END chunk follows.
func (a *SlackAdapter) clearResponseBuffers(conversationID string) {
	a.bufferMu.Lock()
	defer a.bufferMu.Unlock()
	delete(a.contentBuffers, conversationID)
	delete(a.traceBuffers, conversationID)
}

// handleThreadMetadata handles thread metadata updates
func (a *SlackAdapter) handleThreadMetadata(ctx context.Context, metadata *pb.ThreadMetadata) error {
	if metadata == nil {
		return fmt.Errorf("nil thread metadata")
	}

	// Store thread metadata in local store if needed
	logctx.FromContext(ctx).Debug(fmt.Sprintf("[Slack] Thread metadata update: %s (title: %s)", metadata.ThreadId, metadata.Title))

	// For Slack, thread metadata is mostly informational
	// We could update channel topic or similar, but for now we just log it
	return nil
}

// handleError handles error responses from the agent
func (a *SlackAdapter) handleError(ctx context.Context, conversationID string, errorResponse *pb.ErrorResponse) error {
	if errorResponse == nil {
		return fmt.Errorf("nil error response")
	}

	// Parse conversationID to get channel and thread
	channelID, threadTS, err := a.parseConversationID(conversationID)
	if err != nil {
		return fmt.Errorf("failed to parse conversation ID: %w", err)
	}
	defer a.endSession(ctx, channelID, threadTS)

	if !a.canPostToThread(ctx, channelID, threadTS) {
		return nil
	}

	// Apply rate limiting
	if err := a.rateLimiter.Wait(ctx); err != nil {
		return fmt.Errorf("rate limit wait failed: %w", err)
	}

	// Send error message to user
	errorMessage := fmt.Sprintf(":warning: Error: %s", errorResponse.Message)
	if errorResponse.Code != pb.ErrorResponse_ERROR_CODE_UNSPECIFIED {
		errorMessage += fmt.Sprintf(" (code: %s)", errorResponse.Code.String())
	}
	if a.config.DevMode {
		errorMessage += "\n\n:test_tube: _Sent from dev environment_"
	}

	_, _, err = a.client.PostMessageContext(ctx, channelID, slack.MsgOptionText(errorMessage, false), slack.MsgOptionTS(threadTS))
	if err != nil {
		return fmt.Errorf("failed to send error message: %w", err)
	}

	logctx.FromContext(ctx).Debug(fmt.Sprintf("[Slack] Sent error message to %s: %s", conversationID, errorResponse.Message))
	return nil
}

// handleCardAttachment posts a rich card (Slack Block Kit JSON) as a follow-up
// message in the same thread. The card is sent as a separate message so it
// appears below the main text content.
//
// platform_card_json must be a JSON array of Slack block objects, e.g.:
//
//	[{"type":"header","text":{"type":"plain_text","text":"..."}}, ...]
func (a *SlackAdapter) handleCardAttachment(ctx context.Context, channelID, threadTS string, card *pb.CardAttachment) error {
	if card.GetPlatformCardJson() == "" {
		return fmt.Errorf("empty platform_card_json")
	}

	if err := a.rateLimiter.Wait(ctx); err != nil {
		return fmt.Errorf("rate limit wait failed: %w", err)
	}

	if err := a.aiClient.PostBlocks(ctx, channelID, threadTS, card.GetPlatformCardJson()); err != nil {
		return fmt.Errorf("failed to post card: %w", err)
	}

	logctx.FromContext(ctx).Debug(fmt.Sprintf("[Slack] Posted card attachment to %s/%s", channelID, threadTS))
	return nil
}

// Helper functions

// parseConversationID parses a conversation ID into channel ID and thread timestamp.
// Accepted formats:
//   - "C0A8Y3S92BG"                      → channel only (no thread)
//   - "C0A8Y3S92BG-1234567890.000001"    → channel + thread timestamp
func (a *SlackAdapter) parseConversationID(conversationID string) (channelID string, threadTS string, err error) {
	if conversationID == "" {
		return "", "", fmt.Errorf("empty conversation ID")
	}
	// Thread timestamps contain a dot (e.g. "1234567890.000001").
	// Split on the first "-" that is followed by a digit sequence with a dot
	// to distinguish from channel IDs that may contain hyphens (unlikely but safe).
	if idx := strings.LastIndex(conversationID, "-"); idx != -1 {
		candidate := conversationID[idx+1:]
		if strings.Contains(candidate, ".") {
			return conversationID[:idx], candidate, nil
		}
	}
	// No thread timestamp — bare channel ID
	return conversationID, "", nil
}

// canPostToThread reports whether a reply destined for threadTS can safely be
// posted into that thread. Slack does not reject a chat.postMessage whose
// thread_ts points to a deleted parent — it silently promotes the reply to a
// top-level channel message (ok: true, fresh ts). That is the behavior we want
// to avoid: an agent reply leaking into the channel after the user deleted the
// message it was answering.
//
// A bare channel target (threadTS == "") is always allowed — there is no thread
// to orphan (DMs and observed/top-level posts). Otherwise lookupMessage decides
// whether the parent still exists.
//
// Policy on a missing parent lives here, in one place: we return false and the
// caller skips the post. Change this branch (e.g. to notify the user out-of-band
// or post top-level deliberately) to alter that behavior everywhere at once.
func (a *SlackAdapter) canPostToThread(ctx context.Context, channelID, threadTS string) bool {
	if threadTS == "" {
		return true
	}

	res := a.lookupMessage(ctx, channelID, threadTS)
	if !res.certain {
		logctx.FromContext(ctx).Warn(fmt.Sprintf("[Slack] Could not verify thread parent %s/%s, posting anyway: %v", channelID, threadTS, res.err))
		return true
	}
	if !res.found {
		logctx.FromContext(ctx).Warn(fmt.Sprintf("[Slack] Thread parent %s/%s no longer exists; skipping reply to avoid posting in channel", channelID, threadTS))
		metrics.MessagesDropped.WithLabelValues("slack", "thread_parent_gone").Inc()
		return false
	}
	return true
}

// messageLookup is the outcome of probing one Slack message by timestamp.
// certain separates "Slack answered" from "we could not tell", so callers can
// fail open on an API blip instead of treating it as a deleted message.
type messageLookup struct {
	msg     slack.Message
	found   bool
	certain bool
	err     error
}

// lookupMessage resolves a single message by its ts, whether or not it has any
// replies.
//
// conversations.replies is tried first: it is the only call that reaches a
// message posted *inside* a thread, which is the common case for reply targets.
// A message with no replies is not reliably a "thread" as far as that endpoint
// is concerned, so an ok-but-empty answer is not evidence the message is gone —
// conversations.history, scoped to the exact ts, answers that case. Only when
// both agree the message is absent do we report found=false.
//
// Treating replies' empty result as definitive is what silently broke @-mentions
// and :ticket: reactions on top-level messages: their reply target is the
// mentioned/reacted message itself, which has no replies at that moment.
func (a *SlackAdapter) lookupMessage(ctx context.Context, channelID, ts string) messageLookup {
	if a.client == nil {
		return messageLookup{err: fmt.Errorf("no slack client")}
	}

	msgs, _, _, err := a.client.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{
		ChannelID: channelID,
		Timestamp: ts,
		Limit:     1,
		Inclusive: true,
	})
	if err == nil {
		for _, m := range msgs {
			if m.Timestamp == ts {
				return messageLookup{msg: m, found: true, certain: true}
			}
		}
	} else if !isMessageGoneErr(err) {
		// Anything other than a definitive "not found" (rate limit, transport,
		// scope) tells us nothing about the message; don't fall through and let
		// a second failing call look like an absent message.
		return messageLookup{err: err}
	}

	hist, err := a.client.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
		ChannelID: channelID,
		Latest:    ts,
		Oldest:    ts,
		Inclusive: true,
		Limit:     1,
	})
	if err != nil {
		if isMessageGoneErr(err) {
			return messageLookup{certain: true, err: err}
		}
		return messageLookup{err: err}
	}
	if hist != nil {
		for _, m := range hist.Messages {
			if m.Timestamp == ts {
				return messageLookup{msg: m, found: true, certain: true}
			}
		}
	}
	return messageLookup{certain: true}
}

// isMessageGoneErr reports whether a Slack error means the message itself is
// gone, as opposed to a transient or configuration failure.
func isMessageGoneErr(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "thread_not_found") || strings.Contains(msg, "message_not_found")
}

// mapStatusToMessage converts proto status to human-readable message
func (a *SlackAdapter) mapStatusToMessage(status *pb.StatusUpdate) string {
	if status.CustomMessage != "" {
		return status.CustomMessage
	}

	switch status.Status {
	case pb.StatusUpdate_THINKING:
		return "Thinking..."
	case pb.StatusUpdate_SEARCHING:
		return "Searching..."
	case pb.StatusUpdate_GENERATING:
		return "Generating response..."
	case pb.StatusUpdate_PROCESSING:
		return "Processing..."
	case pb.StatusUpdate_ANALYZING:
		return "Analyzing..."
	case pb.StatusUpdate_CUSTOM:
		return status.CustomMessage
	default:
		return "Working..."
	}
}

// getDefaultEmojiForStatus returns a default emoji for a status
func (a *SlackAdapter) getDefaultEmojiForStatus(status pb.StatusUpdate_Status) string {
	switch status {
	case pb.StatusUpdate_THINKING:
		return ":thought_balloon:"
	case pb.StatusUpdate_SEARCHING:
		return ":mag:"
	case pb.StatusUpdate_GENERATING:
		return ":pencil2:"
	case pb.StatusUpdate_PROCESSING:
		return ":gear:"
	case pb.StatusUpdate_ANALYZING:
		return ":bar_chart:"
	default:
		return ":robot_face:"
	}
}
