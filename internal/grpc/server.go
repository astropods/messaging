package grpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/astropods/messaging/internal/adapter"
	"github.com/astropods/messaging/internal/logctx"
	"github.com/astropods/messaging/internal/metrics"
	"github.com/astropods/messaging/internal/roomgrant"
	"github.com/astropods/messaging/internal/store"
	"github.com/astropods/messaging/internal/store/chatstore"
	pb "github.com/astropods/messaging/pkg/gen/astro/messaging/v1"
	"github.com/astropods/messaging/pkg/types"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const maxMessageBytes = 4 * 1024 * 1024

// Server implements the AgentMessaging gRPC service
type Server struct {
	pb.UnimplementedAgentMessagingServer

	// Adapters for different platforms
	adapters map[string]adapter.Adapter
	mu       sync.RWMutex

	// Thread history store
	threadStore *store.ThreadHistoryStore

	// Agent config store
	agentConfigStore *store.AgentConfigStore

	// Conversation metadata cache
	conversationCache store.ConversationStore

	// Chat store for conversations an agent copies in from an external system.
	// nil when chat persistence is disabled.
	chatStore *chatstore.Store

	// Active streams (for bidirectional communication)
	streams   map[string]*conversationStream
	streamsMu sync.RWMutex

	// gRPC server instance
	grpcServer *grpc.Server
	listenAddr string
}

// conversationStream holds bidirectional stream state
type conversationStream struct {
	stream         pb.AgentMessaging_ProcessConversationServer
	conversationID string
	cancel         context.CancelFunc
}

// gRPC ends the stream on any failed send, so the size check must come first.
func (cs *conversationStream) send(resp *pb.AgentResponse) error {
	if n := proto.Size(resp); n > maxMessageBytes {
		return fmt.Errorf("%w (%d bytes, limit %d)", adapter.ErrMessageTooLarge, n, maxMessageBytes)
	}
	return cs.stream.Send(resp)
}

// NewServer creates a new gRPC server
func NewServer(listenAddr string, threadStore *store.ThreadHistoryStore, convStore store.ConversationStore, agentConfigStore *store.AgentConfigStore) *Server {
	return &Server{
		adapters:          make(map[string]adapter.Adapter),
		threadStore:       threadStore,
		agentConfigStore:  agentConfigStore,
		conversationCache: convStore,
		streams:           make(map[string]*conversationStream),
		listenAddr:        listenAddr,
	}
}

// SetChatStore wires the sidecar-local chat store. nil disables SaveConversation.
func (s *Server) SetChatStore(cs *chatstore.Store) {
	s.chatStore = cs
}

// RegisterAdapter registers a platform adapter
func (s *Server) RegisterAdapter(name string, adpt adapter.Adapter) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.adapters[name] = adpt
	slog.Info("[gRPC] Registered adapter", "name", name)
}

// Start starts the gRPC server
func (s *Server) Start(ctx context.Context) error {
	lis, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}

	s.grpcServer = grpc.NewServer(
		grpc.MaxConcurrentStreams(100),
		grpc.MaxRecvMsgSize(maxMessageBytes),
		grpc.MaxSendMsgSize(maxMessageBytes),
	)

	pb.RegisterAgentMessagingServer(s.grpcServer, s)

	slog.Info("[gRPC] Server listening", "addr", s.listenAddr)

	// Start server in goroutine
	go func() {
		if err := s.grpcServer.Serve(lis); err != nil {
			slog.Error("[gRPC] Server error", "err", err)
		}
	}()

	// Wait for context cancellation
	<-ctx.Done()

	// Graceful shutdown
	slog.Info("[gRPC] Shutting down server...")
	s.grpcServer.GracefulStop()

	return nil
}

// Stop stops the gRPC server
func (s *Server) Stop() {
	if s.grpcServer != nil {
		s.grpcServer.GracefulStop()
	}
}

