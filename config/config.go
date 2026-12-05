package config

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/astropods/messaging/internal/adapter"
	"github.com/astropods/messaging/internal/store/files"
)

// Config holds the overall messaging service configuration
type Config struct {
	// gRPC Server configuration
	GRPC GRPCConfig

	// Slack configuration
	Slack SlackConfig

	// Web configuration
	Web WebConfig

	// Agent mesh configuration
	Mesh MeshConfig

	// Storage configuration
	Storage StorageConfig

	// Thread history configuration
	ThreadHistory ThreadHistoryConfig

	// Metrics configuration
	Metrics MetricsConfig

	// Authorization (per-deployment grants enforced via callback to astro-server)
	Authz AuthzConfig

	// Chat persistence (deployment-local SQLite for the platform chat UI)
	Chat ChatConfig

	// Files (deployment-local file upload/download on the shared volume)
	Files FilesConfig

	// Runtime selects the agent transport (default gRPC dial-in, opt-in
	// AgentCore invoke-per-turn) and holds any per-runtime settings.
	Runtime RuntimeConfig

	// Logging
	LogLevel string
}

// FilesConfig holds the agent files API configuration.
type FilesConfig struct {
	// Dir is the directory the files API reads/writes. Empty disables the
	// feature (e.g. local dev). In deployed sidecars astro-server points this at
	// a subtree of the agent's shared persistent volume, so files survive pod
	// reschedules and are visible to the agent under /data/files.
	Dir string
	// Backend selects the storage implementation: "fs" (default) uses Dir; "s3"
	// is reserved for a future presigned-object implementation.
	Backend string
	// MaxBytes caps one file in either direction; files.NoFileLimit turns it off.
	MaxBytes int64
}

// Agent transports select how the messaging sidecar reaches the agent. A new
// runtime adds a constant here and its own settings section on RuntimeConfig.
const (
	TransportGRPC      = "grpc"      // dial in to the agent's gRPC stream
	TransportAgentCore = "agentcore" // invoke the agent's runtime once per turn
)

// RuntimeConfig selects the agent transport and carries per-runtime settings.
// The zero value is the default gRPC dial-in; each non-default transport reads
// its own section.
type RuntimeConfig struct {
	// Transport is the selected transport (AGENT_TRANSPORT). Empty or "grpc"
	// dials in over gRPC; "agentcore" invokes the runtime once per turn.
	Transport string

	// AgentCore is read when Transport is "agentcore".
	AgentCore AgentCoreRuntime
}

// AgentCoreRuntime holds the settings for the AWS Bedrock AgentCore transport.
type AgentCoreRuntime struct {
	// Backend selects the invoke path (ASTRO_DEPLOY_TARGET). "aws" signs
	// InvokeAgentRuntime against ARN; any other value POSTs to Endpoint unsigned
	// for local dev.
	Backend string
	// ARN is the runtime invoked when Backend is "aws" (AGENT_RUNTIME_ARN). Deploy
	// tooling creates the runtime and sets this; messaging never derives it.
	ARN string
	// Endpoint is the runtime base URL whose /invocations is POSTed when Backend
	// is not "aws" (AGENT_RUNTIME_ENDPOINT).
	Endpoint string
	// Region is the AWS region for the invoke call (AWS_REGION); empty falls back
	// to the AWS SDK's own resolution.
	Region string
	// Qualifier optionally pins a runtime endpoint version (AGENT_RUNTIME_QUALIFIER).
	Qualifier string
}

// IsAgentCore reports whether the AgentCore invoke-per-turn transport is selected.
func (c *Config) IsAgentCore() bool {
	return strings.EqualFold(c.Runtime.Transport, TransportAgentCore)
}

// AgentCoreOnAWS reports whether AgentCore uses the signed AWS invoke backend;
// otherwise it uses the local unsigned HTTP backend.
func (c *Config) AgentCoreOnAWS() bool {
	return strings.EqualFold(c.Runtime.AgentCore.Backend, "aws")
}

// ChatConfig holds deployment-local chat persistence configuration.
type ChatConfig struct {
	// DBPath is the SQLite database path for chat persistence. Empty disables
	// chat persistence entirely (e.g. local dev). In deployed sidecars this
	// points at a file on the agent's default persistent disk (e.g.
	// /data/chat.db), so chat history survives pod reschedules.
	DBPath string
	// DatabaseURL is a Postgres URL shared by every sidecar replica. When set it
	// wins over DBPath and STORAGE_TYPE: chat and conversation contexts both use it.
	DatabaseURL string
	// PodID names this sidecar to the others sharing DatabaseURL: POD_NAME, else the hostname.
	PodID string
}

