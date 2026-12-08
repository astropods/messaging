package adapter

import (
	"context"
	"errors"
	"strings"

	"github.com/astropods/messaging/internal/store"
	pb "github.com/astropods/messaging/pkg/gen/astro/messaging/v1"
)

// ErrNoAgentStream is returned when a message cannot be delivered because
// no agent has connected to the gRPC stream. Adapters should log this
// rather than surfacing it to end users.
var ErrNoAgentStream = errors.New("no active agent stream available")

// ErrMessageTooLarge means a message exceeded the agent stream's frame limit; the stream stays open.
var ErrMessageTooLarge = errors.New("message is too large to send to the agent")

// ErrAgentUnreachable is returned when the agent runtime refused or rejected an
// invocation.
var ErrAgentUnreachable = errors.New("agent runtime unreachable")

// StagedImage returns a staged image file's IMAGE twin, which has no url: the agent reads its bytes by storage_key.
func StagedImage(file *pb.Attachment) *pb.Attachment {
	if file.GetStorageKey() == "" || !strings.HasPrefix(file.GetMimeType(), "image/") {
		return nil
	}
	return &pb.Attachment{
		Type:       pb.Attachment_IMAGE,
		Filename:   file.GetFilename(),
		MimeType:   file.GetMimeType(),
		SizeBytes:  file.GetSizeBytes(),
		StorageKey: file.GetStorageKey(),
	}
}

// AgentStreamID is the registration key for the single shared agent stream —
// one stream that serves every conversation, used by the web/sidecar deployment.
// Agents may instead register a stream per conversation under the conversation's
// own id (see the gRPC server's stream lookup). On disconnect this distinguishes
// "the shared stream that owns every in-flight turn ended" from "one
// conversation's stream ended".
const AgentStreamID = "agent-stream"

// AgentReadiness reports whether an agent has registered its stream.
type AgentReadiness func() bool

// Adapter is the interface that all platform adapters must implement
type Adapter interface {
	// Lifecycle
	Initialize(ctx context.Context, config Config) error
	Start(ctx context.Context) error
	Stop(ctx context.Context) error

	// Identity & health
	GetPlatformName() string
	IsHealthy(ctx context.Context) bool
	Capabilities() AdapterCapabilities

	// Message handling (platform → agent)
	SetMessageHandler(handler MessageHandler)

	// Feedback handling (platform → agent). Adapters that surface platform-
	// native feedback widgets (Slack thumbs/comment, Teams reactions, etc.)
	// emit PlatformFeedback events through this handler so agents can route
	// them to whatever sink they choose (logging, Airtable, eval pipelines).
	// Adapters without feedback UI may ignore this.
	SetFeedbackHandler(handler FeedbackHandler)

	// Response handling (agent → platform)
	HandleAgentResponse(ctx context.Context, response *pb.AgentResponse) error

	// Thread history
	HydrateThread(ctx context.Context, conversationID string, store *store.ThreadHistoryStore) error
}

// AgentDisconnectHandler is implemented by adapters that stream turns and must
// finalize them when the agent's gRPC stream ends, so clients get a terminal
// event instead of hanging. Optional (Slack, etc. don't implement it).
//
// conversationID is the ended stream's registration key: a specific conversation
// for a per-conversation stream (finalize only that turn), or AgentStreamID for
// the shared single-agent stream (finalize every in-flight turn it owned).
type AgentDisconnectHandler interface {
	HandleAgentDisconnect(ctx context.Context, conversationID string)
}

// MessageHandler is called when a message is received from the platform.
// It should forward the message to the gRPC server which sends it to the agent.
type MessageHandler func(ctx context.Context, msg *pb.Message) error

// FeedbackHandler is called when a feedback event is received from the platform
// (thumbs up/down, free-form comment, prompt selection, etc.). The handler
// forwards the event to the gRPC server which sends it to the agent.
type FeedbackHandler func(ctx context.Context, fb *pb.PlatformFeedback) error

// InternalFeedbackHandler is called for platform feedback that includes trace
// context and needs to be forwarded for internal use. It is separate from
// FeedbackHandler so agent callbacks keep their existing delivery path.
type InternalFeedbackHandler func(ctx context.Context, fb *pb.PlatformFeedback) error

// AudioForwarder streams audio data to the agent via the gRPC bidirectional stream.
//
// This interface decouples the WebSocket audio ingestion (web adapter) from the
// gRPC transport layer. The web adapter calls these methods as audio arrives;
// the gRPC server implements them by wrapping the data in AgentResponse protos
// and sending them on the active agent stream.
//
// Data flow:
//
//	WebSocket (audio.go) → AudioForwarder → gRPC stream → Agent SDK (Node)
//
// The agent SDK receives these as 'audioConfig' and 'audioChunk' events on
// the ConversationStream, and can pipe them to Mastra's voice.listen().
type AudioForwarder interface {
	// SendAudioConfig sends the audio format configuration at the start of a segment.
	// Must be called before SendAudioChunk so the agent knows how to decode the bytes.
	SendAudioConfig(conversationID string, config *pb.AudioStreamConfig) error

	// SendAudioChunk sends a chunk of raw audio bytes to the agent.
	// sequence is a monotonically increasing counter for ordering.
	// done=true signals end of the current audio segment (agent should run STT).
	SendAudioChunk(conversationID string, data []byte, sequence int64, done bool) error
}

// Config holds adapter configuration
type Config struct {
	BotToken   string
	AppToken   string // For Slack Socket Mode
	SocketMode bool
	WebhookURL string
	AutoThread bool
	DevMode    bool // When true, messages include a "sent from dev" context
	// AgentID is the value of ASTRO_AGENT_ID at startup. When non-empty it is
	// rendered in the Slack message footer so users know which agent replied.
	AgentID             string
	RateLimit           RateLimitConfig
	ActionableReactions []string // Emoji names forwarded to the agent; empty means no reactions
	AllowedChannelIDs   []string // Channel IDs that may use the app (empty = allow all)
	AllowedUserIDs      []string // User IDs that may use the app (empty = allow all)

	// ObserveChannelIDs lists channel IDs where top-level (non-mention) messages
	// are forwarded to the agent instead of being dropped. A message that already
	// mentions the bot user is delivered via app_mention only (not duplicated).
	ObserveChannelIDs []string

	// MentionUserIDs lists user IDs whose <@mention> forwards a top-level
	// message from any channel the bot is in, as an observed message.
	MentionUserIDs []string

	// ObserveBotIDs lists bot ids (B…) or bot user ids (U…) whose top-level
	// messages in an observe channel are forwarded. The adapter's own bot is
	// never forwarded.
	ObserveBotIDs []string

	// JoinObservedChannels makes the adapter join every public channel in
	// ObserveChannelIDs at startup.
	JoinObservedChannels bool
}

// RateLimitConfig configures rate limiting
type RateLimitConfig struct {
	RequestsPerSecond float64
	BurstSize         int
}
