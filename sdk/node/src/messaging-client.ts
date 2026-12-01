import * as grpc from '@grpc/grpc-js';
import * as protoLoader from '@grpc/proto-loader';
import { join } from 'path';
import { EventEmitter } from 'events';
import { createHash } from 'crypto';

// google.protobuf.Timestamp as deserialized by @grpc/proto-loader (default opts).
// seconds is encoded as a string because the value can exceed JS's safe-integer range.
export interface Timestamp {
  seconds: string;
  nanos: number;
}

// Import types (will be generated from proto)
export interface Message {
  id?: string;
  timestamp?: Timestamp;
  platform: string;
  platformContext?: PlatformContext;
  user: User;
  content: string;
  attachments?: Attachment[];
  conversationId: string;
  /**
   * Set when the earlier turns differ from what the agent last received, else `null`.
   * An agent with `supportsHistory` replaces its stored history with them first.
   */
  history?: ConversationHistory | null;
  /** The model the user picked in chat, one of `AgentConfig.models`. Empty when none was picked. */
  model?: string;
}

/** The turns before a message on the conversation's active branch. */
export interface ConversationHistory {
  /** Oldest first. Empty when the message has no earlier turns. */
  messages: HistoryMessage[];
  /** False when older turns were left out to bound the size. */
  isComplete: boolean;
}

/** Attachments are not carried. */
export interface HistoryMessage {
  id: string;
  role: 'user' | 'assistant';
  content: string;
}

export interface User {
  id: string;
  username?: string;
  email?: string;
  avatarUrl?: string;
  userData?: { [key: string]: string };
}

/**
 * Fine-grained source-event taxonomy. Agents can branch on this without
 * inspecting content (e.g. `EVENT_KIND_APP_MENTION` detects "@-mention"
 * even though the adapter strips the `<@bot>` token from text).
 */
export type PlatformContextEventKind =
  | 'EVENT_KIND_UNSPECIFIED'
  | 'EVENT_KIND_DM'                       // 1:1 / private chat (Slack DM, web chat session)
  | 'EVENT_KIND_APP_MENTION'              // bot was @-mentioned (channel or thread)
  | 'EVENT_KIND_THREAD_REPLY'             // reply in a channel thread, no @-mention
  | 'EVENT_KIND_OBSERVED'                 // observe-channel forward
  | 'EVENT_KIND_REACTION'
  | 'EVENT_KIND_BUTTON_CLICK'
  | 'EVENT_KIND_SLASH_COMMAND'
  | 'EVENT_KIND_ASSISTANT_THREAD_STARTED';

export interface PlatformContext {
  messageId: string;
  channelId: string;
  threadId?: string;
  channelName?: string;
  workspaceId?: string;
  platformData?: { [key: string]: string };
  /**
   * The adapter's own bot/app user ID in the source platform (e.g. Slack `U…`).
   * Adapters strip the bot's @-mention from content before forwarding; this
   * field lets the agent still detect "I was mentioned" in any path.
   */
  botUserId?: string;
  /** See PlatformContextEventKind. */
  eventKind?: PlatformContextEventKind;
  /**
   * Parent thread root timestamp when this message is a reply *inside* an
   * existing thread. Empty for top-level messages. Distinct from `threadId`,
   * which is the agent's reply target (set even for top-level messages whose
   * response should open a new thread).
   */
  threadRootId?: string;
  /**
   * Raw platform-native user ID of the sender as it appears in the source
   * event (Slack `U…`, Discord snowflake, Teams AAD oid). Adapters may
   * rewrite `Message.user.id` to a resolved cross-platform identity (e.g.
   * the Astro user ID for linked Slack users) for trace attribution; this
   * field preserves the original so consumers that need to call back into
   * the source platform (mentions, DMs, lookups) can still find the user.
   */
  userId?: string;
}

export interface Attachment {
  type: string;
  url?: string;
  filename?: string;
  mimeType?: string;
  title?: string;
  /** Bytes size, if known. */
  sizeBytes?: number;
  /** Opaque files-API key; the agent resolves the file from AGENT_FILES_DIR. */
  storageKey?: string;
}

export interface TraceContext {
  traceparent?: string;
  tracestate?: string;
}