// AuthzConfig holds the configuration the messaging container uses to call
// astro-server's /deployments/authorize endpoint.
//
// Only the token is needed — astro-server's base URL travels inside the
// token's standard `iss` claim, so URL discovery and authentication share
// one source of truth.
type AuthzConfig struct {
	// IdentityToken is the raw HS256 JWT from ASTRO_AUTHZ_TOKEN. Empty
	// disables authz entirely (dev mode — every request allowed).
	IdentityToken string
}

// MetricsConfig holds Prometheus metrics server configuration
type MetricsConfig struct {
	Enabled    bool
	ListenAddr string
}

// GRPCConfig holds gRPC server configuration
type GRPCConfig struct {
	Enabled    bool
	ListenAddr string
	MaxStreams int
}

// ThreadHistoryConfig holds thread history store configuration
type ThreadHistoryConfig struct {
	MaxSize     int // Max number of threads to store
	MaxMessages int // Max messages per thread
	TTL         int // TTL in hours
}

// SlackCredentials holds secret tokens parsed from individual env vars.
type SlackCredentials struct {
	BotToken string
	AppToken string
}

// SlackAdapterConfig holds behavioral settings parsed from the SLACK_CONFIG JSON env var.
type SlackAdapterConfig struct {
	ActionableReactions []string `json:"actionable_reactions,omitempty"`
	SocketMode          *bool    `json:"socket_mode,omitempty"`
	AutoThread          *bool    `json:"auto_thread,omitempty"`
	AllowedChannelIDs   []string `json:"allowed_channel_ids,omitempty"`
	AllowedUserIDs      []string `json:"allowed_user_ids,omitempty"`
	// ObserveChannelIDs lists channel IDs where top-level (non-mention) messages
	// are forwarded to the agent instead of being dropped.
	ObserveChannelIDs []string `json:"observe_channel_ids,omitempty"`
	// MentionUserIDs lists user IDs whose mention forwards a top-level message
	// from any channel the bot is in, as if the channel were observed.
	MentionUserIDs []string `json:"mention_user_ids,omitempty"`
	// ObserveBotIDs lists bot ids (B…) or bot user ids (U…) whose top-level
	// messages in an observe channel are forwarded instead of being dropped.
	ObserveBotIDs []string `json:"observe_bot_ids,omitempty"`
	// JoinObservedChannels makes the adapter join every public channel in
	// ObserveChannelIDs at startup. Off by default.
	JoinObservedChannels *bool `json:"join_observed_channels,omitempty"`
}

// SlackConfig holds Slack-specific configuration
type SlackConfig struct {
	Enabled       bool
	Credentials   SlackCredentials
	AdapterConfig SlackAdapterConfig
	Config        adapter.Config
}

// WebConfig holds web adapter configuration
type WebConfig struct {
	Enabled        bool
	ListenAddr     string
	AllowedOrigins []string
	// AuthTestUserID, when set, makes the web adapter treat every request as
	// coming from this user. Used in local-mode deployments where no ingress
	// is in front of messaging to inject the OIDC identity header.
	AuthTestUserID string
}

// MeshConfig holds agent mesh (AMP) adapter configuration. The adapter logs in
// with Authz.IdentityToken, the deployment's ASTRO_AUTHZ_TOKEN.
type MeshConfig struct {
	Enabled bool
	URL     string
	Name    string
	Jobs    []MeshJob
}

type MeshJob struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// StorageConfig holds storage configuration
type StorageConfig struct {
	Type     string // "redis" or "memory"
	RedisURL string
	TTL      int // TTL in seconds (default: 7 days)
}

