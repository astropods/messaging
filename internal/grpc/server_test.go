package grpc

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/astropods/messaging/internal/adapter"
	"github.com/astropods/messaging/internal/metrics"
	"github.com/astropods/messaging/internal/store"
	pb "github.com/astropods/messaging/pkg/gen/astro/messaging/v1"
	"github.com/astropods/messaging/pkg/types"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// mockAdapter implements adapter.Adapter for testing
type mockAdapter struct {
	platform  string
	mu        sync.Mutex
	healthy   bool
	responses []*pb.AgentResponse
	respErr   error
	handler   adapter.MessageHandler
}

func newMockAdapter(platform string) *mockAdapter {
	return &mockAdapter{
		platform:  platform,
		healthy:   true,
		responses: make([]*pb.AgentResponse, 0),
	}
}

func (m *mockAdapter) Initialize(ctx context.Context, config adapter.Config) error { return nil }
func (m *mockAdapter) Start(ctx context.Context) error                             { return nil }
func (m *mockAdapter) Stop(ctx context.Context) error                              { return nil }
func (m *mockAdapter) GetPlatformName() string                                     { return m.platform }
func (m *mockAdapter) IsHealthy(ctx context.Context) bool                          { return m.healthy }
func (m *mockAdapter) Capabilities() adapter.AdapterCapabilities {
	return adapter.AdapterCapabilities{}
}
func (m *mockAdapter) SetMessageHandler(handler adapter.MessageHandler) {
	m.handler = handler
}
func (m *mockAdapter) SetFeedbackHandler(handler adapter.FeedbackHandler) {}
func (m *mockAdapter) HydrateThread(ctx context.Context, conversationID string, s *store.ThreadHistoryStore) error {
	return nil
}

func (m *mockAdapter) HandleAgentResponse(ctx context.Context, response *pb.AgentResponse) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.respErr != nil {
		return m.respErr
	}
	m.responses = append(m.responses, response)
	return nil
}

func (m *mockAdapter) getLastResponse() *pb.AgentResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.responses) == 0 {
		return nil
	}
	return m.responses[len(m.responses)-1]
}

func (m *mockAdapter) getResponseCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.responses)
}

// --- Tests for HandleIncomingMessage ---

func TestHandleIncomingMessage_ForwardsToStream(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	var capturedResponse *pb.AgentResponse
	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			capturedResponse = resp
			return nil
		},
	}

	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         mockStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	msg := &pb.Message{
		Id:             "msg-100",
		Platform:       "slack",
		ConversationId: "conv-slack-123",
		Content:        "Test message",
		Timestamp:      timestamppb.Now(),
		PlatformContext: &pb.PlatformContext{
			MessageId:   "1234567890.123456",
			ChannelId:   "C123456",
			ThreadId:    "1234567890.000001",
			ChannelName: "#general",
			WorkspaceId: "T123456",
		},
		User: &pb.User{
			Id:       "U123456",
			Username: "testuser",
		},
	}

	beforeReceived := testutil.ToFloat64(metrics.MessagesReceived.WithLabelValues("slack"))
	beforeForwarded := testutil.ToFloat64(metrics.MessagesForwarded.WithLabelValues("slack"))

	err := server.HandleIncomingMessage(context.Background(), msg)
	if err != nil {
		t.Fatalf("HandleIncomingMessage failed: %v", err)
	}

	if got := testutil.ToFloat64(metrics.MessagesReceived.WithLabelValues("slack")) - beforeReceived; got != 1 {
		t.Errorf("MessagesReceived: expected +1, got +%v", got)
	}
	if got := testutil.ToFloat64(metrics.MessagesForwarded.WithLabelValues("slack")) - beforeForwarded; got != 1 {
		t.Errorf("MessagesForwarded: expected +1, got +%v", got)
	}

	if capturedResponse == nil {
		t.Fatal("expected message to be forwarded via stream")
	}

	if capturedResponse.ConversationId != "conv-slack-123" {
		t.Errorf("ConversationId: expected 'conv-slack-123', got %q", capturedResponse.ConversationId)
	}

	incoming := capturedResponse.GetIncomingMessage()
	if incoming == nil {
		t.Fatal("expected IncomingMessage payload")
	}

	// Verify full PlatformContext fidelity
	pc := incoming.PlatformContext
	if pc.MessageId != "1234567890.123456" {
		t.Errorf("MessageId: expected '1234567890.123456', got %q", pc.MessageId)
	}
	if pc.ChannelId != "C123456" {
		t.Errorf("ChannelId: expected 'C123456', got %q", pc.ChannelId)
	}
	if pc.ThreadId != "1234567890.000001" {
		t.Errorf("ThreadId: expected '1234567890.000001', got %q", pc.ThreadId)
	}
	if pc.ChannelName != "#general" {
		t.Errorf("ChannelName: expected '#general', got %q", pc.ChannelName)
	}
	if pc.WorkspaceId != "T123456" {
		t.Errorf("WorkspaceId: expected 'T123456', got %q", pc.WorkspaceId)
	}
}

func TestHandleIncomingMessage_NoActiveStream(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	msg := &pb.Message{
		Id:       "msg-101",
		Platform: "web",
		Content:  "Hello",
	}

	beforeDropped := testutil.ToFloat64(metrics.MessagesDropped.WithLabelValues("web", "no_agent"))

	err := server.HandleIncomingMessage(context.Background(), msg)
	if err == nil {
		t.Fatal("expected error when no active stream")
	}

	if got := testutil.ToFloat64(metrics.MessagesDropped.WithLabelValues("web", "no_agent")) - beforeDropped; got != 1 {
		t.Errorf("MessagesDropped{no_agent}: expected +1, got +%v", got)
	}
}

func TestHandleIncomingMessage_StreamSendError(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			return fmt.Errorf("stream broken")
		},
	}

	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         mockStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	msg := &pb.Message{
		Id:       "msg-102",
		Platform: "web",
		Content:  "Hello",
	}

	err := server.HandleIncomingMessage(context.Background(), msg)
	if err == nil {
		t.Fatal("expected error when stream send fails")
	}
}