// AgentResponse uses proto-loader's oneof flattening (oneofs: true).
// The active oneof field goes directly on the object, not nested under "payload".
export interface AgentResponse {
  conversationId: string;
  responseId?: string;
  traceContext?: TraceContext;
  // oneof payload — only one of these should be set:
  incomingMessage?: Message;
  status?: StatusUpdate;
  content?: ContentChunk;
  prompts?: SuggestedPrompts;
  threadMetadata?: ThreadMetadata;
  error?: ErrorResponse;
  contextRequest?: ThreadHistoryRequest;
  transcript?: Transcript;
  audioConfig?: AudioStreamConfig;
  audioChunk?: AudioChunk;
  feedback?: PlatformFeedback;
  renderable?: Renderable;
  steerOutcome?: SteerOutcome;
}

/** Whether a SteerMessage joined the running turn (agent → platform). */
export interface SteerOutcome {
  messageId: string;
  delivered: boolean;
  /** Why it was not delivered, for example "finished". */
  reason?: string;
}

/** A user message for the agent's running turn (platform → agent). */
export interface SteerMessage {
  messageId: string;
  content: string;
}

/**
 * Copies an external conversation into one user's private chat history as a
 * snapshot. A later edit at the source only lands if the agent saves again.
 *
 * The conversation id derives from userId and idempotencyKey, so a repeat save
 * replaces the same copy rather than appending. A copy the user deleted is never
 * recreated, which is how they stop an agent that saves on every message.
 */
/**
 * Namespace for the conversation ids SaveConversation writes to. Must stay
 * byte-identical to savedConversationNamespace in the sidecar: the two derive
 * the same id independently, and a mismatch orphans every copy.
 */
const SAVED_CONVERSATION_NAMESPACE = '8f2b0a54-6d31-4c9e-9a77-1f0c5b83e2d1';

/** UUIDv5 over `userId + NUL + idempotencyKey`, matching the sidecar. */
export function deriveSavedConversationId(
  userId: string,
  idempotencyKey: string
): string {
  const ns = Buffer.from(SAVED_CONVERSATION_NAMESPACE.replace(/-/g, ''), 'hex');
  const h = createHash('sha1')
    .update(ns)
    .update(Buffer.from(`${userId}\0${idempotencyKey}`, 'utf8'))
    .digest();
  h[6] = (h[6] & 0x0f) | 0x50;
  h[8] = (h[8] & 0x3f) | 0x80;
  const hex = h.subarray(0, 16).toString('hex');
  return [
    hex.slice(0, 8),
    hex.slice(8, 12),
    hex.slice(12, 16),
    hex.slice(16, 20),
    hex.slice(20, 32),
  ].join('-');
}

export interface SaveConversationRequest {
  /** WorkOS user id that owns the copy. Must start with `user_`. */
  userId: string;
  /** Stable per source conversation and user. */
  idempotencyKey: string;
  title?: string;
  /** Shown with the copy, e.g. "#eng-support". */
  sourceLabel?: string;
  /** Deep link back to the source. */
  sourceUrl?: string;
  messages: SavedMessage[];
  /**
   * What to do when the copy already exists. A copy the user has replied in is
   * never overwritten under SKIP: the platform will not destroy turns it did not
   * write, so choosing REPLACE there is the agent stating its intent.
   */
  onConflict?: 'SKIP' | 'REPLACE' | 'APPEND';
}

export interface RoomGrant {
  roomId: string;
  grant: string;
  expiresAt: Date;
  apiUrl: string;
}

export type SaveConversationStatus =
  | 'CREATED'
  | 'REPLACED'
  | 'APPENDED'
  | 'SKIPPED_DELETED'
  | 'SKIPPED_DIVERGED'
  | 'SKIPPED_CONFLICT';

export interface SaveConversationResponse {
  conversationId: string;
  status: SaveConversationStatus;
}

export interface SavedMessage {
  role: 'user' | 'assistant';
  /** Original sender's display name. */
  author?: string;
  content: string;
  timestamp?: Date | string;
}

// Inbound platform feedback. Mirrors astro.messaging.v1.PlatformFeedback —
// proto-loader flattens the oneof, so only one of the feedback fields below
// is populated on any given event.
//
// The non-`reaction` / non-`text` / non-`renderableResponse` / non-`steer` variants are typed
// as opaque records on purpose: SDK consumers should switch on the
// FeedbackEvent.kind string rather than read these proto shapes directly, so
// over-exposing them just adds API surface that callers shouldn't be touching.
export interface PlatformFeedback {
  conversationId: string;
  responseId?: string;
  timestamp?: Timestamp;
  traceContext?: TraceContext;
  user?: User;
  // oneof feedback — only one of these is set:
  reaction?: MessageReaction;
  text?: TextFeedback;
  renderableResponse?: RenderableResponse;
  steer?: SteerMessage;
  // Other oneof variants on the wire (stream_control, prompt_selection,
  // button_click, message_edit, message_delete). Present so the dispatch
  // code can detect kind, but intentionally untyped — consume via
  // FeedbackEvent.kind, not by reading these directly.
  streamControl?: Record<string, unknown>;
  promptSelection?: Record<string, unknown>;
  buttonClick?: Record<string, unknown>;
  messageEdit?: Record<string, unknown>;
  messageDelete?: Record<string, unknown>;
}

