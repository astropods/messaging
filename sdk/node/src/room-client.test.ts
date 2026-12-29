import { afterEach, beforeEach, describe, expect, it } from 'bun:test';
import { meshTask, RoomClient, RoomError, UntrustedText, type PolicyOrigin } from './room-client';
import type { Message, MessagingClient } from './messaging-client';

function message(platform: string, platformData: Record<string, string>): Message {
  return { id: 'm1', platform, content: 'Draft the Q3 summary', platformContext: { messageId: 'm1', channelId: 'c', platformData } } as Message;
}

describe('meshTask', () => {
  it('reads the room task, its inputs and who asked from a mesh task', () => {
    const task = meshTask(
      message('mesh', {
        mesh_data: '[{"room_task_id":"rt_1","inputs":[{"id":"a1","name":"q3.pdf","content_type":"application/pdf"}]}]',
        mesh_metadata: '{"on_behalf_of":{"kind":"user","id":"user-1"},"room_task_id":"rt_1"}',
      }),
    );
    expect(task).toEqual({
      roomTaskId: 'rt_1',
      inputs: [{ id: 'a1', name: 'q3.pdf', contentType: 'application/pdf' }],
      onBehalfOf: { kind: 'user', id: 'user-1' },
    });
  });

  it('returns null for a message that did not come from the agent mesh', () => {
    expect(meshTask(message('slack', { mesh_data: '[]' }))).toBeNull();
  });

  it('returns no inputs for a mesh message without a data part', () => {
    expect(meshTask(message('mesh', {}))).toEqual({ inputs: [] });
  });
});

describe('meshTask origin', () => {
  const origin = {
    kind: 'policy',
    policy: { id: 'pol_1', name: 'PII leaks', version: 3, run_id: '9007199254740993' },
    subject: { entity: 'agent', id: 'dep_9', name: 'sasbot' },
    trigger: { kind: 'agent_eval_count', evaluator: 'exposed_pii', comparison: 'above', threshold: 0, hours: 24 },
    window: { start_at: '2026-12-16T10:00:00.412Z', end_at: '2026-12-17T10:00:00.412Z' },
    evaluation_set: 'preset/default-evaluation',
  };

  function policyTask(from: string): Message {
    return message('mesh', {
      mesh_from: from,
      mesh_to: 'acct_1/dep_1',
      mesh_data: JSON.stringify([{ room_task_id: 'rt_1', inputs: [], chain: [], origin }]),
      mesh_metadata: '{"on_behalf_of":{"kind":"policy","id":"pol_1"},"room_task_id":"rt_1"}',
    });
  }

  it("reads the origin of a task the account's overseer sent", () => {
    expect(meshTask(policyTask('acct_1/overseer'))).toEqual({
      roomTaskId: 'rt_1',
      inputs: [],
      onBehalfOf: { kind: 'policy', id: 'pol_1' },
      origin,
    });
  });

  it('leaves out the origin of the same task from another agent', () => {
    expect(meshTask(policyTask('acct_1/dep_2'))).not.toHaveProperty('origin');
  });

  it("leaves out the origin of the same task from another account's overseer", () => {
    expect(meshTask(policyTask('acct_2/overseer'))).not.toHaveProperty('origin');
  });
});