func TestHandleIncomingMessage_PlatformContextPreserved(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	mock := newMockAdapter("web")
	server.RegisterAdapter("web", mock)

	var capturedResponse *pb.AgentResponse
	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			capturedResponse = resp
			return nil
		},
	}

	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         mockStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	msg := &pb.Message{
		Id:             "msg-001",
		Platform:       "web",
		Content:        "Hello agent",
		ConversationId: "conv-abc",
		Timestamp:      timestamppb.Now(),
		PlatformContext: &pb.PlatformContext{
			MessageId: "plat-msg-001",
			ChannelId: "conv-abc",
			ThreadId:  "thread-xyz",
		},
		User: &pb.User{
			Id:       "user-123",
			Username: "testuser",
		},
	}

	err := server.HandleIncomingMessage(context.Background(), msg)
	if err != nil {
		t.Fatalf("HandleIncomingMessage failed: %v", err)
	}

	if capturedResponse == nil {
		t.Fatal("expected response to be forwarded to agent stream")
	}

	incoming := capturedResponse.GetIncomingMessage()
	if incoming == nil {
		t.Fatal("expected IncomingMessage payload in AgentResponse")
	}

	pc := incoming.PlatformContext
	if pc == nil {
		t.Fatal("expected PlatformContext to be non-nil")
	}

	if pc.MessageId != "plat-msg-001" {
		t.Errorf("PlatformContext.MessageId: expected 'plat-msg-001', got %q", pc.MessageId)
	}
	if pc.ChannelId != "conv-abc" {
		t.Errorf("PlatformContext.ChannelId: expected 'conv-abc', got %q", pc.ChannelId)
	}
	if pc.ThreadId != "thread-xyz" {
		t.Errorf("PlatformContext.ThreadId: expected 'thread-xyz', got %q", pc.ThreadId)
	}
}

func TestHandleIncomingMessage_UserFieldsPreserved(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	var capturedResponse *pb.AgentResponse
	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			capturedResponse = resp
			return nil
		},
	}

	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         mockStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	msg := &pb.Message{
		Id:             "msg-003",
		Platform:       "slack",
		Content:        "Hello from Slack",
		ConversationId: "C99999",
		User: &pb.User{
			Id:       "U12345",
			Username: "slackuser",
		},
	}

	_, err := context.Background(), server.HandleIncomingMessage(context.Background(), msg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	incoming := capturedResponse.GetIncomingMessage()
	if incoming.User == nil {
		t.Fatal("expected User to be non-nil")
	}
	if incoming.User.Id != "U12345" {
		t.Errorf("User.Id: expected 'U12345', got %q", incoming.User.Id)
	}
	if incoming.User.Username != "slackuser" {
		t.Errorf("User.Username: expected 'slackuser', got %q", incoming.User.Username)
	}
}

// --- Tests for PlatformContext roundtrip ---

func TestPlatformContext_RoundtripWebMessage(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	webAdapter := newMockAdapter("web")
	server.RegisterAdapter("web", webAdapter)

	// Capture what gets sent to the agent
	var agentReceived *pb.AgentResponse
	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			agentReceived = resp
			return nil
		},
	}

	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         mockStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	// Web adapter sends incoming message as pb.Message directly
	incomingMsg := &pb.Message{
		Id:             "msg-web-001",
		Platform:       "web",
		Content:        "What is an API?",
		ConversationId: "conv-web-123",
		Timestamp:      timestamppb.Now(),
		PlatformContext: &pb.PlatformContext{
			MessageId: "msg-web-001",
			ChannelId: "conv-web-123",
		},
		User: &pb.User{
			Id:       "user-42",
			Username: "webuser",
		},
	}

	err := server.HandleIncomingMessage(context.Background(), incomingMsg)
	if err != nil {
		t.Fatalf("HandleIncomingMessage failed: %v", err)
	}

	incoming := agentReceived.GetIncomingMessage()
	if incoming == nil {
		t.Fatal("agent did not receive IncomingMessage")
	}

	receivedPC := incoming.PlatformContext
	if receivedPC == nil {
		t.Fatal("agent received nil PlatformContext")
	}

	// Agent echoes back the same PlatformContext as an AgentResponse
	agentResponse := &pb.AgentResponse{
		ConversationId: incoming.ConversationId,
		ResponseId:     "agent-resp-001",
		Payload: &pb.AgentResponse_Content{
			Content: &pb.ContentChunk{
				Type:    pb.ContentChunk_END,
				Content: "An API is an Application Programming Interface",
			},
		},
	}

	err = server.routeAgentResponse(context.Background(), agentResponse)
	if err != nil {
		t.Fatalf("routeAgentResponse failed: %v", err)
	}

	// Verify the adapter received the response
	resp := webAdapter.getLastResponse()
	if resp == nil {
		t.Fatal("web adapter did not receive the response")
	}

	if resp.ConversationId != "conv-web-123" {
		t.Errorf("ConversationId: expected 'conv-web-123', got %q", resp.ConversationId)
	}
	endContent := resp.GetContent()
	if endContent == nil {
		t.Fatal("expected Content payload")
	}
	if endContent.Content != "An API is an Application Programming Interface" {
		t.Errorf("Content mismatch: got %q", endContent.Content)
	}
}

func TestPlatformContext_RoundtripSlackThreadedMessage(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	slackAdapter := newMockAdapter("slack")
	server.RegisterAdapter("slack", slackAdapter)

	var agentReceived *pb.AgentResponse
	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			agentReceived = resp
			return nil
		},
	}

	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         mockStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	// Slack threaded message as pb.Message directly
	incomingMsg := &pb.Message{
		Id:             "msg-slack-001",
		Platform:       "slack",
		Content:        "Thread reply",
		ConversationId: "C123456-1234567890.000001",
		Timestamp:      timestamppb.Now(),
		PlatformContext: &pb.PlatformContext{
			MessageId: "1234567890.999999",
			ChannelId: "C123456",
			ThreadId:  "1234567890.000001",
		},
		User: &pb.User{
			Id:       "U123456",
			Username: "slackuser",
		},
	}

	err := server.HandleIncomingMessage(context.Background(), incomingMsg)
	if err != nil {
		t.Fatalf("HandleIncomingMessage failed: %v", err)
	}

	incoming := agentReceived.GetIncomingMessage()
	if incoming == nil {
		t.Fatal("agent did not receive IncomingMessage")
	}

	// Agent sends response
	agentResponse := &pb.AgentResponse{
		ConversationId: incoming.ConversationId,
		Payload: &pb.AgentResponse_Content{
			Content: &pb.ContentChunk{
				Type:    pb.ContentChunk_END,
				Content: "Here's my answer",
			},
		},
	}

	err = server.routeAgentResponse(context.Background(), agentResponse)
	if err != nil {
		t.Fatalf("routeAgentResponse failed: %v", err)
	}

	resp := slackAdapter.getLastResponse()
	if resp == nil {
		t.Fatal("slack adapter did not receive the response")
	}

	if resp.ConversationId != "C123456-1234567890.000001" {
		t.Errorf("ConversationId: expected 'C123456-1234567890.000001', got %q", resp.ConversationId)
	}
}