export interface MessageReaction {
  // Enum: UNSPECIFIED=0, THUMBS_UP=1, THUMBS_DOWN=2, CUSTOM_EMOJI=3
  type: number;
  emoji?: string;
  added?: boolean;
}

export interface TextFeedback {
  text: string;
  prompt?: string;
}

// Agent-emitted structured content the user renders and responds to.
// Mirrors astro.messaging.v1.Renderable / RenderableResponse.
export type RenderKind = 'RENDER_KIND_UNSPECIFIED' | 'RENDER_KIND_FORM';

export type RenderableAction =
  | 'RENDERABLE_ACTION_UNSPECIFIED'
  | 'RENDERABLE_ACTION_SUBMIT'
  | 'RENDERABLE_ACTION_DECLINE'
  | 'RENDERABLE_ACTION_CANCEL'
  | 'RENDERABLE_ACTION_RESPOND'
  | 'RENDERABLE_ACTION_UNSUPPORTED';

export interface Renderable {
  id: string;
  kind: RenderKind;
  message: string;
  dataSchemaJson: string;
  valueJson?: string;
  allowedActions: RenderableAction[];
  intent?: string;
}

export interface RenderableResponse {
  id: string;
  action: RenderableAction;
  contentJson?: string;
  text?: string;
}

export interface StatusUpdate {
  status: 'THINKING' | 'SEARCHING' | 'GENERATING' | 'PROCESSING' | 'ANALYZING' | 'CUSTOM';
  customMessage?: string;
  emoji?: string;
}

export interface ContentChunk {
  type: 'START' | 'DELTA' | 'END' | 'REPLACE';
  content: string;
  attachments?: any[];
  platformMessageId?: string;
  options?: any;
}

export interface SuggestedPrompts {
  prompts: Array<{
    id: string;
    title: string;
    message: string;
    description?: string;
  }>;
}

export interface ThreadMetadata {
  threadId?: string;
  title?: string;
  createNew?: boolean;
}

export interface ErrorResponse {
  code: string;
  message: string;
  details?: string;
  retryable?: boolean;
}

export interface Transcript {
  text: string;
  messageId?: string;
  language?: string;
}

export interface ThreadHistoryRequest {
  conversationId: string;
  maxMessages?: number;
  includeEdited?: boolean;
  includeDeleted?: boolean;
}

export interface ThreadHistoryResponse {
  conversationId: string;
  messages: ThreadMessage[];
  isComplete: boolean;
  fetchedAt?: Timestamp;
}

export interface ThreadMessage {
  messageId: string;
  user: User;
  content: string;
  attachments?: Attachment[];
  timestamp: Timestamp;
  wasEdited?: boolean;
  isDeleted?: boolean;
  originalContent?: string;
  editedAt?: Timestamp;
  deletedAt?: Timestamp;
  platformData?: { [key: string]: string };
}

export interface AgentToolGraphNode {
  id: string;
  name: string;
  type: string;
}

export interface AgentToolGraphEdge {
  id: string;
  source: string;
  target: string;
}

export interface AgentToolGraph {
  nodes: AgentToolGraphNode[];
  edges: AgentToolGraphEdge[];
}

export interface AgentToolConfig {
  name: string;
  title: string;
  description: string;
  type: string;
  graph?: AgentToolGraph;
}

export interface AgentConfig {
  systemPrompt: string;
  tools: AgentToolConfig[];
  /**
   * Set true when the agent consumes file attachments. The web client hides the
   * composer's upload affordance unless this is set, so an agent that never wires
   * up the files API doesn't advertise an upload that would be silently ignored.
   * Opt-in: omitting it reads as false.
   */
  supportsFiles?: boolean;
  /**
   * @deprecated Ignored. Declare mesh jobs in `astropods.yml` under
   * `agent.jobs`; the platform passes them to the sidecar.
   */
  skills?: AgentSkill[];
  /** Set true when the agent replaces its stored history with `Message.history`; enables message editing. */
  supportsHistory?: boolean;
  /** Set true when the agent answers PlatformFeedback.steer with AgentResponse.steerOutcome. */
  supportsSteering?: boolean;
  /** Models a chat user can pick from, the first being the agent's default. Two or more show a picker. */
  models?: string[];
}

