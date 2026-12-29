import type { Message, MessagingClient, PlatformContext, RoomGrant } from './messaging-client';

export interface RoomDocument {
  id: string;
  name: string;
  content_type: string;
  size_bytes: number;
  created_at: string;
}

export interface RoomTask {
  id: string;
  title: string;
  status: string;
  [field: string]: unknown;
}

export class RoomError extends Error {
  constructor(readonly status: number, message: string, readonly code?: string) {
    super(message);
  }
}

/** End users' text. Put it in a prompt only through `fenced()`. */
export class UntrustedText {
  constructor(readonly value: unknown) {}

  /**
   * The content inside `<untrusted_trace_content>` tags, with any closing tag in it escaped.
   * `maxChars` caps the content and marks the cut inside the block.
   */
  fenced({ maxChars }: { maxChars?: number } = {}): string {
    let text = typeof this.value === 'string' ? this.value : JSON.stringify(this.value ?? null);
    if (maxChars !== undefined && text.length > maxChars) {
      const chars = Array.from(text);
      if (chars.length > maxChars) {
        text = `${chars.slice(0, maxChars).join('')}\n[truncated: showing ${maxChars} of ${chars.length} characters]`;
      }
    }
    return `<untrusted_trace_content>\n${text.replace(/<(\/untrusted_trace_content)/gi, '<\\$1')}\n</untrusted_trace_content>`;
  }
}

const UNTRUSTED_PATHS = {
  evalMatches: ['traces.*.value'],
  trace: [
    'trace.name',
    'trace.input',
    'trace.output',
    'trace.metadata',
    'trace.user_id',
    'trace.session_id',
    'observations.*.name',
    'observations.*.status_message',
    'scores.*.comment',
    'scores.*.string_value',
  ],
  observation: ['name', 'input', 'output', 'metadata', 'status_message'],
  evaluation: ['evaluation.run.evaluators.*.value', 'evaluation.run.evaluators.*.explanation', 'evaluation.human_review.outputs.*.value'],
};

function wrapUntrusted<T>(body: unknown, paths: string[]): T {
  for (const path of paths) wrapAt(body, path.split('.'));
  return body as T;
}

function wrapAt(node: unknown, [key, ...rest]: string[]): void {
  if (node === null || typeof node !== 'object') return;
  if (key === '*') {
    if (Array.isArray(node)) for (const item of node) wrapAt(item, rest);
    return;
  }
  const record = node as Record<string, unknown>;
  if (!(key in record)) return;
  const value = record[key];
  if (rest.length) wrapAt(value, rest);
  else if (value !== null && typeof value !== 'number' && typeof value !== 'boolean') record[key] = new UntrustedText(value);
}

/** A field that can hold end users' text: `UntrustedText` unless the server sent a number, boolean, or null. */
export type UntrustedValue = UntrustedText | number | boolean | null;

export type ObservationType = 'span' | 'generation' | 'event' | (string & {});
export type ObservationLevel = 'debug' | 'default' | 'warning' | 'error' | (string & {});

/** A span in a trace's tree, without input, output, or metadata. */
export interface TraceObservation {
  id: string;
  parent_id: string;
  type: ObservationType;
  level: ObservationLevel;
  name: UntrustedText;
  status_message: UntrustedText;
  [field: string]: unknown;
}

export interface Observation extends TraceObservation {
  input?: UntrustedText;
  output?: UntrustedText;
  metadata?: UntrustedText;
}

export interface EvalMatchesParams {
  evaluator: string;
  /** RFC 3339, included. */
  startAt: string;
  /** RFC 3339, excluded. At most 30 days after `startAt`. */
  endAt: string;
  /** Defaults to the agent's active set. */
  evaluationSet?: string;
  /** Sent JSON-encoded. Omit to match every value. */
  value?: unknown;
  minConfidence?: number;
  limit?: number;
}

export interface EvalMatches {
  traces: EvalMatch[];
  /** More traces matched than `limit`: raise it (max 100) or narrow the window. */
  truncated: boolean;
}

export interface EvalMatch {
  trace_id: string;
  trace_timestamp: string;
  value: UntrustedValue;
  /** Null for a review. */
  confidence: number | null;
  source: 'run' | 'review';
  /** Null for a review. */
  evaluation_run_id: string | null;
  /** Null for a run. */
  human_review_id: string | null;
}

export interface TraceDetail {
  trace: {
    trace_id: string;
    name?: UntrustedText;
    input?: UntrustedText | null;
    output?: UntrustedText | null;
    metadata?: UntrustedText | null;
    user_id?: UntrustedText;
    session_id?: UntrustedText;
    /** Only the kind: a room read looks up no user's identity. */
    user_details?: { kind: string };
    [field: string]: unknown;
  };
  /** Read one's input and output with `observation()`. */
  observations: TraceObservation[];
  scores: (Record<string, unknown> & { comment?: UntrustedText; string_value?: UntrustedText })[];
  in_dataset: boolean;
}