func TestPlatformContext_PlatformDataPreserved(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	var capturedResponse *pb.AgentResponse
	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			capturedResponse = resp
			return nil
		},
	}

	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         mockStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	msg := &pb.Message{
		Id:             "msg-200",
		Platform:       "slack",
		ConversationId: "conv-200",
		Content:        "Test",
		PlatformContext: &pb.PlatformContext{
			MessageId:   "1234567890.123456",
			ChannelId:   "C123456",
			WorkspaceId: "T999",
			PlatformData: map[string]string{
				"team_id":      "T999",
				"bot_id":       "B123",
				"app_id":       "A456",
				"custom_field": "custom_value",
			},
		},
		User: &pb.User{
			Id:       "U123",
			Username: "test",
		},
	}

	err := server.HandleIncomingMessage(context.Background(), msg)
	if err != nil {
		t.Fatalf("HandleIncomingMessage failed: %v", err)
	}

	incoming := capturedResponse.GetIncomingMessage()
	pc := incoming.PlatformContext

	if len(pc.PlatformData) != 4 {
		t.Errorf("expected 4 platform_data entries, got %d", len(pc.PlatformData))
	}
	if pc.PlatformData["team_id"] != "T999" {
		t.Errorf("platform_data[team_id]: expected 'T999', got %q", pc.PlatformData["team_id"])
	}
	if pc.PlatformData["custom_field"] != "custom_value" {
		t.Errorf("platform_data[custom_field]: expected 'custom_value', got %q", pc.PlatformData["custom_field"])
	}
}

// --- Tests for protobuf serialization edge cases ---

func TestProtobufMessage_ConversationIdPreserved(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	var capturedResponse *pb.AgentResponse
	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			capturedResponse = resp
			return nil
		},
	}

	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         mockStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	msg := &pb.Message{
		Id:             "msg-300",
		Platform:       "web",
		ConversationId: "conv-uuid-with-dashes-123",
		Content:        "Test conversation ID preservation",
		PlatformContext: &pb.PlatformContext{
			MessageId: "msg-300",
			ChannelId: "conv-uuid-with-dashes-123",
		},
	}

	err := server.HandleIncomingMessage(context.Background(), msg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if capturedResponse.ConversationId != "conv-uuid-with-dashes-123" {
		t.Errorf("ConversationId: expected 'conv-uuid-with-dashes-123', got %q", capturedResponse.ConversationId)
	}

	incoming := capturedResponse.GetIncomingMessage()
	if incoming.ConversationId != "conv-uuid-with-dashes-123" {
		t.Errorf("IncomingMessage.ConversationId: expected 'conv-uuid-with-dashes-123', got %q", incoming.ConversationId)
	}
}

func TestProtobufMessage_TimestampPreserved(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	var capturedResponse *pb.AgentResponse
	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			capturedResponse = resp
			return nil
		},
	}

	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         mockStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	now := time.Now().UTC().Truncate(time.Second)
	msg := &pb.Message{
		Id:             "msg-301",
		Platform:       "web",
		ConversationId: "conv-301",
		Content:        "Test timestamp",
		Timestamp:      timestamppb.New(now),
		PlatformContext: &pb.PlatformContext{
			MessageId: "msg-301",
			ChannelId: "conv-301",
		},
	}

	err := server.HandleIncomingMessage(context.Background(), msg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	incoming := capturedResponse.GetIncomingMessage()
	if incoming.Timestamp == nil {
		t.Fatal("expected Timestamp to be preserved")
	}

	receivedTime := incoming.Timestamp.AsTime().UTC().Truncate(time.Second)
	if !receivedTime.Equal(now) {
		t.Errorf("Timestamp: expected %v, got %v", now, receivedTime)
	}
}

func TestProtobufMessage_AttachmentsPreserved(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	var capturedResponse *pb.AgentResponse
	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			capturedResponse = resp
			return nil
		},
	}

	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         mockStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	msg := &pb.Message{
		Id:             "msg-400",
		Platform:       "slack",
		Content:        "Check this file",
		ConversationId: "C123",
		Timestamp:      timestamppb.Now(),
		Attachments: []*pb.Attachment{
			{
				Type:      pb.Attachment_IMAGE,
				Url:       "https://example.com/image.png",
				Filename:  "screenshot.png",
				MimeType:  "image/png",
				SizeBytes: 1024,
			},
		},
	}

	err := server.HandleIncomingMessage(context.Background(), msg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	incoming := capturedResponse.GetIncomingMessage()
	if len(incoming.Attachments) != 1 {
		t.Fatalf("expected 1 attachment, got %d", len(incoming.Attachments))
	}

	att := incoming.Attachments[0]
	if att.Url != "https://example.com/image.png" {
		t.Errorf("Attachment.Url: expected 'https://example.com/image.png', got %q", att.Url)
	}
	if att.Filename != "screenshot.png" {
		t.Errorf("Attachment.Filename: expected 'screenshot.png', got %q", att.Filename)
	}
	if att.MimeType != "image/png" {
		t.Errorf("Attachment.MimeType: expected 'image/png', got %q", att.MimeType)
	}
	if att.SizeBytes != 1024 {
		t.Errorf("Attachment.SizeBytes: expected 1024, got %d", att.SizeBytes)
	}
}

// --- Tests for buildConversationID ---