export interface AgentSkill {
  name: string;
  description?: string;
}

// --- Audio types ---
//
// These types support raw audio streaming between the messaging server and agent.
// Audio flows: Client mic → WebSocket → Server → gRPC → Agent SDK (here)
//
// The agent receives audio as events on ConversationStream:
//   stream.on('audioConfig', config => { ... })  // encoding, sample rate, etc.
//   stream.on('audioChunk', chunk => { ... })     // raw audio bytes
//
// The agent can convert these into a ReadableStream for Mastra's STT:
//   const audioStream = conversation.audioAsReadable();
//   const transcript = await agent.voice.listen(audioStream, { filetype: 'webm' });

/**
 * Supported audio encoding formats. Matches the AudioEncoding protobuf enum.
 *
 * Common sources:
 * - LINEAR16: Universal PCM baseline (any platform)
 * - MULAW: Twilio / telephony (G.711 mu-law, 8kHz)
 * - WEBM_OPUS: Browser MediaRecorder default
 * - AAC: iOS native recording
 */
export type AudioEncoding =
  | 'LINEAR16'
  | 'MULAW'
  | 'OPUS'
  | 'MP3'
  | 'WEBM_OPUS'
  | 'OGG_OPUS'
  | 'FLAC'
  | 'AAC';

/**
 * Configuration sent at the start of an audio segment to describe the format.
 * Maps to the AudioStreamConfig protobuf message.
 */
export interface AudioStreamConfig {
  encoding: AudioEncoding;    // Audio codec (e.g. 'WEBM_OPUS')
  sampleRate: number;         // Hz (e.g. 48000 for browser, 8000 for Twilio)
  channels: number;           // 1 = mono (speech), 2 = stereo
  language?: string;          // BCP-47 hint for STT (e.g. 'en-US')
  conversationId: string;     // Links audio to the conversation
  source?: string;            // Origin: 'browser', 'twilio', 'mobile', etc.
  userId?: string;            // Identity of the user sending audio
}

/**
 * A chunk of raw audio bytes. Maps to the AudioChunk protobuf message.
 *
 * Chunks arrive sequentially during a segment. When done=true, the segment
 * is complete and the agent should run STT on the accumulated audio.
 */
export interface AudioChunk {
  data: Buffer | Uint8Array;  // Raw audio bytes (empty when done=true)
  sequence?: number;          // Monotonic ordering counter
  done?: boolean;             // true = end of segment, run STT now
}

/**
 * Maps an AudioEncoding to the filetype string expected by Mastra's voice.listen().
 *
 * Usage:
 *   const filetype = audioEncodingToFiletype(config.encoding);
 *   const transcript = await agent.voice.listen(audioStream, { filetype });
 */
export function audioEncodingToFiletype(encoding: AudioEncoding): string {
  const map: Record<AudioEncoding, string> = {
    LINEAR16: 'wav',
    MULAW: 'wav',
    OPUS: 'opus',
    MP3: 'mp3',
    WEBM_OPUS: 'webm',
    OGG_OPUS: 'ogg',
    FLAC: 'flac',
    AAC: 'm4a',
  };
  return map[encoding] ?? 'wav';
}

export interface ConversationRequest {
  message?: Message;
  feedback?: any;
  agentConfig?: AgentConfig;
  agentResponse?: AgentResponse;
  audioConfig?: AudioStreamConfig;
  audio?: AudioChunk;
}

export interface ReconnectOptions {
  /** Maximum number of reconnect attempts. Default: Infinity */
  maxRetries?: number;
  /** Initial delay before first retry in ms. Default: 500 */
  initialDelayMs?: number;
  /** Maximum delay between retries in ms. Default: 30_000 */
  maxDelayMs?: number;
  /** Apply full jitter to backoff delay. Default: true */
  jitter?: boolean;
  /** Maximum number of writes to queue during reconnect. Default: 1000 */
  maxBufferSize?: number;
  /** gRPC status codes that trigger a reconnect attempt. Default: UNAVAILABLE, DEADLINE_EXCEEDED, INTERNAL, RESOURCE_EXHAUSTED */
  retryableStatusCodes?: number[];
}

// gRPC status codes: DEADLINE_EXCEEDED=4, INTERNAL=13, UNAVAILABLE=14, RESOURCE_EXHAUSTED=8
const DEFAULT_RETRYABLE_STATUS_CODES = [4, 8, 13, 14];