// ProcessConversation handles bidirectional streaming
func (s *Server) ProcessConversation(stream pb.AgentMessaging_ProcessConversationServer) error {
	ctx := stream.Context()
	streamID := fmt.Sprintf("stream-%p", stream)

	slog.Debug("[gRPC] New bidirectional stream", "id", streamID)
	metrics.ActiveStreams.Inc()
	defer metrics.ActiveStreams.Dec()

	// Wait for initial registration message from agent
	req, err := stream.Recv()
	if err != nil {
		slog.Warn("[gRPC] Stream closed before registration", "err", err)
		return err
	}

	// Extract conversation ID from first message (agent should send a registration)
	var conversationID string
	switch payload := req.Request.(type) {
	case *pb.ConversationRequest_Message:
		conversationID = payload.Message.ConversationId
	case *pb.ConversationRequest_AgentConfig:
		// Agent sent config as first message; store it and wait for registration
		if s.agentConfigStore != nil {
			s.agentConfigStore.Set(payload.AgentConfig)
			slog.Debug("[gRPC] Stored agent config from stream")
		}
		conversationID = adapter.AgentStreamID
	default:
		// For now, use a generic ID if no message provided
		conversationID = adapter.AgentStreamID
	}

	// Create stream context with cancellation
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Register the stream, keeping a handle to this exact registration so teardown
	// can tell whether it is still the current stream for the key.
	cs := &conversationStream{
		stream:         stream,
		conversationID: conversationID,
		cancel:         cancel,
	}
	s.streamsMu.Lock()
	s.streams[conversationID] = cs
	s.streamsMu.Unlock()

	slog.Debug("[gRPC] Registered agent stream", "conversation", conversationID)

	// Clean up on exit
	defer func() {
		if !s.unregisterStream(conversationID, cs) {
			// A newer stream replaced this one under the same key (agent reconnect):
			// it owns the in-flight turns now, so this teardown must not reap them.
			slog.Debug("[gRPC] Superseded agent stream ended; leaving current stream and its turns intact", "conversation", conversationID)
			return
		}
		slog.Debug("[gRPC] Unregistered agent stream", "conversation", conversationID)
		// Stream ended (disconnect/crash/dead peer): finalize the in-flight turns it
		// owned so clients get a terminal event instead of hanging. Scoped by the
		// stream's registration key — the shared agent stream owns every turn, a
		// per-conversation stream owns just its own. No-op when nothing is in flight.
		s.notifyAgentDisconnect(conversationID)
	}()

	// Handle incoming requests from agent
	for {
		req, err := stream.Recv()
		if err != nil {
			slog.Debug("[gRPC] Stream closed", "err", err)
			return err
		}

		switch payload := req.Request.(type) {
		case *pb.ConversationRequest_Message:
			// Agent sending a message — wrap as content and route through routeAgentResponse
			msg := payload.Message
			slog.Debug("[gRPC] Agent message", "conversation", msg.ConversationId)

			response := &pb.AgentResponse{
				ConversationId: msg.ConversationId,
				ResponseId:     msg.Id,
				Payload: &pb.AgentResponse_Content{
					Content: &pb.ContentChunk{
						Type:    pb.ContentChunk_END,
						Content: msg.Content,
					},
				},
			}
			if err := s.routeAgentResponse(streamCtx, response); err != nil {
				slog.Error("[gRPC] Error routing agent message", "err", err)
			}

		case *pb.ConversationRequest_Feedback:
			// Agent acknowledging feedback
			feedbackCtx := streamCtx
			if payload.Feedback.TraceContext != nil {
				feedbackCtx = logctx.WithTraceparent(
					feedbackCtx,
					payload.Feedback.TraceContext.Traceparent,
				)
			}
			logctx.FromContext(feedbackCtx).Debug(
				"[gRPC] Agent feedback",
				"conversation", payload.Feedback.ConversationId,
			)

		case *pb.ConversationRequest_AgentConfig:
			// Agent sending/updating its config
			if s.agentConfigStore != nil {
				s.agentConfigStore.Set(payload.AgentConfig)
				slog.Debug("[gRPC] Stored agent config from stream")
			}

		case *pb.ConversationRequest_AgentResponse:
			// Agent sending a typed response (ContentChunk, StatusUpdate, etc.)
			response := payload.AgentResponse
			responseCtx := streamCtx
			if response.TraceContext != nil {
				responseCtx = logctx.WithTraceparent(
					responseCtx,
					response.TraceContext.Traceparent,
				)
			}
			responseLog := logctx.FromContext(responseCtx)
			responseLog.Debug("[gRPC] Agent response", "conversation", response.ConversationId)
			if err := s.routeAgentResponse(responseCtx, response); err != nil {
				responseLog.Error("[gRPC] Error routing agent response", "err", err)
			}

		default:
			slog.Warn("[gRPC] Unknown request type in stream")
		}

		// Check if context is cancelled
		select {
		case <-streamCtx.Done():
			return streamCtx.Err()
		default:
		}
	}
}