export interface TraceEvaluation {
  evaluation: {
    evaluation_ref: string;
    outdated: boolean;
    status: string;
    run: {
      id: string;
      model?: string;
      status: string;
      error: string | null;
      updated_at: string;
      evaluators: {
        key: string;
        label?: string;
        description?: string;
        type?: string;
        /** The evaluator's output definition, such as its type and options. */
        output?: Record<string, unknown>;
        status: string;
        value: UntrustedValue;
        confidence: number;
        explanation: UntrustedText;
        error: string | null;
      }[];
    } | null;
    human_review: {
      id: string;
      reviewed_by_user_id: string;
      updated_at: string;
      outputs: { key: string; value: UntrustedValue }[];
    } | null;
  };
}

/**
 * Room API calls for the agent mesh task or message a conversation came from.
 * Each call asks the messaging sidecar for the conversation's current grant,
 * so a long task keeps working after its first grant expires.
 */
export class RoomClient {
  constructor(private readonly messaging: MessagingClient, readonly conversationId: string) {}

  async grant(): Promise<RoomGrant> {
    const grant = await this.messaging.getRoomGrant(this.conversationId);
    if (!grant) {
      throw new RoomError(403, `conversation ${this.conversationId} has no room grant: it is not a room task, or the task ended`);
    }
    return grant;
  }

  async get(): Promise<{ id: string; name: string; agents: unknown[]; humans: unknown[] }> {
    return this.request('GET', '');
  }

  async uploadDocument(name: string, body: Uint8Array | string, contentType = 'application/octet-stream'): Promise<RoomDocument> {
    return this.request('POST', `/artifacts?name=${encodeURIComponent(name)}`, body, contentType);
  }

  async documentLink(documentId: string): Promise<{ url: string; expires_at: string }> {
    return this.request('GET', `/artifacts/${encodeURIComponent(documentId)}/download`);
  }

  async readDocument(documentId: string): Promise<ArrayBuffer> {
    const { url } = await this.documentLink(documentId);
    const res = await fetch(url);
    if (!res.ok) {
      throw new RoomError(res.status, `download of document ${documentId} failed`);
    }
    return res.arrayBuffer();
  }

  async listTasks(scope: 'assigned' | 'created' = 'assigned'): Promise<{ tasks: RoomTask[] }> {
    return this.request('GET', `/tasks?scope=${scope}`);
  }

  /** Traces whose current eval result matches, newest first. Needs a task grant. */
  async evalMatches(deploymentId: string, params: EvalMatchesParams): Promise<EvalMatches> {
    const query = new URLSearchParams();
    const entries = {
      evaluator: params.evaluator,
      start_at: params.startAt,
      end_at: params.endAt,
      evaluation_set: params.evaluationSet,
      value: params.value == null ? undefined : JSON.stringify(params.value),
      min_confidence: params.minConfidence,
      limit: params.limit,
    };
    for (const [key, value] of Object.entries(entries)) {
      if (value != null) query.set(key, String(value));
    }
    return wrapUntrusted(await this.request('GET', `${agentPath(deploymentId)}/eval-matches?${query}`), UNTRUSTED_PATHS.evalMatches);
  }

  /** The traces a policy task's eval trigger counted, from the task's `origin`. */
  async matchesFromOrigin(origin: TaskOrigin, opts: { limit?: number } = {}): Promise<EvalMatches> {
    const { subject, trigger, window } = origin;
    if (!subject) {
      throw new Error('origin has no subject');
    }
    if (subject.entity !== 'agent') {
      throw new Error(`origin subject is ${subject.entity} ${subject.id}, not an agent: only an agent has traces`);
    }
    if (!window) {
      throw new Error('origin has no window: its trigger does not count over time');
    }
    if (typeof trigger?.evaluator !== 'string') {
      throw new Error('origin trigger has no evaluator: it is not an eval trigger');
    }
    return this.evalMatches(subject.id, {
      evaluator: trigger.evaluator,
      startAt: window.start_at,
      endAt: window.end_at,
      evaluationSet: origin.evaluation_set,
      value: trigger.value,
      minConfidence: trigger.minConfidence as number | undefined,
      limit: opts.limit,
    });
  }

  async trace(deploymentId: string, traceId: string): Promise<TraceDetail> {
    return wrapUntrusted(await this.request('GET', `${agentPath(deploymentId)}/traces/${encodeURIComponent(traceId)}`), UNTRUSTED_PATHS.trace);
  }

  async traceEvaluation(deploymentId: string, traceId: string): Promise<TraceEvaluation> {
    return wrapUntrusted(await this.request('GET', `${agentPath(deploymentId)}/traces/${encodeURIComponent(traceId)}/evaluation`), UNTRUSTED_PATHS.evaluation);
  }