function resolveReconnectOptions(options: ReconnectOptions): Required<ReconnectOptions> {
  return {
    maxRetries: options.maxRetries ?? Infinity,
    initialDelayMs: options.initialDelayMs ?? 500,
    maxDelayMs: options.maxDelayMs ?? 30_000,
    jitter: options.jitter ?? true,
    maxBufferSize: options.maxBufferSize ?? 1000,
    retryableStatusCodes: options.retryableStatusCodes ?? DEFAULT_RETRYABLE_STATUS_CODES,
  };
}

/**
 * MessagingClient provides a TypeScript interface to the Astro Messaging gRPC service
 */
export class MessagingClient extends EventEmitter {
  private client: any;
  private conversationStream: ConversationStream | null = null;
  private isConnected: boolean = false;

  constructor(private serverAddress: string) {
    super();
  }

  /**
   * Connect to the gRPC server
   */
  async connect(): Promise<void> {
    const protoPath = 'astro/messaging/v1/service.proto';

    const packageDefinition = protoLoader.loadSync(protoPath, {
      keepCase: false,
      longs: String,
      enums: String,
      defaults: true,
      oneofs: true,
      includeDirs: [join(__dirname, 'proto')],
    });

    const protoDescriptor = grpc.loadPackageDefinition(packageDefinition) as any;
    const AgentMessaging = protoDescriptor.astro.messaging.v1.AgentMessaging;

    this.client = new AgentMessaging(
      this.serverAddress,
      grpc.credentials.createInsecure()
    );

    this.isConnected = true;
    this.emit('connected');
  }

  /**
   * Connect with automatic retry on failure (exponential backoff).
   * Emits 'reconnecting' before each retry and 'reconnected' on success after failures.
   */
  async connectWithRetry(options: ReconnectOptions = {}): Promise<void> {
    const opts = resolveReconnectOptions(options);
    let retryCount = 0;

    while (true) {
      try {
        await this.connect();
        if (retryCount > 0) {
          this.emit('reconnected', { attempt: retryCount });
        }
        return;
      } catch (err: any) {
        if (retryCount >= opts.maxRetries) {
          throw err;
        }
        const base = Math.min(opts.initialDelayMs * Math.pow(2, retryCount), opts.maxDelayMs);
        const delayMs = opts.jitter ? base * (0.5 + Math.random() * 0.5) : base;
        this.emit('reconnecting', { attempt: retryCount + 1, reason: err, delayMs });
        await new Promise(resolve => setTimeout(resolve, delayMs));
        retryCount++;
      }
    }
  }

  /**
   * Create a bidirectional conversation stream with optional reconnect support
   */
  createConversationStream(options?: ReconnectOptions): ConversationStream {
    if (!this.isConnected) {
      throw new Error('Client not connected. Call connect() first.');
    }

    const factory = () => this.client.ProcessConversation();
    this.conversationStream = new ConversationStream(factory, options);
    return this.conversationStream;
  }

  /**
   * Process a single message (server-side streaming)
   */
  async processMessage(message: Message): Promise<MessageStream> {
    if (!this.isConnected) {
      throw new Error('Client not connected. Call connect() first.');
    }

    return new Promise((resolve, reject) => {
      const call = this.client.ProcessMessage(message);
      resolve(new MessageStream(call));
    });
  }

  /**
   * Get thread history for a conversation
   */
  async getThreadHistory(
    conversationId: string,
    maxMessages: number = 50
  ): Promise<ThreadHistoryResponse> {
    if (!this.isConnected) {
      throw new Error('Client not connected. Call connect() first.');
    }

    const request: ThreadHistoryRequest = {
      conversationId,
      maxMessages,
      includeEdited: true,
      includeDeleted: false,
    };

    return new Promise((resolve, reject) => {
      this.client.GetThreadHistory(request, (error: any, response: ThreadHistoryResponse) => {
        if (error) {
          reject(error);
        } else {
          resolve(response);
        }
      });
    });
  }

  /**
   * Get conversation metadata
   */
  async getConversationMetadata(conversationId: string): Promise<any> {
    if (!this.isConnected) {
      throw new Error('Client not connected. Call connect() first.');
    }

    const request = {
      identifier: {
        conversationId,
      },
    };

    return new Promise((resolve, reject) => {
      this.client.GetConversationMetadata(request, (error: any, response: any) => {
        if (error) {
          reject(error);
        } else {
          resolve(response);
        }
      });
    });
  }