// ProcessMessage handles server-side streaming (message → stream of responses)
func (s *Server) ProcessMessage(req *pb.Message, stream pb.AgentMessaging_ProcessMessageServer) error {
	slog.Debug("[gRPC] ProcessMessage", "id", req.Id, "platform", req.Platform)
	return nil
}

// GetThreadHistory returns thread history from store
func (s *Server) GetThreadHistory(ctx context.Context, req *pb.ThreadHistoryRequest) (*pb.ThreadHistoryResponse, error) {
	slog.Debug("[gRPC] GetThreadHistory", "conversation", req.ConversationId, "max", req.MaxMessages)

	// Check if we need to hydrate from platform
	if s.threadStore.IsStale(req.ConversationId, s.getRefreshInterval()) {
		slog.Debug("[gRPC] Thread history stale, hydrating from platform...")

		if err := s.hydrateThreadHistory(ctx, req.ConversationId); err != nil {
			slog.Warn("[gRPC] Failed to hydrate thread history", "err", err)
		}
	}

	maxMessages := int(req.MaxMessages)
	if maxMessages == 0 {
		maxMessages = 50
	}

	history := s.threadStore.GetHistory(req.ConversationId, maxMessages, req.IncludeDeleted)

	slog.Debug("[gRPC] Returning messages", "count", len(history.Messages), "conversation", req.ConversationId)

	return history, nil
}

// GetConversationMetadata returns conversation metadata
func (s *Server) GetConversationMetadata(ctx context.Context, req *pb.ConversationMetadataRequest) (*pb.ConversationMetadataResponse, error) {
	var conversationID string

	switch id := req.Identifier.(type) {
	case *pb.ConversationMetadataRequest_ConversationId:
		conversationID = id.ConversationId

	case *pb.ConversationMetadataRequest_PlatformId:
		conversationID = buildConversationID(id.PlatformId.Platform, id.PlatformId.ChannelId, id.PlatformId.ThreadId)

	default:
		return &pb.ConversationMetadataResponse{Found: false}, nil
	}

	conv, err := s.conversationCache.Get(ctx, conversationID)
	if err != nil {
		return &pb.ConversationMetadataResponse{
			ConversationId: conversationID,
			Found:          false,
		}, nil
	}

	return &pb.ConversationMetadataResponse{
		ConversationId:  conversationID,
		Platform:        conv.Platform,
		ChannelId:       conv.ChannelID,
		ThreadId:        conv.ThreadID,
		LastMessageTime: timestamppb.New(conv.LastMessageAt),
		MessageCount:    int32(conv.MessageCount), //nolint:gosec // MessageCount is bounded
		Found:           true,
	}, nil
}

type roomGranter interface {
	RoomGrant(conversationID string) (roomgrant.Grant, bool)
}

func (s *Server) GetRoomGrant(_ context.Context, req *pb.RoomGrantRequest) (*pb.RoomGrantResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, adpt := range s.adapters {
		granter, ok := adpt.(roomGranter)
		if !ok {
			continue
		}
		if g, ok := granter.RoomGrant(req.GetConversationId()); ok {
			return &pb.RoomGrantResponse{Found: true, RoomId: g.RoomID, Grant: g.Grant, ExpiresAt: timestamppb.New(g.ExpiresAt), ApiUrl: g.APIURL}, nil
		}
	}
	return &pb.RoomGrantResponse{}, nil
}

// HealthCheck returns server health status
func (s *Server) HealthCheck(ctx context.Context, req *pb.HealthCheckRequest) (*pb.HealthCheckResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	allHealthy := true
	for name, adpt := range s.adapters {
		if !adpt.IsHealthy(ctx) {
			slog.Warn("[gRPC] Adapter unhealthy", "name", name)
			allHealthy = false
		}
	}

	status := pb.HealthCheckResponse_HEALTHY
	if !allHealthy {
		status = pb.HealthCheckResponse_DEGRADED
	}

	return &pb.HealthCheckResponse{
		Status:  status,
		Version: "1.0.0",
	}, nil
}

