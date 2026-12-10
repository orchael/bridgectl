import test from 'node:test';
import assert from 'node:assert/strict';
import { createAdapter } from './claude_sdk_adapter.mjs';

function fakeQuery({ prompt, options }) {
  let interrupted = false;
  const stream = (async function* () {
    yield { type: 'system', subtype: 'init', session_id: 'sdk-session' };
    for await (const user of prompt) {
      if (user.message.content === 'approve' || user.message.content === 'reject') {
        const decision = await options.canUseTool('Bash', { command: 'python3 -c "print(1)"', description: 'Run check' }, { signal: new AbortController().signal });
        yield { type: 'assistant', message: { content: [{ type: 'text', text: decision.behavior }] } };
      } else if (user.message.content === 'question') {
        const answer = await options.canUseTool('AskUserQuestion', { questions: [{ question: 'Which color?', options: [{ label: 'Blue' }, { label: 'Green' }], multiSelect: false }] }, { signal: new AbortController().signal });
        yield { type: 'assistant', message: { content: [{ type: 'text', text: answer.updatedInput.answers['Which color?'] }] } };
      } else if (user.message.content === 'interrupt') {
        await new Promise(resolve => setTimeout(resolve, 30));
      } else {
        yield { type: 'assistant', message: { content: [{ type: 'thinking', thinking: 'hidden' }, { type: 'text', text: 'reply' }] } };
      }
      yield { type: 'result', subtype: 'success', result: interrupted ? 'interrupted' : 'done', user_message_uuids: [user.uuid] };
      interrupted = false;
    }
  })();
  stream.interrupt = async () => { interrupted = true; return {}; };
  stream.close = () => {};
  return stream;
}

test('Claude SDK adapter has a multi-turn structured control loop', async () => {
  const adapter = createAdapter({ query: fakeQuery, cwd: '/tmp', token: 'test' });
  await new Promise(resolve => adapter.server.listen(0, '127.0.0.1', resolve));
  const base = `http://127.0.0.1:${adapter.server.address().port}`;
  const call = async (path, data) => {
    const response = await fetch(base + path, { method: data ? 'POST' : 'GET', headers: { authorization: 'Bearer test', 'content-type': 'application/json' }, body: data ? JSON.stringify(data) : undefined });
    return { status: response.status, body: await response.json() };
  };
  const until = async (fn) => { for (let i = 0; i < 100; i++) { const value = await fn(); if (value) return value; await new Promise(resolve => setTimeout(resolve, 10)); } throw new Error('timed out'); };
  try {
    await until(async () => (await call('/health')).body.ready);
    const first = await call('/prompt', { content: 'approve', promptId: 'prompt-1', taskId: 'task' });
    assert.equal(first.status, 200);
    assert.equal(first.body.providerAcknowledged, false);
    assert.equal((await call('/prompt', { content: 'duplicate', promptId: 'prompt-2', taskId: 'task' })).status, 409);
    const approval = await until(async () => (await call('/pending')).body.request);
    assert.equal(approval.command, 'python3 -c "print(1)"');
    assert.equal((await call('/decision', { requestId: approval.id, revision: 1, digest: 'wrong', decision: 'approve_once' })).status, 409);
    assert.equal((await call('/decision', { requestId: approval.id, revision: 1, digest: approval.digest, decision: 'approve_once' })).status, 200);
    await until(async () => (await call('/health')).body.ready);
    const second = await call('/prompt', { content: 'question', promptId: 'prompt-3', taskId: 'task' });
    assert.equal(second.status, 200);
    const question = await until(async () => (await call('/pending')).body.request);
    assert.deepEqual(question.choices, ['Blue', 'Green']);
    assert.equal((await call('/answer', { requestId: question.id, revision: 1, digest: question.digest, answers: ['Blue'] })).status, 200);
    await until(async () => (await call('/health')).body.ready);
    const third = await call('/prompt', { content: 'reject', promptId: 'prompt-4', taskId: 'task' });
    assert.equal(third.status, 200);
    const rejected = await until(async () => (await call('/pending')).body.request);
    assert.equal((await call('/decision', { requestId: rejected.id, revision: rejected.revision, digest: rejected.digest, decision: 'reject' })).status, 200);
    await until(async () => (await call('/health')).body.ready);
    const fourth = await call('/prompt', { content: 'interrupt', promptId: 'prompt-5', taskId: 'task' });
    assert.equal(fourth.status, 200);
    assert.equal((await call('/interrupt', { turnId: fourth.body.turnId })).status, 200);
    await until(async () => (await call('/health')).body.ready);
    const page = (await call('/events?after=0')).body;
    assert.equal(page.gap, false);
    assert.ok(page.events.some(e => e.type === 'approval.approved'));
    assert.ok(page.events.some(e => e.type === 'question.answered'));
    assert.ok(page.events.some(e => e.type === 'approval.rejected'));
    assert.ok(page.events.some(e => e.type === 'turn.interrupted'));
    assert.ok(page.events.some(e => e.type === 'prompt.acknowledged' && e.promptId === 'prompt-3'));
    assert.ok(!JSON.stringify(page).includes('hidden'));
  } finally { adapter.close(); }
});