  /**
   * Check service health
   */
  /**
   * Copy a conversation from another system into a user's chat history.
   *
   * The response status is the point of the call: the copy may have been
   * deleted, or the user may have replied in it, and only the agent can decide
   * how to react.
   */
  async saveConversation(
    request: SaveConversationRequest
  ): Promise<SaveConversationResponse> {
    if (!this.isConnected) {
      throw new Error('Client not connected. Call connect() first.');
    }

    return new Promise((resolve, reject) => {
      this.client.SaveConversation(
        request,
        (error: any, response: SaveConversationResponse) => {
          if (error) reject(error);
          else resolve(response);
        }
      );
    });
  }

  /**
   * The current scope grant for an agent mesh conversation, or null when the
   * conversation is not a mesh task or message, or its grant has expired.
   */
  async getRoomGrant(conversationId: string): Promise<RoomGrant | null> {
    if (!this.isConnected) {
      throw new Error('Client not connected. Call connect() first.');
    }

    return new Promise((resolve, reject) => {
      this.client.GetRoomGrant({ conversationId }, (error: any, response: any) => {
        if (error) {
          reject(error);
          return;
        }
        if (!response?.found) {
          resolve(null);
          return;
        }
        const seconds = Number(response.expiresAt?.seconds ?? 0);
        resolve({
          roomId: response.roomId,
          grant: response.grant,
          expiresAt: new Date(seconds * 1000),
          apiUrl: response.apiUrl,
        });
      });
    });
  }

  async healthCheck(): Promise<{ status: string }> {
    if (!this.isConnected) {
      throw new Error('Client not connected. Call connect() first.');
    }

    return new Promise((resolve, reject) => {
      this.client.HealthCheck({}, (error: any, response: any) => {
        if (error) {
          reject(error);
        } else {
          resolve(response);
        }
      });
    });
  }

  /**
   * Close the client connection
   */
  close(): void {
    if (this.conversationStream) {
      this.conversationStream.end();
    }
    if (this.client) {
      this.client.close();
    }
    this.isConnected = false;
    this.emit('disconnected');
  }
}

/**
 * ConversationStream wraps a bidirectional gRPC stream with automatic reconnection.
 *
 * Events:
 *   - 'response'     — AgentResponse received from server
 *   - 'reconnecting' — { attempt, reason, delayMs } — before each retry delay
 *   - 'reconnected'  — { attempt } — after a successful stream recreation
 *   - 'error'        — non-retryable error OR max retries exceeded
 *   - 'end'          — only on intentional close(), not on unexpected stream drop
 */
export class ConversationStream extends EventEmitter {
  private stream: any;
  private writeBuffer: ConversationRequest[] = [];
  private reconnecting = false;
  private closed = false;
  private retryCount = 0;
  private readonly opts: Required<ReconnectOptions>;

  constructor(private streamFactory: () => any, options: ReconnectOptions = {}) {
    super();
    this.opts = resolveReconnectOptions(options);
    this.stream = this.streamFactory();
    this.attachHandlers(this.stream);
  }

  private attachHandlers(stream: any): void {
    stream.on('data', (response: any) => {
      this.retryCount = 0;

      // Emit audio-specific events if present.
      // The server sends audio data through the bidi stream as AgentResponse
      // messages with audioConfig or audioChunk payloads. We emit dedicated
      // events for these so the agent can handle audio separately from text,
      // while still emitting the generic 'response' event for observability.
      if (response.audioConfig) {
        this.emit('audioConfig', response.audioConfig as AudioStreamConfig);
      } else if (response.audioChunk) {
        this.emit('audioChunk', response.audioChunk as AudioChunk);
      }

      this.emit('response', response as AgentResponse);
    });

    stream.on('error', (error: any) => {
      if (!this.closed && this.isRetryable(error)) {
        this.scheduleReconnect(error);
      } else {
        this.emit('error', error);
      }
    });

    stream.on('end', () => {
      if (!this.closed) {
        this.scheduleReconnect(new Error('Stream ended unexpectedly'));
      }
      // If closed, 'end' was already emitted by end() — do nothing
    });
  }

  private isRetryable(error: any): boolean {
    return this.opts.retryableStatusCodes.includes(error.code);
  }

  private calculateDelay(): number {
    const base = Math.min(this.opts.initialDelayMs * Math.pow(2, this.retryCount), this.opts.maxDelayMs);
    return this.opts.jitter ? base * (0.5 + Math.random() * 0.5) : base;
  }