// HandleIncomingMessage is called by adapters when a message arrives from a platform.
// This routes the message to the agent via gRPC stream.
func (s *Server) HandleIncomingMessage(ctx context.Context, msg *pb.Message) error {
	logIncomingMessage(msg)
	metrics.MessagesReceived.WithLabelValues(msg.Platform).Inc()
	start := time.Now()

	// Update conversation cache
	if err := s.updateConversationCache(ctx, msg); err != nil {
		slog.Warn("[gRPC] Failed to update conversation cache", "err", err)
	}

	// Find active agent stream
	s.streamsMu.RLock()
	var stream *conversationStream
	for _, s := range s.streams {
		stream = s
		break
	}
	s.streamsMu.RUnlock()

	if stream == nil {
		metrics.MessagesDropped.WithLabelValues(msg.Platform, "no_agent").Inc()
		slog.Warn("[gRPC] Dropped platform message: no agent stream", droppedMessageAttrs(msg)...)
		return adapter.ErrNoAgentStream
	}

	// Send message to agent via stream wrapped in AgentResponse with incoming_message payload
	response := &pb.AgentResponse{
		ConversationId: msg.ConversationId,
		ResponseId:     msg.Id,
		Payload: &pb.AgentResponse_IncomingMessage{
			IncomingMessage: msg,
		},
	}

	if err := stream.send(response); err != nil {
		if errors.Is(err, adapter.ErrMessageTooLarge) {
			metrics.MessagesDropped.WithLabelValues(msg.Platform, "too_large").Inc()
			slog.Warn("[gRPC] Dropped platform message: too large", append(droppedMessageAttrs(msg), "err", err)...)
		}
		return fmt.Errorf("failed to send to agent: %w", err)
	}

	metrics.MessagesForwarded.WithLabelValues(msg.Platform).Inc()
	metrics.MessageLatency.WithLabelValues(msg.Platform).Observe(time.Since(start).Seconds())
	slog.Debug("[gRPC] Message forwarded to agent via stream")
	return nil
}

// HandleIncomingFeedback is called by adapters when a platform feedback event
// (thumbs up/down, free-form comment, etc.) arrives. It mirrors
// HandleIncomingMessage: find the active agent stream, wrap the feedback in an
// AgentResponse, and forward it.
//
// Returns adapter.ErrNoAgentStream when no agent is connected — adapters
// should log and continue (the platform UI has already acknowledged the click).
func (s *Server) HandleIncomingFeedback(ctx context.Context, fb *pb.PlatformFeedback) error {
	if fb == nil {
		return fmt.Errorf("nil feedback")
	}
	if fb.TraceContext != nil {
		ctx = logctx.WithTraceparent(ctx, fb.TraceContext.Traceparent)
	}
	log := logctx.FromContext(ctx)

	kind := feedbackKind(fb)
	metrics.FeedbackReceived.WithLabelValues(kind).Inc()

	// Empty conversation_id is almost always an adapter bug (the click came
	// from a platform UI element that wasn't tagged with the originating
	// conversation). Warn loudly rather than silently dropping as "no agent".
	if fb.ConversationId == "" {
		log.Warn("[gRPC] Feedback dropped: empty conversation_id", "kind", kind)
		metrics.FeedbackDropped.WithLabelValues("empty_conversation_id").Inc()
		return adapter.ErrNoAgentStream
	}

	stream := s.findStreamForConversation(fb.ConversationId)
	if stream == nil {
		metrics.FeedbackDropped.WithLabelValues("no_agent").Inc()
		return adapter.ErrNoAgentStream
	}

	response := &pb.AgentResponse{
		ConversationId: fb.ConversationId,
		ResponseId:     fb.ResponseId,
		Payload:        &pb.AgentResponse_Feedback{Feedback: fb},
	}

	if err := stream.send(response); err != nil {
		metrics.FeedbackDropped.WithLabelValues("send_error").Inc()
		return fmt.Errorf("failed to send feedback to agent: %w", err)
	}

	log.Debug("[gRPC] Feedback forwarded to agent", "conversation", fb.ConversationId, "kind", kind)
	return nil
}