func TestBuildConversationID(t *testing.T) {
	tests := []struct {
		name      string
		platform  string
		channelID string
		threadID  string
		expected  string
	}{
		{
			name:      "with thread",
			platform:  "slack",
			channelID: "C123456",
			threadID:  "1234567890.123456",
			expected:  "slack-C123456-1234567890.123456",
		},
		{
			name:      "without thread",
			platform:  "slack",
			channelID: "C123456",
			threadID:  "",
			expected:  "slack-C123456",
		},
		{
			name:      "web platform",
			platform:  "web",
			channelID: "conv-uuid-123",
			threadID:  "",
			expected:  "web-conv-uuid-123",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := buildConversationID(tt.platform, tt.channelID, tt.threadID)
			if result != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result)
			}
		})
	}
}

// --- Tests for HealthCheck ---

func TestHealthCheck_AllHealthy(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	mock1 := newMockAdapter("web")
	mock2 := newMockAdapter("slack")
	server.RegisterAdapter("web", mock1)
	server.RegisterAdapter("slack", mock2)

	resp, err := server.HealthCheck(context.Background(), &pb.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("HealthCheck failed: %v", err)
	}

	if resp.Status != pb.HealthCheckResponse_HEALTHY {
		t.Errorf("expected HEALTHY, got %v", resp.Status)
	}
}

func TestHealthCheck_Degraded(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	healthyAdapter := newMockAdapter("web")
	unhealthyAdapter := newMockAdapter("slack")
	unhealthyAdapter.healthy = false

	server.RegisterAdapter("web", healthyAdapter)
	server.RegisterAdapter("slack", unhealthyAdapter)

	resp, err := server.HealthCheck(context.Background(), &pb.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("HealthCheck failed: %v", err)
	}

	if resp.Status != pb.HealthCheckResponse_DEGRADED {
		t.Errorf("expected DEGRADED, got %v", resp.Status)
	}
}

// --- Tests for RegisterAdapter ---

func TestRegisterAdapter(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	mock := newMockAdapter("web")
	server.RegisterAdapter("web", mock)

	server.mu.RLock()
	adpt, exists := server.adapters["web"]
	server.mu.RUnlock()

	if !exists {
		t.Fatal("expected adapter to be registered")
	}
	if adpt.GetPlatformName() != "web" {
		t.Errorf("expected platform 'web', got %q", adpt.GetPlatformName())
	}
}

// --- Tests for SendToAgent ---

func TestSendToAgent_Success(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	var capturedResponse *pb.AgentResponse
	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			capturedResponse = resp
			return nil
		},
	}

	server.streamsMu.Lock()
	server.streams["conv-123"] = &conversationStream{
		stream:         mockStream,
		conversationID: "conv-123",
	}
	server.streamsMu.Unlock()

	resp := &pb.AgentResponse{
		ConversationId: "conv-123",
		Payload: &pb.AgentResponse_Content{
			Content: &pb.ContentChunk{
				Type:    pb.ContentChunk_DELTA,
				Content: "test content",
			},
		},
	}

	err := server.SendToAgent("conv-123", resp)
	if err != nil {
		t.Fatalf("SendToAgent failed: %v", err)
	}

	if capturedResponse == nil {
		t.Fatal("expected response to be sent")
	}
}

func TestSendToAgent_NoStream(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	resp := &pb.AgentResponse{
		ConversationId: "nonexistent",
	}

	err := server.SendToAgent("nonexistent", resp)
	if err == nil {
		t.Fatal("expected error for nonexistent stream")
	}
}

// --- Tests for AgentConfig handling ---

func TestNewServer_WithAgentConfigStore(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	configStore := store.NewAgentConfigStore()
	server := NewServer(":0", threadStore, convStore, configStore)

	if server.agentConfigStore != configStore {
		t.Error("expected agentConfigStore to be set")
	}
}

func TestNewServer_NilAgentConfigStore(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	if server.agentConfigStore != nil {
		t.Error("expected agentConfigStore to be nil")
	}
}

// --- Tests for routeAgentResponse ---

func TestRouteAgentResponse_RoutesViaCacheToCorrectAdapter(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	webAdapter := newMockAdapter("web")
	slackAdapter := newMockAdapter("slack")
	server.RegisterAdapter("web", webAdapter)
	server.RegisterAdapter("slack", slackAdapter)

	ctx := context.Background()
	convStore.Create(ctx, &types.ConversationContext{
		ConversationID: "conv-web-123",
		Platform:       "web",
		ChannelID:      "conv-web-123",
	})

	response := &pb.AgentResponse{
		ConversationId: "conv-web-123",
		Payload: &pb.AgentResponse_Content{
			Content: &pb.ContentChunk{
				Type:    pb.ContentChunk_DELTA,
				Content: "Hello",
			},
		},
	}

	err := server.routeAgentResponse(ctx, response)
	if err != nil {
		t.Fatalf("routeAgentResponse failed: %v", err)
	}

	if webAdapter.getLastResponse() == nil {
		t.Fatal("expected web adapter to receive response")
	}
	if slackAdapter.getLastResponse() != nil {
		t.Error("slack adapter should not receive response for web conversation")
	}
}

func TestRouteAgentResponse_BroadcastsWhenNotInCache(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	webAdapter := newMockAdapter("web")
	slackAdapter := newMockAdapter("slack")
	server.RegisterAdapter("web", webAdapter)
	server.RegisterAdapter("slack", slackAdapter)

	response := &pb.AgentResponse{
		ConversationId: "unknown-conv",
		Payload: &pb.AgentResponse_Status{
			Status: &pb.StatusUpdate{
				Status: pb.StatusUpdate_THINKING,
			},
		},
	}

	err := server.routeAgentResponse(context.Background(), response)
	if err != nil {
		t.Fatalf("routeAgentResponse failed: %v", err)
	}

	if webAdapter.getLastResponse() == nil {
		t.Error("expected web adapter to receive broadcast")
	}
	if slackAdapter.getLastResponse() == nil {
		t.Error("expected slack adapter to receive broadcast")
	}
}

