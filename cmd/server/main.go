package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/astropods/messaging/config"
	"github.com/astropods/messaging/internal/adapter"
	"github.com/astropods/messaging/internal/adapter/mesh"
	"github.com/astropods/messaging/internal/adapter/slack"
	"github.com/astropods/messaging/internal/adapter/web"
	"github.com/astropods/messaging/internal/authz"
	"github.com/astropods/messaging/internal/cluster"
	"github.com/astropods/messaging/internal/grpc"
	"github.com/astropods/messaging/internal/internalfeedback"
	"github.com/astropods/messaging/internal/roomgrant"
	"github.com/astropods/messaging/internal/store"
	"github.com/astropods/messaging/internal/store/chatstore"
	"github.com/astropods/messaging/internal/store/files"
	"github.com/astropods/messaging/internal/version"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// parseLogLevel maps LOG_LEVEL strings to slog.Level. Unknown / empty values
// fall back to Debug (the default).
func parseLogLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "info":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelDebug
	}
}

// buildAuthorizer wires the per-deployment Authorizer used by adapters to
// gate incoming requests. Two states:
//   - ASTRO_AUTHZ_TOKEN set → real authz. The token's iss claim carries
//     astro-server's URL; no separate URL env var is needed.
//   - Empty → dev mode: AllowAll() so local development doesn't need
//     astro-server running.
//
// If the token is malformed (decode error, missing iss/sub), we fail
// closed with DenyAll() rather than silently widening access.
func buildAuthorizer(cfg config.AuthzConfig) authz.Authorizer {
	if cfg.IdentityToken == "" {
		slog.Warn("Authz disabled: ASTRO_AUTHZ_TOKEN not set (dev mode — all requests allowed)")
		return authz.AllowAll()
	}
	a, err := authz.NewAuthorizer(authz.Config{IdentityToken: cfg.IdentityToken})
	if err != nil {
		slog.Error("Failed to initialize authorizer; failing closed", "err", err)
		return authz.DenyAll()
	}
	return a
}

func buildInternalFeedbackHandler(cfg config.AuthzConfig) adapter.InternalFeedbackHandler {
	if cfg.IdentityToken == "" {
		return nil
	}
	client, err := internalfeedback.NewFromToken(cfg.IdentityToken)
	if err != nil {
		slog.Error("Failed to initialize internal feedback client; internal feedback forwarding disabled", "err", err)
		return nil
	}
	return client.Record
}