// feedbackKind returns a label string for the oneof variant of a PlatformFeedback.
// Only the variants currently emitted by adapters are enumerated; everything
// else rolls up under "unknown" until an adapter actually wires it.
func feedbackKind(fb *pb.PlatformFeedback) string {
	switch fb.Feedback.(type) {
	case *pb.PlatformFeedback_Reaction:
		return "reaction"
	case *pb.PlatformFeedback_Text:
		return "text"
	case *pb.PlatformFeedback_StreamControl:
		return "stream_control"
	case *pb.PlatformFeedback_Steer:
		return "steer"
	default:
		return "unknown"
	}
}

// SendAudioConfig sends an AudioStreamConfig to the agent via the gRPC bidirectional stream.
//
// This implements the adapter.AudioForwarder interface. It wraps the config in an
// AgentResponse proto (using the audio_config oneof field) and sends it on the
// active agent stream for this conversation.
//
// Note: AgentResponse is used for both directions on the bidi stream — it carries
// agent→platform responses AND server→agent forwarded data (incoming messages,
// audio). The name is a historical artifact; the proto comment documents this.
//
// Must be called before SendAudioChunk so the agent knows the encoding format.
func (s *Server) SendAudioConfig(conversationID string, config *pb.AudioStreamConfig) error {
	stream := s.findStreamForConversation(conversationID)
	if stream == nil {
		return fmt.Errorf("%w for conversation: %s", adapter.ErrNoAgentStream, conversationID)
	}
	slog.Debug("[gRPC] Sending audio config to agent", "conversation", conversationID, "encoding", config.Encoding.String(), "sampleRate", config.SampleRate)
	return stream.send(&pb.AgentResponse{
		ConversationId: conversationID,
		Payload:        &pb.AgentResponse_AudioConfig{AudioConfig: config},
	})
}

// SendAudioChunk sends a chunk of raw audio bytes to the agent via the gRPC stream.
//
// Each chunk carries a monotonic sequence number for ordering and a done flag.
// When done=true, the agent should treat this as end-of-segment and run STT
// on all accumulated audio. The data field may be nil/empty for the final chunk.
//
// Typical call pattern from the WebSocket handler:
//
//	SendAudioConfig(...)           // encoding, sample rate, etc.
//	SendAudioChunk(data, 1, false) // first audio frame
//	SendAudioChunk(data, 2, false) // second audio frame
//	...
//	SendAudioChunk(nil, N, true)   // end of segment — agent runs STT
func (s *Server) SendAudioChunk(conversationID string, data []byte, sequence int64, done bool) error {
	stream := s.findStreamForConversation(conversationID)
	if stream == nil {
		return fmt.Errorf("%w for conversation: %s", adapter.ErrNoAgentStream, conversationID)
	}
	return stream.send(&pb.AgentResponse{
		ConversationId: conversationID,
		Payload: &pb.AgentResponse_AudioChunk{
			AudioChunk: &pb.AudioChunk{
				Data:     data,
				Sequence: sequence,
				Done:     done,
			},
		},
	})
}

// unregisterStream removes cs as the stream for conversationID, but only if it is
// still the current registration, reporting whether it was. On agent reconnect a
// newer stream registers under the same key before this one's teardown runs;
// returning false there lets the caller skip disconnect handling so the live
// stream and the turns it now owns survive.
func (s *Server) unregisterStream(conversationID string, cs *conversationStream) (wasCurrent bool) {
	s.streamsMu.Lock()
	defer s.streamsMu.Unlock()
	if s.streams[conversationID] != cs {
		return false
	}
	delete(s.streams, conversationID)
	return true
}