func TestRouteAgentResponse_StatusUpdate(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	webAdapter := newMockAdapter("web")
	server.RegisterAdapter("web", webAdapter)

	ctx := context.Background()
	convStore.Create(ctx, &types.ConversationContext{
		ConversationID: "conv-1",
		Platform:       "web",
		ChannelID:      "conv-1",
	})

	response := &pb.AgentResponse{
		ConversationId: "conv-1",
		Payload: &pb.AgentResponse_Status{
			Status: &pb.StatusUpdate{
				Status:        pb.StatusUpdate_PROCESSING,
				CustomMessage: "Running search_docs",
				Emoji:         "🔧",
			},
		},
	}

	err := server.routeAgentResponse(ctx, response)
	if err != nil {
		t.Fatalf("routeAgentResponse failed: %v", err)
	}

	resp := webAdapter.getLastResponse()
	if resp == nil {
		t.Fatal("expected adapter to receive response")
	}

	status := resp.GetStatus()
	if status == nil {
		t.Fatal("expected Status payload")
	}
	if status.Status != pb.StatusUpdate_PROCESSING {
		t.Errorf("expected PROCESSING, got %v", status.Status)
	}
	if status.CustomMessage != "Running search_docs" {
		t.Errorf("expected 'Running search_docs', got %q", status.CustomMessage)
	}
}

func TestRouteAgentResponse_ContentChunkSequence(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	webAdapter := newMockAdapter("web")
	server.RegisterAdapter("web", webAdapter)

	ctx := context.Background()
	convStore.Create(ctx, &types.ConversationContext{
		ConversationID: "conv-1",
		Platform:       "web",
		ChannelID:      "conv-1",
	})

	chunks := []struct {
		chunkType pb.ContentChunk_ChunkType
		content   string
	}{
		{pb.ContentChunk_START, ""},
		{pb.ContentChunk_DELTA, "Hello "},
		{pb.ContentChunk_DELTA, "world"},
		{pb.ContentChunk_END, "Hello world"},
	}

	for _, c := range chunks {
		resp := &pb.AgentResponse{
			ConversationId: "conv-1",
			Payload: &pb.AgentResponse_Content{
				Content: &pb.ContentChunk{
					Type:    c.chunkType,
					Content: c.content,
				},
			},
		}
		if err := server.routeAgentResponse(ctx, resp); err != nil {
			t.Fatalf("routeAgentResponse failed for %v: %v", c.chunkType, err)
		}
	}

	if webAdapter.getResponseCount() != 4 {
		t.Errorf("expected 4 responses, got %d", webAdapter.getResponseCount())
	}

	last := webAdapter.getLastResponse()
	endContent := last.GetContent()
	if endContent.Type != pb.ContentChunk_END {
		t.Errorf("expected END chunk, got %v", endContent.Type)
	}
	if endContent.Content != "Hello world" {
		t.Errorf("expected 'Hello world', got %q", endContent.Content)
	}
}

func TestRouteAgentResponse_AdapterReturnsError(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	webAdapter := newMockAdapter("web")
	webAdapter.respErr = fmt.Errorf("adapter broken")
	server.RegisterAdapter("web", webAdapter)

	ctx := context.Background()
	convStore.Create(ctx, &types.ConversationContext{
		ConversationID: "conv-err",
		Platform:       "web",
	})

	resp := &pb.AgentResponse{
		ConversationId: "conv-err",
		Payload: &pb.AgentResponse_Content{
			Content: &pb.ContentChunk{
				Type:    pb.ContentChunk_END,
				Content: "test",
			},
		},
	}

	err := server.routeAgentResponse(ctx, resp)
	if err == nil {
		t.Fatal("expected error when adapter returns error")
	}
	if !strings.Contains(err.Error(), "adapter broken") {
		t.Errorf("expected 'adapter broken' in error, got: %v", err)
	}
}

func TestRouteAgentResponse_EmptyConversationID(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	webAdapter := newMockAdapter("web")
	server.RegisterAdapter("web", webAdapter)

	resp := &pb.AgentResponse{
		ConversationId: "",
		Payload: &pb.AgentResponse_Content{
			Content: &pb.ContentChunk{
				Type:    pb.ContentChunk_END,
				Content: "test",
			},
		},
	}

	err := server.routeAgentResponse(context.Background(), resp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if webAdapter.getResponseCount() != 1 {
		t.Errorf("expected 1 broadcast response, got %d", webAdapter.getResponseCount())
	}
}

// --- Tests for updateConversationCache ---

func TestUpdateConversationCache_CreatesNewEntry(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	msg := &pb.Message{
		Id:             "msg-001",
		Platform:       "slack",
		ConversationId: "C123-thread-ts",
		Content:        "Hello",
		PlatformContext: &pb.PlatformContext{
			ChannelId: "C123",
			ThreadId:  "thread-ts",
		},
		User: &pb.User{
			Id:       "U456",
			Username: "testuser",
		},
	}

	err := server.updateConversationCache(context.Background(), msg)
	if err != nil {
		t.Fatalf("updateConversationCache failed: %v", err)
	}

	conv, err := convStore.Get(context.Background(), "C123-thread-ts")
	if err != nil {
		t.Fatalf("expected conversation to be in cache: %v", err)
	}

	if conv.Platform != "slack" {
		t.Errorf("Platform: expected 'slack', got %q", conv.Platform)
	}
	if conv.ChannelID != "C123" {
		t.Errorf("ChannelID: expected 'C123', got %q", conv.ChannelID)
	}
	if conv.ThreadID != "thread-ts" {
		t.Errorf("ThreadID: expected 'thread-ts', got %q", conv.ThreadID)
	}
	if conv.UserID != "U456" {
		t.Errorf("UserID: expected 'U456', got %q", conv.UserID)
	}
	if conv.MessageCount != 1 {
		t.Errorf("MessageCount: expected 1, got %d", conv.MessageCount)
	}
}

func TestUpdateConversationCache_UpdatesExistingEntry(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	ctx := context.Background()
	convStore.Create(ctx, &types.ConversationContext{
		ConversationID: "conv-1",
		Platform:       "web",
		ChannelID:      "conv-1",
		MessageCount:   5,
	})

	msg := &pb.Message{
		ConversationId: "conv-1",
		Platform:       "web",
		Content:        "New message",
		User:           &pb.User{Id: "u1"},
	}

	err := server.updateConversationCache(ctx, msg)
	if err != nil {
		t.Fatalf("updateConversationCache failed: %v", err)
	}

	conv, _ := convStore.Get(ctx, "conv-1")
	if conv.MessageCount != 6 {
		t.Errorf("MessageCount: expected 6, got %d", conv.MessageCount)
	}
}

func TestUpdateConversationCache_NilPlatformContext(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	msg := &pb.Message{
		ConversationId:  "conv-no-pc",
		Platform:        "web",
		Content:         "No platform context",
		PlatformContext: nil,
		User:            &pb.User{Id: "u1"},
	}

	err := server.updateConversationCache(context.Background(), msg)
	if err != nil {
		t.Fatalf("should not error with nil PlatformContext: %v", err)
	}

	conv, err := convStore.Get(context.Background(), "conv-no-pc")
	if err != nil {
		t.Fatalf("expected conversation to be created: %v", err)
	}
	if conv.ChannelID != "" {
		t.Errorf("ChannelID: expected empty, got %q", conv.ChannelID)
	}
}

func TestRouteAgentResponse_UsesCache_AfterIncomingMessage(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	webAdapter := newMockAdapter("web")
	slackAdapter := newMockAdapter("slack")
	server.RegisterAdapter("web", webAdapter)
	server.RegisterAdapter("slack", slackAdapter)

	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error { return nil },
	}
	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         mockStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	ctx := context.Background()
	incomingMsg := &pb.Message{
		Id:             "msg-1",
		Platform:       "web",
		ConversationId: "conv-web-999",
		Content:        "Hello",
		PlatformContext: &pb.PlatformContext{
			ChannelId: "conv-web-999",
			MessageId: "msg-1",
		},
		User: &pb.User{Id: "u1"},
	}
	server.HandleIncomingMessage(ctx, incomingMsg)

	agentResp := &pb.AgentResponse{
		ConversationId: "conv-web-999",
		Payload: &pb.AgentResponse_Content{
			Content: &pb.ContentChunk{
				Type:    pb.ContentChunk_END,
				Content: "Hi there!",
			},
		},
	}

	err := server.routeAgentResponse(ctx, agentResp)
	if err != nil {
		t.Fatalf("routeAgentResponse failed: %v", err)
	}

	if webAdapter.getLastResponse() == nil {
		t.Fatal("expected web adapter to receive response")
	}
	if slackAdapter.getLastResponse() != nil {
		t.Error("slack adapter should NOT receive response — cache should route to web only")
	}
}