  private scheduleReconnect(reason: Error): void {
    if (this.reconnecting || this.closed) return;
    if (this.retryCount >= this.opts.maxRetries) {
      this.emit('error', new Error(`Max reconnection attempts (${this.opts.maxRetries}) exceeded`));
      return;
    }
    const delayMs = this.calculateDelay();
    this.reconnecting = true;
    this.emit('reconnecting', { attempt: this.retryCount + 1, reason, delayMs });
    setTimeout(() => this.doReconnect(), delayMs);
  }

  private doReconnect(): void {
    if (this.closed) return;
    this.retryCount++;
    try {
      this.stream = this.streamFactory();
      this.attachHandlers(this.stream);
      this.reconnecting = false;
      this.emit('reconnected', { attempt: this.retryCount });
      this.flushBuffer();
    } catch (err: any) {
      this.reconnecting = false;
      this.scheduleReconnect(err);
    }
  }

  private flushBuffer(): void {
    const toFlush = this.writeBuffer.splice(0);
    for (const request of toFlush) {
      this.stream.write(request);
    }
  }

  private write(request: ConversationRequest): void {
    if (this.reconnecting || this.closed) {
      if (this.writeBuffer.length >= this.opts.maxBufferSize) {
        this.writeBuffer.shift(); // drop oldest
      }
      this.writeBuffer.push(request);
    } else {
      this.stream.write(request);
    }
  }

  /**
   * Send a message through the stream
   */
  sendMessage(message: Message): void {
    this.write({ message });
  }

  /**
   * Send platform feedback through the stream
   */
  sendFeedback(feedback: any): void {
    this.write({ feedback });
  }

  /**
   * Send agent configuration through the stream
   */
  sendAgentConfig(config: AgentConfig): void {
    this.write({ agentConfig: config });
  }

  /**
   * Send a typed AgentResponse through the stream
   */
  sendAgentResponse(response: AgentResponse): void {
    this.write({ agentResponse: response });
  }

  /**
   * Send a content chunk (START/DELTA/END) for a conversation
   */
  sendContentChunk(
    conversationId: string,
    chunk: ContentChunk,
    response?: Pick<AgentResponse, 'responseId' | 'traceContext'>
  ): void {
    this.sendAgentResponse({
      conversationId,
      ...response,
      content: chunk,
    });
  }

  /**
   * Send a status update for a conversation
   */
  sendStatusUpdate(
    conversationId: string,
    status: StatusUpdate,
    response?: Pick<AgentResponse, 'responseId' | 'traceContext'>
  ): void {
    this.sendAgentResponse({
      conversationId,
      ...response,
      status,
    });
  }

  /**
   * Send a transcript of the user's audio input back to the platform.
   *
   * After the agent runs STT on the audio, it calls this to send the transcribed
   * text back to the platform (web adapter). The platform uses it to replace the
   * "[audio]" placeholder message with the actual spoken text in the chat UI.
   *
   * @param conversationId - The conversation this transcript belongs to
   * @param text - The transcribed text from STT
   * @param messageId - Optional: the original "[audio]" message ID to update
   * @param language - Optional: BCP-47 language detected by STT (e.g. "en-US")
   * @param response - Optional: extra AgentResponse fields (responseId, traceContext)
   */
  sendTranscript(
    conversationId: string,
    text: string,
    messageId?: string,
    language?: string,
    response?: Pick<AgentResponse, 'responseId' | 'traceContext'>
  ): void {
    this.sendAgentResponse({
      conversationId,
      ...response,
      transcript: { text, messageId, language },
    });
  }

  // --- Audio support ---
  //
  // These methods handle sending audio data through the gRPC bidi stream.
  // Two directions:
  //   - Agent → Server (sendAudioConfig/sendAudioChunk/endAudio): used when the
  //     agent needs to forward audio upstream (less common)
  //   - Server → Agent (audioConfig/audioChunk events + audioAsReadable): the main
  //     path where the server forwards client mic audio to the agent for STT

  /**
   * Send an audio stream config through the bidi stream.
   * Must be called before sendAudioChunk() so the receiver knows the encoding.
   */
  sendAudioConfig(config: AudioStreamConfig): void {
    this.write({ audioConfig: config });
  }

  /**
   * Send a raw audio chunk through the bidi stream.
   * The chunk's sequence number should increase monotonically.
   */
  sendAudioChunk(chunk: AudioChunk): void {
    this.write({ audio: chunk });
  }