// Load loads configuration from environment variables
func Load() (*Config, error) {
	cfg := &Config{
		LogLevel: getEnv("LOG_LEVEL", "debug"),
	}

	// gRPC configuration
	cfg.GRPC = GRPCConfig{
		Enabled:    getEnvBool("GRPC_ENABLED", true),
		ListenAddr: getEnv("GRPC_LISTEN_ADDR", ":9090"),
		MaxStreams: getEnvInt("GRPC_MAX_STREAMS", 100),
	}

	// Thread history configuration
	cfg.ThreadHistory = ThreadHistoryConfig{
		MaxSize:     getEnvInt("THREAD_HISTORY_MAX_SIZE", 1000),
		MaxMessages: getEnvInt("THREAD_HISTORY_MAX_MESSAGES", 50),
		TTL:         getEnvInt("THREAD_HISTORY_TTL_HOURS", 24),
	}

	// Slack configuration: credentials from individual env vars, behavioral
	// settings from SLACK_CONFIG JSON. Defaults match the previous hardcoded values.
	cfg.Slack.Enabled = getEnvBool("SLACK_ENABLED", false)
	cfg.Slack.Credentials = SlackCredentials{
		BotToken: getEnv("SLACK_BOT_TOKEN", ""),
		AppToken: getEnv("SLACK_APP_TOKEN", ""),
	}

	cfg.Slack.AdapterConfig = SlackAdapterConfig{
		SocketMode: boolPtr(true),
		AutoThread: boolPtr(true),
	}
	if raw := os.Getenv("SLACK_CONFIG"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg.Slack.AdapterConfig); err != nil {
			return nil, fmt.Errorf("failed to parse SLACK_CONFIG JSON: %w", err)
		}
		if cfg.Slack.AdapterConfig.SocketMode == nil {
			cfg.Slack.AdapterConfig.SocketMode = boolPtr(true)
		}
		if cfg.Slack.AdapterConfig.AutoThread == nil {
			cfg.Slack.AdapterConfig.AutoThread = boolPtr(true)
		}
	}
	if len(cfg.Slack.AdapterConfig.ActionableReactions) == 0 {
		cfg.Slack.AdapterConfig.ActionableReactions = getEnvList("SLACK_ACTIONABLE_REACTIONS", nil)
	}
	if len(cfg.Slack.AdapterConfig.AllowedChannelIDs) == 0 {
		cfg.Slack.AdapterConfig.AllowedChannelIDs = getEnvList("SLACK_ALLOWED_CHANNEL_IDS", []string{})
	}
	if len(cfg.Slack.AdapterConfig.AllowedUserIDs) == 0 {
		cfg.Slack.AdapterConfig.AllowedUserIDs = getEnvList("SLACK_ALLOWED_USER_IDS", []string{})
	}

	socketMode := derefBool(cfg.Slack.AdapterConfig.SocketMode, true)
	autoThread := derefBool(cfg.Slack.AdapterConfig.AutoThread, true)

	if cfg.Slack.Enabled {
		if cfg.Slack.Credentials.BotToken == "" {
			return nil, fmt.Errorf("SLACK_BOT_TOKEN is required when Slack is enabled")
		}
		if socketMode && cfg.Slack.Credentials.AppToken == "" {
			return nil, fmt.Errorf("SLACK_APP_TOKEN is required for Socket Mode")
		}
	}

	cfg.Slack.Config = adapter.Config{
		BotToken:            cfg.Slack.Credentials.BotToken,
		AppToken:            cfg.Slack.Credentials.AppToken,
		SocketMode:          socketMode,
		AutoThread:          autoThread,
		DevMode:             getEnvBool("DEV", false),
		AgentID:             strings.TrimSpace(os.Getenv("ASTRO_AGENT_ID")),
		ActionableReactions: cfg.Slack.AdapterConfig.ActionableReactions,
		AllowedChannelIDs:   cfg.Slack.AdapterConfig.AllowedChannelIDs,
		AllowedUserIDs:      cfg.Slack.AdapterConfig.AllowedUserIDs,
		ObserveChannelIDs:   cfg.Slack.AdapterConfig.ObserveChannelIDs,
		MentionUserIDs:      cfg.Slack.AdapterConfig.MentionUserIDs,
		ObserveBotIDs:       cfg.Slack.AdapterConfig.ObserveBotIDs,
		JoinObservedChannels: cfg.Slack.AdapterConfig.JoinObservedChannels != nil &&
			*cfg.Slack.AdapterConfig.JoinObservedChannels,
		RateLimit: adapter.RateLimitConfig{
			RequestsPerSecond: getEnvFloat("SLACK_RATE_LIMIT_RPS", 3.0),
			BurstSize:         getEnvInt("SLACK_RATE_LIMIT_BURST", 10),
		},
	}

	// Web configuration
	cfg.Web = WebConfig{
		Enabled:        getEnvBool("WEB_ENABLED", false),
		ListenAddr:     getEnv("WEB_LISTEN_ADDR", ":8080"),
		AllowedOrigins: getEnvList("WEB_ALLOWED_ORIGINS", []string{"*"}),
		AuthTestUserID: getEnv("WEB_AUTHN_TEST_USER_ID", ""),
	}

	cfg.Mesh = MeshConfig{
		Enabled: getEnvBool("MESH_ENABLED", false),
		URL:     getEnv("ASTRO_MESH_URL", ""),
		Name:    getEnv("MESH_NAME", ""),
		Jobs:    getEnvMeshJobs("MESH_JOBS"),
	}

	// Metrics configuration
	cfg.Metrics = MetricsConfig{
		Enabled:    getEnvBool("METRICS_ENABLED", true),
		ListenAddr: getEnv("METRICS_LISTEN_ADDR", ":9091"),
	}

	// Storage configuration
	cfg.Storage = StorageConfig{
		Type:     getEnv("STORAGE_TYPE", "redis"),
		RedisURL: getEnv("REDIS_URL", "redis://localhost:6379"),
		TTL:      getEnvInt("STORAGE_TTL", 604800), // 7 days default
	}

	// Authorization configuration. The token is wired in by astro-server's
	// K8s spec applier; an empty value means we're running outside that
	// wiring (local dev) and skip the check.
	cfg.Authz = AuthzConfig{
		IdentityToken: os.Getenv("ASTRO_AUTHZ_TOKEN"),
	}

	// Chat persistence: astro-server points this at a file on the agent's
	// shared persistent disk in deployed sidecars (durable across reschedules);
	// unset locally, which disables persistence.
	cfg.Chat = ChatConfig{
		DBPath:      getEnv("CHAT_DB_PATH", ""),
		DatabaseURL: os.Getenv("CHAT_DATABASE_URL"),
		PodID:       getEnv("POD_NAME", hostname()),
	}

	// Files: astro-server points FILES_DIR at a subtree of the agent's shared
	// persistent volume in deployed sidecars; unset locally, which disables the
	// files API.
	cfg.Files = FilesConfig{
		Dir:      getEnv("FILES_DIR", ""),
		Backend:  getEnv("FILES_BACKEND", "fs"),
		MaxBytes: filesMaxBytes(os.Getenv("FILES_MAX_MB")),
	}

	// Agent transport (opt-in). Empty AGENT_TRANSPORT keeps the default gRPC
	// dial-in; "agentcore" invokes the runtime per turn.
	cfg.Runtime = RuntimeConfig{
		Transport: strings.TrimSpace(os.Getenv("AGENT_TRANSPORT")),
		AgentCore: AgentCoreRuntime{
			Backend:   strings.TrimSpace(os.Getenv("ASTRO_DEPLOY_TARGET")),
			ARN:       strings.TrimSpace(os.Getenv("AGENT_RUNTIME_ARN")),
			Endpoint:  strings.TrimSpace(os.Getenv("AGENT_RUNTIME_ENDPOINT")),
			Region:    strings.TrimSpace(os.Getenv("AWS_REGION")),
			Qualifier: strings.TrimSpace(os.Getenv("AGENT_RUNTIME_QUALIFIER")),
		},
	}

	return cfg, nil
}

