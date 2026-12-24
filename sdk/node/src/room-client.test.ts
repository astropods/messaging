import { describe, expect, it } from 'bun:test';
import { meshTask } from './room-client';
import type { Message } from './messaging-client';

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