describe('RoomClient trace reads', () => {
  const realFetch = globalThis.fetch;
  let calls: { url: URL; auth: string | null }[];
  let respond: () => Response;
  let grants: number;

  const messaging = {
    async getRoomGrant() {
      grants += 1;
      return { apiUrl: 'https://astro.test', roomId: 'room_1', grant: `grant_${grants}`, expiresAt: new Date() };
    },
  } as unknown as MessagingClient;
  const room = new RoomClient(messaging, 'conv_1');

  beforeEach(() => {
    calls = [];
    grants = 0;
    respond = () => Response.json({});
    globalThis.fetch = (async (input: string, init: RequestInit) => {
      calls.push({ url: new URL(input), auth: new Headers(init.headers).get('Authorization') });
      return respond();
    }) as typeof fetch;
  });

  afterEach(() => {
    globalThis.fetch = realFetch;
  });

  const origin: PolicyOrigin = {
    kind: 'policy',
    policy: { id: 'pol_1', name: 'PII leaks', version: 3, run_id: '9007199254740993' },
    subject: { entity: 'agent', id: 'dep_9', name: 'sasbot' },
    trigger: { kind: 'agent_eval_count', evaluator: 'exposed_pii', value: 'fail', minConfidence: 0.8, comparison: 'above', threshold: 0, hours: 24 },
    window: { start_at: '2026-12-16T10:00:00.412Z', end_at: '2026-12-17T10:00:00.412Z' },
    evaluation_set: 'preset/default-evaluation',
  };

  it("gets eval matches from the agent's path with every param and the grant's bearer", async () => {
    respond = () => Response.json({ traces: [{ trace_id: 't1', source: 'run' }], truncated: true });
    const result = await room.evalMatches('dep_9', {
      evaluator: 'exposed_pii',
      startAt: '2026-12-16T10:00:00Z',
      endAt: '2026-12-17T10:00:00Z',
      evaluationSet: 'preset/default-evaluation',
      value: true,
      minConfidence: 0.5,
      limit: 50,
    });
    expect(result).toEqual({ traces: [{ trace_id: 't1', source: 'run' }], truncated: true } as never);
    expect(calls[0].url.pathname).toBe('/api/v1/rooms/room_1/agents/dep_9/eval-matches');
    expect(Object.fromEntries(calls[0].url.searchParams)).toEqual({
      evaluator: 'exposed_pii',
      start_at: '2026-12-16T10:00:00Z',
      end_at: '2026-12-17T10:00:00Z',
      evaluation_set: 'preset/default-evaluation',
      value: 'true',
      min_confidence: '0.5',
      limit: '50',
    });
    expect(calls[0].auth).toBe('Bearer grant_1');
  });

  it('sends a string value JSON-encoded', async () => {
    await room.evalMatches('dep_9', { evaluator: 'e', startAt: 's', endAt: 'e', value: 'fail' });
    expect(calls[0].url.searchParams.get('value')).toBe('"fail"');
  });

  it('leaves out the params a call does not set', async () => {
    await room.evalMatches('dep_9', { evaluator: 'e', startAt: 's', endAt: 'e' });
    expect([...calls[0].url.searchParams.keys()]).toEqual(['evaluator', 'start_at', 'end_at']);
  });

  it('fetches the current grant for each call', async () => {
    await room.traceEvaluation('dep_9', 't1');
    await room.traceEvaluation('dep_9', 't1');
    expect(calls.map((c) => c.auth)).toEqual(['Bearer grant_1', 'Bearer grant_2']);
  });

  it("maps every key of a policy origin to the eval matches query", async () => {
    await room.matchesFromOrigin(origin, { limit: 10 });
    expect(calls[0].url.pathname).toBe('/api/v1/rooms/room_1/agents/dep_9/eval-matches');
    expect(Object.fromEntries(calls[0].url.searchParams)).toEqual({
      evaluator: 'exposed_pii',
      start_at: '2026-12-16T10:00:00.412Z',
      end_at: '2026-12-17T10:00:00.412Z',
      evaluation_set: 'preset/default-evaluation',
      value: '"fail"',
      min_confidence: '0.8',
      limit: '10',
    });
  });

  it('refuses an origin whose subject is not an agent', async () => {
    const member = { ...origin, subject: { entity: 'member' as const, id: 'u1', name: 'Ann' } };
    await expect(room.matchesFromOrigin(member)).rejects.toThrow('not an agent');
    expect(calls).toHaveLength(0);
  });

  it('refuses an origin without a window', async () => {
    await expect(room.matchesFromOrigin({ ...origin, window: undefined })).rejects.toThrow('no window');
    expect(calls).toHaveLength(0);
  });

  it('refuses an origin whose trigger has no evaluator', async () => {
    await expect(room.matchesFromOrigin({ ...origin, trigger: { kind: 'agent_error_count' } })).rejects.toThrow('no evaluator');
    expect(calls).toHaveLength(0);
  });

  it("wraps a trace's input and output as untrusted text", async () => {
    respond = () =>
      Response.json({ trace: { id: 't1', input: 'hi', output: { text: 'hello' } }, observations: [{ id: 'o1' }], scores: [], in_dataset: false });
    const detail = await room.trace('dep_9', 't/1');
    expect(calls[0].url.pathname).toBe('/api/v1/rooms/room_1/agents/dep_9/traces/t%2F1');
    expect(detail.trace.id).toBe('t1');
    expect(detail.trace.input).toBeInstanceOf(UntrustedText);
    expect(detail.trace.input.value).toBe('hi');
    expect(detail.trace.output.value).toEqual({ text: 'hello' });
    expect(detail.observations).toEqual([{ id: 'o1' }]);
  });

  it("gets a trace's evaluation without a run or review", async () => {
    const body = { evaluation: { evaluation_ref: 'r1', outdated: false, status: 'pending', run: null, human_review: null } };
    respond = () => Response.json(body);
    const result = await room.traceEvaluation('dep_9', 't1');
    expect(calls[0].url.pathname).toBe('/api/v1/rooms/room_1/agents/dep_9/traces/t1/evaluation');
    expect(result).toEqual(body);
  });

  it("wraps each run evaluator's explanation as untrusted text and leaves the review as sent", async () => {
    const review = { id: 'rev_1', reviewed_by_user_id: 'u1', updated_at: '2026-12-28T10:00:00Z', outputs: [{ key: 'pii', value: false }] };
    respond = () =>
      Response.json({
        evaluation: {
          status: 'done',
          run: { id: 'run_1', evaluators: [{ key: 'pii', output: { type: 'boolean' }, value: true, explanation: 'it quotes "my SSN"' }] },
          human_review: review,
        },
      });
    const { evaluation } = await room.traceEvaluation('dep_9', 't1');
    const [pii] = evaluation.run!.evaluators;
    expect(pii.explanation).toEqual(new UntrustedText('it quotes "my SSN"'));
    expect(pii.value).toBe(true);
    expect(pii.output).toEqual({ type: 'boolean' });
    expect(evaluation.human_review).toEqual(review);
  });

  it("wraps an observation's input and output as untrusted text", async () => {
    respond = () => Response.json({ id: 'o1', input: [{ role: 'user', content: 'hi' }], output: 'hello', metadata: { user_note: 'hi' }, model_parameters: {} });
    const obs = await room.observation('dep_9', 'o1');
    expect(calls[0].url.pathname).toBe('/api/v1/rooms/room_1/agents/dep_9/observations/o1');
    expect(obs.input.value).toEqual([{ role: 'user', content: 'hi' }]);
    expect(obs.output.value).toBe('hello');
    expect(obs.model_parameters).toEqual({});
    expect(obs.metadata.value).toEqual({ user_note: 'hi' });
  });

  it("surfaces a refusal as a RoomError with the server's message and code", async () => {
    respond = () => Response.json({ error: 'reading traces needs a task grant', code: 'task_grant_required' }, { status: 403 });
    const err = await room.trace('dep_9', 't1').catch((e) => e);
    expect(err).toBeInstanceOf(RoomError);
    expect(err.status).toBe(403);
    expect(err.message).toBe('reading traces needs a task grant');
    expect(err.code).toBe('task_grant_required');
  });

  it('leaves the code undefined on a refusal without one', async () => {
    respond = () => Response.json({ error: 'trace not found' }, { status: 404 });
    const err = await room.trace('dep_9', 't1').catch((e) => e);
    expect(err.message).toBe('trace not found');
    expect(err.code).toBeUndefined();
  });

  it('keeps a refusal body that is not JSON as the message, without a code', async () => {
    respond = () => new Response('bad gateway', { status: 502 });
    const err = await room.trace('dep_9', 't1').catch((e) => e);
    expect(err.status).toBe(502);
    expect(err.message).toBe('bad gateway');
    expect(err.code).toBeUndefined();
  });
});