// Helper functions

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func getEnvBool(key string, defaultValue bool) bool {
	if value := os.Getenv(key); value != "" {
		b, err := strconv.ParseBool(value)
		if err == nil {
			return b
		}
	}
	return defaultValue
}

func getEnvInt(key string, defaultValue int) int {
	if value := os.Getenv(key); value != "" {
		i, err := strconv.Atoi(value)
		if err == nil {
			return i
		}
	}
	return defaultValue
}

func getEnvMeshJobs(key string) []MeshJob {
	value := os.Getenv(key)
	if value == "" {
		return nil
	}
	var jobs []MeshJob
	if err := json.Unmarshal([]byte(value), &jobs); err != nil {
		slog.Warn("ignoring MESH_JOBS that is not a JSON list of jobs", "err", err)
		return nil
	}
	return jobs
}

func getEnvList(key string, defaultValue []string) []string {
	if value := os.Getenv(key); value != "" {
		parts := strings.Split(value, ",")
		result := make([]string, 0, len(parts))
		for _, p := range parts {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				result = append(result, trimmed)
			}
		}
		if len(result) > 0 {
			return result
		}
	}
	return defaultValue
}

func getEnvFloat(key string, defaultValue float64) float64 {
	if value := os.Getenv(key); value != "" {
		f, err := strconv.ParseFloat(value, 64)
		if err == nil {
			return f
		}
	}
	return defaultValue
}

func boolPtr(v bool) *bool { return &v }

func derefBool(p *bool, fallback bool) bool {
	if p != nil {
		return *p
	}
	return fallback
}

func filesMaxBytes(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return files.DefaultMaxFileBytes
	}
	mb, err := strconv.ParseInt(raw, 10, 64)
	switch {
	case err != nil || mb < 0:
		slog.Warn("config: FILES_MAX_MB is not a whole number of MiB, using the default", "value", raw)
		return files.DefaultMaxFileBytes
	case mb == 0 || mb > math.MaxInt64>>20:
		return files.NoFileLimit
	}
	return mb << 20
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return h
}