func main() {
	// Initialise the default logger at Info until config is loaded; once we
	// know LOG_LEVEL we swap in a handler with the configured level so debug
	// telemetry can be turned on without a code change.
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	slog.Info("Starting Astro Messaging Service...")
	slog.Info(version.Info())

	// Load configuration
	cfg, err := config.Load()
	if err != nil {
		slog.Error("Failed to load configuration", "err", err)
		os.Exit(1)
	}

	level := parseLogLevel(cfg.LogLevel)
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})))
	slog.Info("Log level configured", "level", level.String())

	ctx := context.Background()

	// Initialize the chat store (platform chat UI persistence). CHAT_DATABASE_URL
	// selects shared Postgres; otherwise CHAT_DB_PATH selects a local SQLite file;
	// with neither, chat persistence is disabled (local dev).
	var chatStore *chatstore.Store
	switch {
	case cfg.Chat.DatabaseURL != "":
		if cfg.Chat.PodID == "" {
			slog.Error("chat store: no pod id, set POD_NAME")
			os.Exit(1)
		}
		cs, err := chatstore.OpenPostgres(ctx, cfg.Chat.DatabaseURL)
		if err != nil {
			slog.Error("chat store: open postgres failed", "error", err)
			os.Exit(1)
		}
		cs.SetPodID(cfg.Chat.PodID)
		chatStore = cs
		slog.Info("chat store: initialized", "backend", "postgres", "schema", chatstore.PostgresSchema)
	case cfg.Chat.DBPath != "":
		cs, err := chatstore.Open(cfg.Chat.DBPath)
		if err != nil {
			slog.Error("Failed to initialize chat store", "err", err, "path", cfg.Chat.DBPath)
			os.Exit(1)
		}
		chatStore = cs
		slog.Info("Chat store initialized", "path", cfg.Chat.DBPath)
	default:
		slog.Info("Chat persistence disabled (CHAT_DB_PATH unset)")
	}
	if chatStore != nil {
		defer func() {
			if err := chatStore.Close(); err != nil {
				slog.Error("Error closing chat store", "err", err)
			}
		}()
		// A user-last conversation at startup is a turn interrupted before its reply was persisted.
		if n, err := chatStore.ReapDanglingUserTurns(ctx); err != nil {
			slog.Error("Failed to reap dangling chat turns", "err", err)
		} else if n > 0 {
			slog.Info("Finalized interrupted chat turns on startup", "count", n)
		}
	}

	// Sidecars sharing the Postgres chat store reach each other over its NOTIFY bus.
	var bus *cluster.Bus
	if chatStore != nil && chatStore.Shared() {
		bus = cluster.New(cfg.Chat.DatabaseURL, cfg.Chat.PodID)
		busCtx, cancelBus := context.WithCancel(ctx)
		defer cancelBus()
		go bus.Run(busCtx)
	}

	// Initialize conversation store
	var conversationStore store.ConversationStore
	if cfg.Chat.DatabaseURL != "" {
		contexts, err := chatStore.Contexts(ctx, time.Duration(cfg.Storage.TTL)*time.Second)
		if err != nil {
			slog.Error("conversation store: open postgres failed", "error", err)
			os.Exit(1)
		}
		conversationStore = contexts
		slog.Info("conversation store: initialized", "backend", "postgres")
	} else if cfg.Storage.Type == "redis" {
		slog.Info("Initializing Redis store", "url", cfg.Storage.RedisURL)
		redisStore, err := store.NewRedisStore(cfg.Storage.RedisURL, cfg.Storage.TTL)
		if err != nil {
			slog.Error("Failed to initialize Redis store", "err", err)
			os.Exit(1)
		}
		conversationStore = redisStore
		defer func() {
			if err := redisStore.Close(); err != nil {
				slog.Error("Error closing Redis store", "err", err)
			}
		}()
		slog.Info("Redis store initialized")
	} else {
		slog.Info("Using in-memory conversation store (data will not persist)")
		conversationStore = store.NewMemoryStore()
	}

	// Initialize thread history store
	threadStore := store.NewThreadHistoryStore(
		cfg.ThreadHistory.MaxSize,
		cfg.ThreadHistory.MaxMessages,
		time.Duration(cfg.ThreadHistory.TTL)*time.Hour,
	)
	slog.Info("Thread history store initialized",
		"max_size", cfg.ThreadHistory.MaxSize,
		"max_messages", cfg.ThreadHistory.MaxMessages,
		"ttl", cfg.ThreadHistory.TTL)

	// Initialize agent config store
	agentConfigStore := store.NewAgentConfigStore()

	// Initialize the agent files store (upload/download). Disabled when FILES_DIR
	// is unset (local dev). In deployed sidecars the dir is a subtree of the
	// agent's shared persistent volume, so files survive reschedules and are
	// visible to the agent under /data/files.
	var fileStore files.FileStore
	if cfg.Files.Dir != "" {
		switch cfg.Files.Backend {
		case "", "fs":
			fs, err := files.NewFSStore(cfg.Files.Dir)
			if err != nil {
				slog.Error("Failed to initialize file store", "err", err, "dir", cfg.Files.Dir)
				os.Exit(1)
			}
			fileStore = fs
			slog.Info("File store initialized", "dir", cfg.Files.Dir, "backend", "fs")
		default:
			slog.Error("Unknown FILES_BACKEND", "backend", cfg.Files.Backend)
			os.Exit(1)
		}
	} else {
		slog.Info("Files API disabled (FILES_DIR unset)")
	}

	// Initialize gRPC server (if enabled)
	var grpcServer *grpc.Server
	if cfg.GRPC.Enabled {
		slog.Info("Initializing gRPC server...")
		grpcServer = grpc.NewServer(cfg.GRPC.ListenAddr, threadStore, conversationStore, agentConfigStore)
		grpcServer.SetChatStore(chatStore)
		slog.Info("gRPC server initialized", "addr", cfg.GRPC.ListenAddr)
	}

	// Build the authorizer once per process and share it across adapters.
	// Adapters check Allowed() at request ingress; the cache lives inside
	// the Authorizer so all adapters share one cache for the deployment.
	authorizer := buildAuthorizer(cfg.Authz)
	internalFeedbackHandler := buildInternalFeedbackHandler(cfg.Authz)

	// Initialize adapters
	adapters := initializeAdapters(ctx, cfg, threadStore, agentConfigStore, authorizer, chatStore, fileStore, internalFeedbackHandler, bus)
	if len(adapters) == 0 && !cfg.GRPC.Enabled {
		slog.Error("No adapters enabled or configured and gRPC is disabled")
		os.Exit(1)
	}
	if len(adapters) == 0 {
		slog.Info("No platform adapters configured - running in gRPC-only mode")
	}

	// Register adapters with gRPC server
	if grpcServer != nil && len(adapters) > 0 {
		for name, adpt := range adapters {
			slog.Info("Registering adapter with gRPC server", "adapter", name)
			grpcServer.RegisterAdapter(name, adpt)
		}

		// Select the message-handler transport. Default: route to a dialed-in
		// agent over the gRPC stream (today's behavior). Opt-in (AGENT_TRANSPORT=
		// agentcore): invoke the AgentCore Runtime per turn and stream the reply
		// back through the same response-routing path.
		messageHandler := grpcServer.HandleIncomingMessage
		agentReady := grpcServer.AgentConnected
		if cfg.IsAgentCore() {
			// Pick the invoke backend from the deploy target. "aws" signs
			// InvokeAgentRuntime against the runtime ARN; any other value uses
			// local unsigned HTTP.
			ac := cfg.Runtime.AgentCore
			var invoker grpc.AgentInvoker
			if cfg.AgentCoreOnAWS() {
				if ac.ARN == "" {
					slog.Error("ASTRO_DEPLOY_TARGET=aws requires AGENT_RUNTIME_ARN")
					os.Exit(1)
				}
				inv, err := grpc.NewSigV4Invoker(ctx, ac.ARN, ac.Region, ac.Qualifier)
				if err != nil {
					slog.Error("Failed to build AgentCore SigV4 invoker", "err", err)
					os.Exit(1)
				}
				invoker = inv
			} else {
				if ac.Endpoint == "" {
					slog.Error("AGENT_TRANSPORT=agentcore requires AGENT_RUNTIME_ENDPOINT (local) or ASTRO_DEPLOY_TARGET=aws + AGENT_RUNTIME_ARN")
					os.Exit(1)
				}
				invoker = grpc.NewHTTPInvoker(ac.Endpoint)
			}
			acTransport := grpc.NewAgentCoreTransport(grpcServer, invoker)
			messageHandler = acTransport.HandleIncomingMessage
			agentReady = acTransport.AgentConnected
			slog.Info("Agent transport: AgentCore invoke-per-turn", "backend", invoker.Describe())
		}

		// Register the message handler with adapters.
		// When messages arrive from platforms, route them to the agent.
		for name, adpt := range adapters {
			slog.Info("Registering message handler for adapter", "adapter", name)
			adpt.SetMessageHandler(messageHandler)
			adpt.SetFeedbackHandler(grpcServer.HandleIncomingFeedback)

			// Wire audio forwarder for adapters that support it
			if wa, ok := adpt.(*web.WebAdapter); ok {
				wa.SetAudioForwarder(grpcServer)
				wa.SetAgentReadiness(agentReady)
				slog.Info("Registered audio forwarder for adapter", "adapter", name)
			}
		}
	}

	// Start metrics server
	if cfg.Metrics.Enabled {
		go func() {
			mux := http.NewServeMux()
			mux.Handle("/metrics", promhttp.Handler())
			srv := &http.Server{
				Addr:        cfg.Metrics.ListenAddr,
				Handler:     mux,
				ReadTimeout: 5 * time.Second,
				IdleTimeout: 60 * time.Second,
			}
			slog.Info("Starting metrics server", "addr", cfg.Metrics.ListenAddr)
			if err := srv.ListenAndServe(); err != nil {
				slog.Error("Metrics server error", "err", err)
			}
		}()
	}

	// Start gRPC server
	if grpcServer != nil {
		go func() {
			slog.Info("Starting gRPC server", "addr", cfg.GRPC.ListenAddr)
			if err := grpcServer.Start(ctx); err != nil {
				slog.Error("gRPC server error", "err", err)
			}
		}()
	}

	// Start all adapters
	if len(adapters) > 0 {
		for name, adapterInstance := range adapters {
			go func(n string, a adapter.Adapter) {
				slog.Info("Starting adapter", "adapter", n)
				if err := a.Start(ctx); err != nil {
					slog.Error("Error starting adapter", "adapter", n, "err", err)
				}
			}(name, adapterInstance)
		}
	}

	// Wait for shutdown signal
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh

	slog.Info("Shutting down gracefully...")

	// Stop gRPC server
	if grpcServer != nil {
		slog.Info("Stopping gRPC server...")
		grpcServer.Stop()
	}

	// Stop all adapters
	for name, adapterInstance := range adapters {
		slog.Info("Stopping adapter", "adapter", name)
		if err := adapterInstance.Stop(ctx); err != nil {
			slog.Error("Error stopping adapter", "adapter", name, "err", err)
		}
	}

	// Close conversation store
	if err := conversationStore.Close(); err != nil {
		slog.Error("Error closing conversation store", "err", err)
	}

	slog.Info("Shutdown complete")
}