  async observation(deploymentId: string, observationId: string): Promise<Observation> {
    return wrapUntrusted(await this.request('GET', `${agentPath(deploymentId)}/observations/${encodeURIComponent(observationId)}`), UNTRUSTED_PATHS.observation);
  }

  private async request<T>(method: string, path: string, body?: Uint8Array | string, contentType?: string): Promise<T> {
    const g = await this.grant();
    const res = await fetch(`${g.apiUrl}/api/v1/rooms/${encodeURIComponent(g.roomId)}${path}`, {
      method,
      headers: { Authorization: `Bearer ${g.grant}`, ...(contentType ? { 'Content-Type': contentType } : {}) },
      body,
    });
    const text = await res.text();
    if (!res.ok) {
      let message = text;
      let code: string | undefined;
      try {
        const body = JSON.parse(text);
        message = body.error ?? text;
        code = body.code;
      } catch {}
      throw new RoomError(res.status, message, code);
    }
    return (text ? JSON.parse(text) : {}) as T;
  }
}

function agentPath(deploymentId: string): string {
  return `/agents/${encodeURIComponent(deploymentId)}`;
}

export interface RoomTaskInput {
  id: string;
  name: string;
  contentType: string;
}

/**
 * The exact values a policy firing saw, for an agent's code. Keys are as the
 * overseer sends them.
 */
export interface PolicyOrigin {
  kind: 'policy';
  policy: { id: string; name: string; version: number; run_id: string };
  subject: { entity: 'agent' | 'member' | 'account'; id: string; name: string };
  /** The trigger as the run used it, in the policy's own shape. */
  trigger: Record<string, unknown>;
  /** The window a counting trigger read, as RFC 3339 times in UTC. */
  window?: { start_at: string; end_at: string };
  /** The evaluation set an eval trigger counted. */
  evaluation_set?: string;
}

/** What created a room task. Read `kind` first: another creator may add its own. */
export type TaskOrigin = PolicyOrigin;

export interface MeshTask {
  roomTaskId?: string;
  inputs: RoomTaskInput[];
  onBehalfOf?: { kind: 'user' | 'agent' | 'policy'; id: string };
  /** Set only on a task the account's overseer sent. */
  origin?: TaskOrigin;
  /** The room's repository, as `owner/name`. Set only on a task the account's overseer sent. */
  repository?: string;
}

// The broker sets mesh_from from the sender's credential, and only the
// overseer's is named "overseer". It refuses sends across accounts, so the
// account in mesh_to, which the overseer always names, is this agent's own.
function fromOverseer(data: { [key: string]: string }): boolean {
  const account = data.mesh_to?.split('/')[0];
  return !!account && data.mesh_from === `${account}/overseer`;
}

/**
 * Reads the room task details the overseer sends with a mesh task: the room
 * task ID, its input documents, who asked, and what created it. Null for a
 * message that did not come from the agent mesh.
 *
 * Only `origin` is checked against the sender: it is set only when the
 * account's overseer sent the task. `roomTaskId`, `inputs`, and `onBehalfOf`
 * come from whoever sent it, so check `platformData.mesh_from` before trusting
 * them.
 */
export function meshTask(message: Message): MeshTask | null {
  const data = message.platformContext?.platformData;
  if (!data || message.platform !== 'mesh') {
    return null;
  }
  return readMeshTask(data);
}

/**
 * The same as `meshTask`, from a message's platform context alone. Null when
 * its platform data has no `mesh_from`.
 */
export function meshTaskFromContext(platformContext: PlatformContext | undefined): MeshTask | null {
  const data = platformContext?.platformData;
  return data?.mesh_from ? readMeshTask(data) : null;
}

function readMeshTask(data: { [key: string]: string }): MeshTask {
  const task: MeshTask = { inputs: [] };
  const trusted = fromOverseer(data);
  try {
    for (const part of JSON.parse(data.mesh_data ?? '[]')) {
      if (part?.room_task_id) task.roomTaskId = part.room_task_id;
      if (trusted && part?.origin) task.origin = part.origin;
      for (const input of part?.inputs ?? []) {
        task.inputs.push({ id: input.id, name: input.name, contentType: input.content_type });
      }
    }
    const metadata = JSON.parse(data.mesh_metadata ?? '{}');
    if (metadata?.on_behalf_of?.kind && metadata.on_behalf_of.id) {
      task.onBehalfOf = { kind: metadata.on_behalf_of.kind, id: metadata.on_behalf_of.id };
    }
    task.roomTaskId ??= metadata?.room_task_id;
    if (trusted && typeof metadata?.repository === 'string') task.repository = metadata.repository;
  } catch {
    return task;
  }
  return task;
}