func TestUpdateConversationCache_SecondMessageIncrements(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	ctx := context.Background()
	msg := &pb.Message{
		Id:             "msg-1",
		Platform:       "web",
		ConversationId: "conv-inc",
		Content:        "First",
		User:           &pb.User{Id: "user-1"},
	}

	server.updateConversationCache(ctx, msg)

	msg2 := &pb.Message{
		Id:             "msg-2",
		Platform:       "web",
		ConversationId: "conv-inc",
		Content:        "Second",
		User:           &pb.User{Id: "user-1"},
	}

	server.updateConversationCache(ctx, msg2)

	conv, _ := convStore.Get(ctx, "conv-inc")
	if conv.MessageCount != 2 {
		t.Errorf("expected messageCount 2 after second message, got %d", conv.MessageCount)
	}
}

// --- Tests for findStreamForConversation (audio routing) ---

func TestFindStreamForConversation_MatchesExactConversation(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	stream1 := &captureStream{}
	stream2 := &captureStream{}

	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         stream1,
		conversationID: "agent-stream",
	}
	server.streams["conv-audio-1"] = &conversationStream{
		stream:         stream2,
		conversationID: "conv-audio-1",
	}
	server.streamsMu.Unlock()

	found := server.findStreamForConversation("conv-audio-1")
	if found == nil {
		t.Fatal("expected to find stream for conv-audio-1")
	}
	if found.stream != stream2 {
		t.Error("expected conversation-specific stream, got a different one")
	}
}

// A reconnecting agent registers a new stream under the same key before the old
// stream's teardown runs. The superseded teardown must not drop the live stream
// or trigger disconnect finalization of the turns the new stream now owns.
func TestUnregisterStream_SupersededReconnectKeepsCurrent(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	old := &conversationStream{stream: &captureStream{}, conversationID: "agent-stream"}
	fresh := &conversationStream{stream: &captureStream{}, conversationID: "agent-stream"}

	server.streamsMu.Lock()
	server.streams["agent-stream"] = old
	server.streams["agent-stream"] = fresh // reconnect replaces under the same key
	server.streamsMu.Unlock()

	if server.unregisterStream("agent-stream", old) {
		t.Error("superseded stream reported as current; disconnect would reap the live stream's turns")
	}
	if got := server.findStreamForConversation("agent-stream"); got != fresh {
		t.Error("superseded teardown dropped the current stream registration")
	}

	if !server.unregisterStream("agent-stream", fresh) {
		t.Error("current stream teardown should report wasCurrent=true")
	}
	if got := server.findStreamForConversation("agent-stream"); got != nil {
		t.Error("current stream should be unregistered after its own teardown")
	}
}

func TestFindStreamForConversation_FallsBackToAgentStream(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	agentStream := &captureStream{}

	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         agentStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	// Look up a conversation that has no specific stream
	found := server.findStreamForConversation("conv-unknown")
	if found == nil {
		t.Fatal("expected fallback to agent-stream")
	}
	if found.stream != agentStream {
		t.Error("expected the agent-stream fallback")
	}
}

func TestFindStreamForConversation_ReturnsNilWhenEmpty(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	found := server.findStreamForConversation("anything")
	if found != nil {
		t.Error("expected nil when no streams registered")
	}
}