// initializeAdapters creates and initializes adapters based on configuration
func initializeAdapters(ctx context.Context, cfg *config.Config, threadStore *store.ThreadHistoryStore, agentConfigStore *store.AgentConfigStore, authorizer authz.Authorizer, chatStore *chatstore.Store, fileStore files.FileStore, internalFeedbackHandler adapter.InternalFeedbackHandler, bus *cluster.Bus) map[string]adapter.Adapter {
	adapters := make(map[string]adapter.Adapter)

	// Initialize Slack adapter if enabled
	if cfg.Slack.Enabled {
		slog.Info("Initializing Slack adapter...")
		slackAdapter := slack.New()
		if err := slackAdapter.Initialize(ctx, cfg.Slack.Config); err != nil {
			slog.Error("Error initializing Slack adapter", "err", err)
		} else {
			slackAdapter.SetAuthorizer(authorizer)
			slackAdapter.SetInternalFeedbackHandler(internalFeedbackHandler)
			slackAdapter.SetFileStore(fileStore)
			slackAdapter.SetFileLimit(cfg.Files.MaxBytes)
			if bus != nil {
				slackAdapter.SetCluster(bus, chatStore)
			}
			adapters["slack"] = slackAdapter
			slog.Info("Slack adapter initialized")
		}
	}

	// Initialize Web adapter if enabled
	if cfg.Web.Enabled {
		slog.Info("Initializing Web adapter...")
		// In production astro-server runs the web adapter behind ALB OIDC,
		// which injects the WorkOS user ID as x-amzn-oidc-identity. Read
		// that header as the session userID. In local mode there's no
		// ingress to inject the header, so astro-server passes the
		// account owner via WEB_AUTHN_TEST_USER_ID and we synthesize a
		// fixed session for every request. Without either, the adapter
		// falls back to NoopSessionManager.
		webOpts := []web.WebAdapterOption{
			web.WithListenAddr(cfg.Web.ListenAddr),
			web.WithAllowedOrigins(cfg.Web.AllowedOrigins),
		}
		switch {
		case cfg.Web.AuthTestUserID != "":
			webOpts = append(webOpts, web.WithSessionManager(
				web.NewFixedSessionManager(web.Session{UserID: cfg.Web.AuthTestUserID}),
			))
		case cfg.Authz.IdentityToken != "":
			webOpts = append(webOpts, web.WithSessionManager(web.NewAstroServerSessionManager()))
		}
		// Back interactions with the durable SQLite store when present (otherwise
		// the adapter defaults to the in-memory store). Guarded so a nil *chatstore.Store
		// isn't wrapped into a non-nil interface.
		if chatStore != nil {
			webOpts = append(webOpts, web.WithInteractionStore(chatStore))
		}
		if cfg.Authz.IdentityToken != "" {
			if apiURL, err := roomgrant.APIURL(cfg.Authz.IdentityToken); err != nil {
				slog.Warn("[Web] room chats disabled", "err", err)
			} else {
				webOpts = append(webOpts, web.WithRoomAPIURL(apiURL))
			}
		}
		webAdapter := web.New(webOpts...)
		if err := webAdapter.Initialize(ctx, adapter.Config{}); err != nil {
			slog.Error("Error initializing Web adapter", "err", err)
		} else {
			webAdapter.SetThreadStore(threadStore)
			webAdapter.SetAgentConfigStore(agentConfigStore)
			webAdapter.SetAuthorizer(authorizer)
			webAdapter.SetChatStore(chatStore)
			webAdapter.SetFileStore(fileStore)
			webAdapter.SetFileLimit(cfg.Files.MaxBytes)
			if bus != nil {
				webAdapter.SetCluster(bus)
			}
			adapters["web"] = webAdapter
			slog.Info("Web adapter initialized")
		}
	}

	if cfg.Mesh.Enabled {
		slog.Info("Initializing Mesh adapter...")
		meshAdapter := mesh.New(mesh.Config{
			URL:   cfg.Mesh.URL,
			Token: cfg.Authz.IdentityToken,
			Name:  cfg.Mesh.Name,
			Jobs: func() []mesh.Job {
				out := make([]mesh.Job, 0, len(cfg.Mesh.Jobs))
				for _, s := range cfg.Mesh.Jobs {
					out = append(out, mesh.Job{Name: s.Name, Description: s.Description})
				}
				return out
			}(),
		})
		if err := meshAdapter.Initialize(ctx, adapter.Config{}); err != nil {
			slog.Error("Failed to initialize Mesh adapter", "err", err)
		} else {
			adapters[mesh.Platform] = meshAdapter
			slog.Info("Mesh adapter initialized", "url", cfg.Mesh.URL)
		}
	}

	return adapters
}