  /**
   * Signal end of the current audio segment by sending an empty chunk with done=true.
   * The receiver should process all accumulated audio (e.g. run STT).
   * After this, more audio can follow — either new config or more chunks.
   */
  endAudio(): void {
    this.write({ audio: { data: Buffer.alloc(0), done: true } });
  }

  /**
   * Converts incoming audioChunk events into a Web Streams API ReadableStream.
   *
   * This is the primary integration point with Mastra's voice system. The agent
   * listens for the 'audioConfig' event to know the format, then calls this
   * method to get a stream it can pass directly to voice.listen():
   *
   * ```typescript
   * conversation.on('audioConfig', async (config) => {
   *   const audioStream = conversation.audioAsReadable();
   *   const filetype = audioEncodingToFiletype(config.encoding);
   *   const transcript = await agent.voice.listen(audioStream, { filetype });
   *   // ... process transcript
   * });
   * ```
   *
   * The ReadableStream:
   * - Yields Uint8Array chunks as audioChunk events arrive
   * - Closes when an AudioChunk with done=true arrives (end of segment)
   * - Closes when the ConversationStream emits 'end' (intentional close)
   * - Errors when the ConversationStream emits 'error'
   * - Properly cleans up all event listeners on close, error, or cancel
   *
   * @returns A ReadableStream<Uint8Array> suitable for Mastra voice.listen()
   */
  audioAsReadable(): ReadableStream<Uint8Array> {
    // Centralized cleanup to prevent listener leaks. Called on:
    // - done=true chunk (normal completion)
    // - stream 'end' event (intentional close)
    // - stream 'error' event
    // - ReadableStream cancel() (consumer gave up, e.g. reader.cancel())
    const cleanup = () => {
      this.removeListener('audioChunk', onChunk);
      this.removeListener('end', onEnd);
      this.removeListener('error', onError);
    };

    const onChunk = (chunk: AudioChunk) => {
      if (chunk.done) {
        cleanup();
        try { controller.close(); } catch {}
      } else {
        controller.enqueue(new Uint8Array(chunk.data));
      }
    };

    const onEnd = () => {
      cleanup();
      try { controller.close(); } catch {}
    };

    const onError = (err: Error) => {
      cleanup();
      try { controller.error(err); } catch {}
    };

    let controller: ReadableStreamDefaultController<Uint8Array>;

    return new ReadableStream({
      start: (ctrl) => {
        controller = ctrl;
        this.on('audioChunk', onChunk);
        this.once('end', onEnd);
        this.once('error', onError);
      },
      cancel: () => {
        // Consumer cancelled (e.g. reader.cancel()) — remove all listeners
        // to prevent memory leaks
        cleanup();
      },
    });
  }

  /**
   * End the stream intentionally. Emits 'end' and prevents any further reconnects.
   */
  end(): void {
    this.closed = true;
    this.writeBuffer = [];
    this.stream.end();
    this.emit('end');
  }
}

/**
 * MessageStream wraps a server-side streaming response
 */
export class MessageStream extends EventEmitter {
  constructor(private call: any) {
    super();

    this.call.on('data', (response: AgentResponse) => {
      this.emit('response', response);
    });

    this.call.on('end', () => {
      this.emit('end');
    });

    this.call.on('error', (error: Error) => {
      this.emit('error', error);
    });
  }
}

/**
 * Helper functions for creating common message types
 */
export const Helpers = {
  createMessage(
    conversationId: string,
    userId: string,
    username: string,
    content: string
  ): Message {
    return {
      conversationId,
      user: {
        id: userId,
        username,
      },
      content,
      platform: 'slack',
    };
  },

  createStatusResponse(
    conversationId: string,
    status: StatusUpdate['status'],
    message?: string
  ): AgentResponse {
    return {
      conversationId,
      status: {
        status,
        customMessage: message,
      },
    };
  },

  createContentResponse(conversationId: string, content: string, final: boolean = true): AgentResponse {
    return {
      conversationId,
      content: {
        type: final ? 'END' : 'START',
        content,
      },
    };
  },

  createSuggestedPromptsResponse(
    conversationId: string,
    prompts: Array<{ title: string; message: string }>
  ): AgentResponse {
    return {
      conversationId,
      prompts: {
        prompts: prompts.map((p, i) => ({
          id: `prompt_${i}`,
          title: p.title,
          message: p.message,
        })),
      },
    };
  },

  createErrorResponse(
    conversationId: string,
    code: string,
    message: string
  ): AgentResponse {
    return {
      conversationId,
      error: {
        code,
        message,
      },
    };
  },
};