// findStreamForConversation looks up the gRPC agent stream for a given conversation.
//
// Stream lookup strategy:
//  1. Try exact match by conversation ID (for agents that register per-conversation streams)
//  2. Fall back to the generic "agent-stream" key (for single-agent deployments where
//     one agent handles all conversations)
//
// This matches the same lookup pattern used by HandleIncomingMessage for text messages,
// ensuring audio and text are routed to the same agent.
// AgentConnected reports whether an agent has registered the shared stream that
// a send with no conversation-specific stream falls back to. Sends return
// adapter.ErrNoAgentStream until it has.
func (s *Server) AgentConnected() bool {
	s.streamsMu.RLock()
	defer s.streamsMu.RUnlock()
	_, ok := s.streams[adapter.AgentStreamID]
	return ok
}

func (s *Server) findStreamForConversation(conversationID string) *conversationStream {
	s.streamsMu.RLock()
	defer s.streamsMu.RUnlock()

	// Try conversation-specific stream first
	if cs, ok := s.streams[conversationID]; ok {
		return cs
	}

	// Fall back to the generic agent stream (single-agent mode)
	if cs, ok := s.streams[adapter.AgentStreamID]; ok {
		return cs
	}

	return nil
}

// routeAgentResponse routes typed AgentResponse payloads back to the appropriate platform adapter
func (s *Server) routeAgentResponse(ctx context.Context, response *pb.AgentResponse) error {
	conversationID := response.ConversationId
	log := logctx.FromContext(ctx)

	responseType := agentResponseType(response)
	metrics.AgentResponses.WithLabelValues(responseType).Inc()

	// Try to find the platform from conversation cache
	conv, err := s.conversationCache.Get(ctx, conversationID)
	if err == nil {
		// Found in cache — route to the specific adapter
		s.mu.RLock()
		adpt, exists := s.adapters[conv.Platform]
		s.mu.RUnlock()

		if exists {
			if err := adpt.HandleAgentResponse(ctx, response); err != nil {
				metrics.RoutingErrors.WithLabelValues(conv.Platform).Inc()
				return err
			}
			return nil
		}
	}

	// Conversation not in cache — broadcast to all adapters
	log.Debug("[gRPC] Conversation not in cache, broadcasting to all adapters", "conversation", conversationID)
	s.mu.RLock()
	defer s.mu.RUnlock()

	for name, adpt := range s.adapters {
		if err := adpt.HandleAgentResponse(ctx, response); err != nil {
			log.Error("[gRPC] Error routing agent response", "adapter", name, "err", err)
			metrics.RoutingErrors.WithLabelValues(name).Inc()
		}
	}

	return nil
}

// notifyAgentDisconnect finalizes in-flight turns after an agent stream ends.
// conversationID is the ended stream's registration key, forwarded to each
// handler so it can scope the reap (AgentStreamID = the shared stream that owns
// every turn; otherwise a single conversation). Adapters that stream turns
// implement adapter.AgentDisconnectHandler; others (e.g. Slack) are skipped.
// Uses a fresh context because the stream's context is already cancelled here.
func (s *Server) notifyAgentDisconnect(conversationID string) {
	type namedHandler struct {
		name string
		h    adapter.AgentDisconnectHandler
	}
	// Snapshot the handlers under the lock, then invoke them after releasing it:
	// HandleAgentDisconnect does a store write plus SSE fan-out per in-flight turn,
	// and we don't want to hold the adapter-registry lock across that I/O.
	s.mu.RLock()
	handlers := make([]namedHandler, 0, len(s.adapters))
	for name, adpt := range s.adapters {
		if h, ok := adpt.(adapter.AgentDisconnectHandler); ok {
			handlers = append(handlers, namedHandler{name, h})
		}
	}
	s.mu.RUnlock()
	for _, nh := range handlers {
		slog.Debug("[gRPC] Finalizing in-flight turns after agent disconnect", "adapter", nh.name, "conversation", conversationID)
		nh.h.HandleAgentDisconnect(context.Background(), conversationID)
	}
}

// agentResponseType returns a label string for the payload type of an AgentResponse.
func agentResponseType(r *pb.AgentResponse) string {
	switch r.Payload.(type) {
	case *pb.AgentResponse_IncomingMessage:
		return "incoming_message"
	case *pb.AgentResponse_Content:
		return "content"
	case *pb.AgentResponse_Status:
		return "status"
	case *pb.AgentResponse_Prompts:
		return "prompts"
	case *pb.AgentResponse_ThreadMetadata:
		return "thread_metadata"
	case *pb.AgentResponse_Error:
		return "error"
	case *pb.AgentResponse_AudioConfig:
		return "audio_config"
	case *pb.AgentResponse_AudioChunk:
		return "audio_chunk"
	case *pb.AgentResponse_Feedback:
		return "feedback"
	case *pb.AgentResponse_SteerOutcome:
		return "steer_outcome"
	default:
		return "unknown"
	}
}