func TestSendAudioConfig_RoutesToCorrectStream(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	var stream1Responses []*pb.AgentResponse
	var stream2Responses []*pb.AgentResponse

	mock1 := &captureStream{sendFunc: func(resp *pb.AgentResponse) error {
		stream1Responses = append(stream1Responses, resp)
		return nil
	}}
	mock2 := &captureStream{sendFunc: func(resp *pb.AgentResponse) error {
		stream2Responses = append(stream2Responses, resp)
		return nil
	}}

	server.streamsMu.Lock()
	server.streams["conv-A"] = &conversationStream{stream: mock1, conversationID: "conv-A"}
	server.streams["conv-B"] = &conversationStream{stream: mock2, conversationID: "conv-B"}
	server.streamsMu.Unlock()

	config := &pb.AudioStreamConfig{
		Encoding:       pb.AudioEncoding_WEBM_OPUS,
		SampleRate:     48000,
		Channels:       1,
		ConversationId: "conv-B",
	}

	err := server.SendAudioConfig("conv-B", config)
	if err != nil {
		t.Fatalf("SendAudioConfig failed: %v", err)
	}

	if len(stream1Responses) != 0 {
		t.Error("conv-A stream should not receive audio config meant for conv-B")
	}
	if len(stream2Responses) != 1 {
		t.Fatalf("expected conv-B stream to receive 1 response, got %d", len(stream2Responses))
	}

	got := stream2Responses[0].GetAudioConfig()
	if got == nil {
		t.Fatal("expected AudioConfig payload")
	}
	if got.Encoding != pb.AudioEncoding_WEBM_OPUS {
		t.Errorf("expected WEBM_OPUS, got %v", got.Encoding)
	}
}

func TestSendAudioChunk_RoutesToCorrectStream(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	var received []*pb.AgentResponse
	mock := &captureStream{sendFunc: func(resp *pb.AgentResponse) error {
		received = append(received, resp)
		return nil
	}}

	server.streamsMu.Lock()
	server.streams["conv-audio"] = &conversationStream{stream: mock, conversationID: "conv-audio"}
	server.streamsMu.Unlock()

	audioData := []byte{0x01, 0x02, 0x03, 0x04}
	err := server.SendAudioChunk("conv-audio", audioData, 1, false)
	if err != nil {
		t.Fatalf("SendAudioChunk failed: %v", err)
	}

	err = server.SendAudioChunk("conv-audio", nil, 2, true)
	if err != nil {
		t.Fatalf("SendAudioChunk (done) failed: %v", err)
	}

	if len(received) != 2 {
		t.Fatalf("expected 2 responses, got %d", len(received))
	}

	chunk1 := received[0].GetAudioChunk()
	if chunk1 == nil || chunk1.Sequence != 1 || chunk1.Done {
		t.Errorf("chunk1: expected seq=1 done=false, got seq=%d done=%v", chunk1.GetSequence(), chunk1.GetDone())
	}
	if !bytes.Equal(chunk1.Data, audioData) {
		t.Error("chunk1 data mismatch")
	}

	chunk2 := received[1].GetAudioChunk()
	if chunk2 == nil || chunk2.Sequence != 2 || !chunk2.Done {
		t.Errorf("chunk2: expected seq=2 done=true, got seq=%d done=%v", chunk2.GetSequence(), chunk2.GetDone())
	}
}

func TestSendAudioConfig_NoStream(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	err := server.SendAudioConfig("nonexistent", &pb.AudioStreamConfig{})
	if err == nil {
		t.Fatal("expected error when no stream available")
	}
	if !strings.Contains(err.Error(), "nonexistent") {
		t.Errorf("expected error to mention conversation ID, got: %v", err)
	}
}

func TestSendAudioChunk_NoStream(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	err := server.SendAudioChunk("nonexistent", []byte{0x01}, 1, false)
	if err == nil {
		t.Fatal("expected error when no stream available")
	}
}

// --- Tests for HandleIncomingFeedback ---

func TestHandleIncomingFeedback_ForwardsReactionToAgent(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	var captured *pb.AgentResponse
	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			captured = resp
			return nil
		},
	}
	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         mockStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	fb := &pb.PlatformFeedback{
		ConversationId: "C123-thread-1",
		ResponseId:     "1234567890.000001",
		Timestamp:      timestamppb.Now(),
		User:           &pb.User{Id: "U99", Username: "alice"},
		Feedback: &pb.PlatformFeedback_Reaction{
			Reaction: &pb.MessageReaction{Type: pb.MessageReaction_THUMBS_UP, Added: true},
		},
	}

	beforeReceived := testutil.ToFloat64(metrics.FeedbackReceived.WithLabelValues("reaction"))

	if err := server.HandleIncomingFeedback(context.Background(), fb); err != nil {
		t.Fatalf("HandleIncomingFeedback failed: %v", err)
	}

	if got := testutil.ToFloat64(metrics.FeedbackReceived.WithLabelValues("reaction")) - beforeReceived; got != 1 {
		t.Errorf("FeedbackReceived{reaction}: expected +1, got +%v", got)
	}

	if captured == nil {
		t.Fatal("expected feedback to be forwarded via stream")
	}
	if captured.ConversationId != "C123-thread-1" {
		t.Errorf("ConversationId: expected 'C123-thread-1', got %q", captured.ConversationId)
	}
	if captured.ResponseId != "1234567890.000001" {
		t.Errorf("ResponseId: expected '1234567890.000001', got %q", captured.ResponseId)
	}
	gotFB := captured.GetFeedback()
	if gotFB == nil {
		t.Fatal("expected Feedback payload")
	}
	react := gotFB.GetReaction()
	if react == nil {
		t.Fatal("expected Reaction variant")
	}
	if react.Type != pb.MessageReaction_THUMBS_UP {
		t.Errorf("ReactionType: expected THUMBS_UP, got %v", react.Type)
	}
	if gotFB.User == nil || gotFB.User.Id != "U99" {
		t.Errorf("User.Id: expected 'U99', got %v", gotFB.User)
	}
}

func TestHandleIncomingFeedback_ForwardsTextToAgent(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	var captured *pb.AgentResponse
	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			captured = resp
			return nil
		},
	}
	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{
		stream:         mockStream,
		conversationID: "agent-stream",
	}
	server.streamsMu.Unlock()

	fb := &pb.PlatformFeedback{
		ConversationId: "C123-thread-1",
		User:           &pb.User{Id: "U99"},
		Feedback: &pb.PlatformFeedback_Text{
			Text: &pb.TextFeedback{Text: "looks good", Prompt: "What did you think?"},
		},
	}

	beforeReceived := testutil.ToFloat64(metrics.FeedbackReceived.WithLabelValues("text"))

	if err := server.HandleIncomingFeedback(context.Background(), fb); err != nil {
		t.Fatalf("HandleIncomingFeedback failed: %v", err)
	}

	if got := testutil.ToFloat64(metrics.FeedbackReceived.WithLabelValues("text")) - beforeReceived; got != 1 {
		t.Errorf("FeedbackReceived{text}: expected +1, got +%v", got)
	}
	text := captured.GetFeedback().GetText()
	if text == nil || text.Text != "looks good" {
		t.Errorf("expected TextFeedback with 'looks good', got %v", text)
	}
}