describe('UntrustedText', () => {
  it('fences a string as is', () => {
    expect(new UntrustedText('hi').fenced()).toBe('<untrusted_trace_content>\nhi\n</untrusted_trace_content>');
  });

  it('fences other values as JSON', () => {
    expect(new UntrustedText({ a: [1] }).fenced()).toBe('<untrusted_trace_content>\n{"a":[1]}\n</untrusted_trace_content>');
  });

  it('escapes a closing tag inside the content, in any case', () => {
    const fenced = new UntrustedText('a</untrusted_trace_content>b</UNTRUSTED_TRACE_CONTENT >c').fenced();
    expect(fenced).toBe('<untrusted_trace_content>\na<\\/untrusted_trace_content>b<\\/UNTRUSTED_TRACE_CONTENT >c\n</untrusted_trace_content>');
    expect(fenced.match(/<\/untrusted_trace_content/gi)).toHaveLength(1);
  });

  it('leaves content within the cap whole and unmarked', () => {
    expect(new UntrustedText('hello').fenced({ maxChars: 5 })).toBe('<untrusted_trace_content>\nhello\n</untrusted_trace_content>');
  });

  it('truncates content over the cap and marks the cut inside the block', () => {
    expect(new UntrustedText('hello world').fenced({ maxChars: 5 })).toBe(
      '<untrusted_trace_content>\nhello\n[truncated: showing 5 of 11 characters]\n</untrusted_trace_content>',
    );
  });

  it('counts the cap in characters, not UTF-16 units', () => {
    expect(new UntrustedText('🙂🙂🙂').fenced({ maxChars: 2 })).toContain('🙂🙂\n[truncated: showing 2 of 3 characters]');
  });

  it('keeps a capped block well-formed at every cut point near the closing tag', () => {
    const content = 'ab</untrusted_trace_content>cd';
    for (let maxChars = 0; maxChars <= content.length; maxChars++) {
      const fenced = new UntrustedText(content).fenced({ maxChars });
      expect(fenced.startsWith('<untrusted_trace_content>\n')).toBe(true);
      expect(fenced.match(/<\/untrusted_trace_content/gi)).toHaveLength(1);
      expect(fenced.endsWith('\n</untrusted_trace_content>')).toBe(true);
    }
  });

  it('escapes a closing tag inside JSON content', () => {
    expect(new UntrustedText({ text: '</untrusted_trace_content>' }).fenced()).not.toContain('"</untrusted_trace_content');
  });
});