// updateConversationCache updates the conversation metadata cache
func (s *Server) updateConversationCache(ctx context.Context, msg *pb.Message) error {
	conversationID := msg.ConversationId

	// Try to get existing conversation
	conv, err := s.conversationCache.Get(ctx, conversationID)
	if err != nil {
		// Create new conversation entry
		var channelID, threadID string
		if msg.PlatformContext != nil {
			channelID = msg.PlatformContext.ChannelId
			threadID = msg.PlatformContext.ThreadId
		}

		now := time.Now()
		return s.conversationCache.Create(ctx, &types.ConversationContext{
			ConversationID: conversationID,
			Platform:       msg.Platform,
			ChannelID:      channelID,
			ThreadID:       threadID,
			UserID:         msg.User.GetId(),
			CreatedAt:      now,
			LastMessageAt:  now,
			MessageCount:   1,
		})
	}

	// Update metadata
	conv.LastMessageAt = time.Now()
	conv.MessageCount++

	return s.conversationCache.Update(ctx, conv)
}

// SendToAgent sends a message to an agent stream
func (s *Server) SendToAgent(conversationID string, response *pb.AgentResponse) error {
	s.streamsMu.RLock()
	stream, exists := s.streams[conversationID]
	s.streamsMu.RUnlock()

	if !exists {
		return fmt.Errorf("no active stream for conversation: %s", conversationID)
	}

	return stream.send(response)
}

// hydrateThreadHistory fetches thread history from the appropriate adapter
func (s *Server) hydrateThreadHistory(ctx context.Context, conversationID string) error {
	conv, err := s.conversationCache.Get(ctx, conversationID)
	if err != nil {
		return fmt.Errorf("conversation not found: %w", err)
	}

	s.mu.RLock()
	adpt, exists := s.adapters[conv.Platform]
	s.mu.RUnlock()

	if !exists {
		return fmt.Errorf("no adapter for platform: %s", conv.Platform)
	}

	return adpt.HydrateThread(ctx, conversationID, s.threadStore)
}

func (s *Server) getRefreshInterval() time.Duration {
	return 5 * time.Minute
}

// Helper function to build conversation ID
func buildConversationID(platform, channelID, threadID string) string {
	if threadID != "" {
		return fmt.Sprintf("%s-%s-%s", platform, channelID, threadID)
	}
	return fmt.Sprintf("%s-%s", platform, channelID)
}

func droppedMessageAttrs(msg *pb.Message) []any {
	pc := msg.GetPlatformContext()
	return []any{
		"platform", msg.GetPlatform(),
		"conversation_id", msg.GetConversationId(),
		"channel_id", pc.GetChannelId(),
		"thread_id", pc.GetThreadId(),
		"message_id", pc.GetMessageId(),
	}
}

// logIncomingMessage is the one place where every adapter-originated message
// is logged on its way to the agent. Logging here (not in each adapter)
// guarantees a single, uniform record per inbound message regardless of
// platform — Slack, Web, or any future adapter — so debugging is consistent
// across the system. Logs at Debug; PlatformContext fields and the user id
// are emitted as structured attributes.
func logIncomingMessage(msg *pb.Message) {
	if msg == nil {
		return
	}
	attrs := []any{
		"id", msg.Id,
		"platform", msg.Platform,
		"conversation_id", msg.ConversationId,
		"user_id", msg.User.GetId(),
	}
	if pc := msg.PlatformContext; pc != nil {
		attrs = append(attrs,
			"channel_id", pc.ChannelId,
			"thread_id", pc.ThreadId,
			"thread_root_id", pc.ThreadRootId,
			"message_id", pc.MessageId,
			"event_kind", pc.EventKind.String(),
			"bot_user_id", pc.BotUserId,
		)
	}
	slog.Debug("[gRPC] Incoming platform message", attrs...)
}