func TestHandleIncomingFeedback_NilReturnsError(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	err := server.HandleIncomingFeedback(context.Background(), nil)
	if err == nil {
		t.Fatal("expected error for nil feedback")
	}
}

func TestHandleIncomingFeedback_EmptyConversationIdDropped(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	// Even with a stream registered, an empty conv id must short-circuit
	// before the stream lookup — that's the whole point of the validation.
	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			t.Fatal("Send should not be called when conversation_id is empty")
			return nil
		},
	}
	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{stream: mockStream}
	server.streamsMu.Unlock()

	fb := &pb.PlatformFeedback{
		Feedback: &pb.PlatformFeedback_Reaction{Reaction: &pb.MessageReaction{Type: pb.MessageReaction_THUMBS_UP}},
	}

	beforeDropped := testutil.ToFloat64(metrics.FeedbackDropped.WithLabelValues("empty_conversation_id"))

	err := server.HandleIncomingFeedback(context.Background(), fb)
	if err == nil {
		t.Fatal("expected error when conversation_id empty")
	}
	if got := testutil.ToFloat64(metrics.FeedbackDropped.WithLabelValues("empty_conversation_id")) - beforeDropped; got != 1 {
		t.Errorf("FeedbackDropped{empty_conversation_id}: expected +1, got +%v", got)
	}
}

func TestHandleIncomingFeedback_NoAgentStreamDropped(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	fb := &pb.PlatformFeedback{
		ConversationId: "C123-thread-1",
		Feedback: &pb.PlatformFeedback_Reaction{
			Reaction: &pb.MessageReaction{Type: pb.MessageReaction_THUMBS_DOWN},
		},
	}

	beforeDropped := testutil.ToFloat64(metrics.FeedbackDropped.WithLabelValues("no_agent"))

	err := server.HandleIncomingFeedback(context.Background(), fb)
	if err == nil {
		t.Fatal("expected error when no agent stream")
	}
	if got := testutil.ToFloat64(metrics.FeedbackDropped.WithLabelValues("no_agent")) - beforeDropped; got != 1 {
		t.Errorf("FeedbackDropped{no_agent}: expected +1, got +%v", got)
	}
}

func TestHandleIncomingFeedback_SendErrorBubbles(t *testing.T) {
	threadStore := store.NewThreadHistoryStore(100, 50, time.Hour)
	convStore := store.NewMemoryStore()
	server := NewServer(":0", threadStore, convStore, nil)

	mockStream := &captureStream{
		sendFunc: func(resp *pb.AgentResponse) error {
			return fmt.Errorf("stream broken")
		},
	}
	server.streamsMu.Lock()
	server.streams["agent-stream"] = &conversationStream{stream: mockStream}
	server.streamsMu.Unlock()

	fb := &pb.PlatformFeedback{
		ConversationId: "C123-thread-1",
		Feedback:       &pb.PlatformFeedback_Reaction{Reaction: &pb.MessageReaction{Type: pb.MessageReaction_THUMBS_UP}},
	}

	beforeDropped := testutil.ToFloat64(metrics.FeedbackDropped.WithLabelValues("send_error"))

	err := server.HandleIncomingFeedback(context.Background(), fb)
	if err == nil {
		t.Fatal("expected error when stream Send fails")
	}
	if !strings.Contains(err.Error(), "stream broken") {
		t.Errorf("expected 'stream broken' in error, got: %v", err)
	}
	if got := testutil.ToFloat64(metrics.FeedbackDropped.WithLabelValues("send_error")) - beforeDropped; got != 1 {
		t.Errorf("FeedbackDropped{send_error}: expected +1, got +%v", got)
	}
}

func TestAgentResponseTypeLabelsSteerOutcomes(t *testing.T) {
	for _, tt := range []struct {
		r    *pb.AgentResponse
		want string
	}{
		{&pb.AgentResponse{Payload: &pb.AgentResponse_SteerOutcome{SteerOutcome: &pb.SteerOutcome{}}}, "steer_outcome"},
		{&pb.AgentResponse{Payload: &pb.AgentResponse_Content{Content: &pb.ContentChunk{}}}, "content"},
		{&pb.AgentResponse{}, "unknown"},
	} {
		if got := agentResponseType(tt.r); got != tt.want {
			t.Errorf("agentResponseType(%T) = %q, want %q; a wrong label hides steering in the metrics", tt.r.Payload, got, tt.want)
		}
	}
}

func TestFeedbackKind(t *testing.T) {
	tests := []struct {
		name string
		fb   *pb.PlatformFeedback
		want string
	}{
		{"reaction", &pb.PlatformFeedback{Feedback: &pb.PlatformFeedback_Reaction{Reaction: &pb.MessageReaction{}}}, "reaction"},
		{"text", &pb.PlatformFeedback{Feedback: &pb.PlatformFeedback_Text{Text: &pb.TextFeedback{}}}, "text"},
		{"stream_control", &pb.PlatformFeedback{Feedback: &pb.PlatformFeedback_StreamControl{StreamControl: &pb.StreamControl{Action: pb.StreamControl_STOP}}}, "stream_control"},
		{"steer", &pb.PlatformFeedback{Feedback: &pb.PlatformFeedback_Steer{Steer: &pb.SteerMessage{}}}, "steer"},
		{"unwired_variant", &pb.PlatformFeedback{Feedback: &pb.PlatformFeedback_ButtonClick{ButtonClick: &pb.ButtonClick{}}}, "unknown"},
		{"unset", &pb.PlatformFeedback{}, "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := feedbackKind(tt.fb); got != tt.want {
				t.Errorf("feedbackKind: expected %q, got %q", tt.want, got)
			}
		})
	}
}

// --- captureStream mock ---

type captureStream struct {
	pb.AgentMessaging_ProcessConversationServer
	sendFunc func(*pb.AgentResponse) error
}

func (s *captureStream) Send(resp *pb.AgentResponse) error {
	if s.sendFunc != nil {
		return s.sendFunc(resp)
	}
	return nil
}

func (s *captureStream) Context() context.Context {
	return context.Background()
}
