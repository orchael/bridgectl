import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { Readable } from 'node:stream';
import { createAdapter, readBody } from './claude_sdk_adapter.mjs';

function fakeQuery({ prompt, options }) {
  let interrupted = false;
  let simulatedShellCwd = options.cwd;
  const stream = (async function* () {
    yield { type: 'system', subtype: 'init', session_id: 'sdk-session' };
    for await (const user of prompt) {
      if (user.message.content === 'approve' || user.message.content === 'reject') {
        const decision = await options.canUseTool('Bash', { command: 'python3 -c "print(1)"', description: 'Run check' }, { signal: new AbortController().signal });
        yield { type: 'assistant', user_message_uuid: user.uuid, message: { content: [{ type: 'text', text: decision.behavior }] } };
      } else if (user.message.content === 'cd subdir') {
        simulatedShellCwd = options.env.CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR === '1' ? options.cwd : `${options.cwd}/subdir`;
        yield { type: 'assistant', user_message_uuid: user.uuid, message: { content: [{ type: 'text', text: 'directory changed' }] } };
      } else if (user.message.content === 'question') {
        const answer = await options.canUseTool('AskUserQuestion', { questions: [{ question: 'Which color?', header: 'Palette', options: [{ label: 'Blue', description: 'Ocean' }, { label: 'Green', description: 'Forest' }], multiSelect: false }] }, { signal: new AbortController().signal });
        yield { type: 'assistant', user_message_uuid: user.uuid, message: { content: [{ type: 'text', text: answer.updatedInput.answers['Which color?'] }] } };
      } else if (user.message.content === 'interrupt') {
        await new Promise(resolve => setTimeout(resolve, 30));
      } else if (user.message.content === 'stream-secret') {
        yield { type: 'stream_event', user_message_uuid: user.uuid, event: { type: 'content_block_delta', delta: { type: 'text_delta', text: 'sk-test-' } } };
        yield { type: 'stream_event', user_message_uuid: user.uuid, event: { type: 'content_block_delta', delta: { type: 'text_delta', text: 'abcdefghijklmnopqrstuvwxyz123456' } } };
        yield { type: 'assistant', user_message_uuid: user.uuid, message: { content: [{ type: 'text', text: 'sk-test-abcdefghijklmnopqrstuvwxyz123456' }] } };
      } else if (user.message.content === 'unicode') {
        yield { type: 'assistant', user_message_uuid: user.uuid, message: { content: [{ type: 'text', text: '漢'.repeat(1000) }] } };
      } else if (user.message.content === 'tool-fail') {
        yield { type: 'assistant', user_message_uuid: user.uuid, message: { content: [{ type: 'tool_use', id: 'tool-1', name: 'Bash' }] } };
        yield { type: 'assistant', parent_tool_use_id: 'subagent-1', message: { content: [{ type: 'text', text: 'subagent private output' }] } };
        yield { type: 'user', parent_tool_use_id: null, message: { content: [{ type: 'tool_result', tool_use_id: 'tool-1', is_error: true }] } };
        yield { type: 'assistant', parent_tool_use_id: null, message: { content: [{ type: 'text', text: 'after failed tool' }] } };
      } else if (user.message.content === 'unmatched') {
        yield { type: 'result', subtype: 'success', result: 'wrong turn', user_message_uuid: 'someone-else' };
        await new Promise(resolve => setTimeout(resolve, 40));
        yield { type: 'assistant', user_message_uuid: user.uuid, message: { content: [{ type: 'text', text: 'correct turn' }] } };
      } else {
        yield { type: 'assistant', user_message_uuid: user.uuid, message: { content: [{ type: 'thinking', thinking: 'hidden' }, { type: 'text', text: 'reply' }] } };
      }
      yield { type: 'result', subtype: interrupted ? 'error_during_execution' : 'success', terminal_reason: interrupted ? 'aborted_streaming' : 'completed', result: interrupted ? 'interrupted' : user.message.content === 'unicode' ? '漢'.repeat(1000) : 'done', user_message_uuids: [user.uuid] };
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
    assert.equal((await call('/prompt', { content: 'cd subdir', promptId: 'prompt-cd', taskId: 'task' })).status, 200);
    await until(async () => (await call('/health')).body.ready);
    const first = await call('/prompt', { content: 'approve', promptId: 'prompt-1', taskId: 'task' });
    assert.equal(first.status, 200);
    assert.equal(first.body.providerAcknowledged, false);
    await until(async () => (await call('/health')).body.ready);
    assert.equal((await call('/pending')).body.request, null, 'Bash must never expose an unsafe approval');
    assert.equal((await call('/decision', { requestId: 'anything', revision: 1, digest: 'anything', decision: 'approve_once' })).status, 400);
    await until(async () => (await call('/health')).body.ready);
    const second = await call('/prompt', { content: 'question', promptId: 'prompt-3', taskId: 'task' });
    assert.equal(second.status, 200);
    const question = await until(async () => (await call('/pending')).body.request);
    assert.deepEqual(question.choices, ['Blue', 'Green']);
    assert.deepEqual(JSON.parse(question.justification), { header: 'Palette', choiceDescriptions: ['Ocean', 'Forest'] });
    assert.equal(question.digest, createHash('sha256').update(JSON.stringify({ toolName: 'AskUserQuestion',
      input: { questions: [{ question: 'Which color?', header: 'Palette', options: [{ label: 'Blue', description: 'Ocean' }, { label: 'Green', description: 'Forest' }], multiSelect: false }] },
      turnId: question.turnId })).digest('hex'));
    assert.equal((await call('/answer', { requestId: question.id, revision: 1, digest: question.digest, answers: ['Blue'] })).status, 200);
    await until(async () => (await call('/health')).body.ready);
    const third = await call('/prompt', { content: 'reject', promptId: 'prompt-4', taskId: 'task' });
    assert.equal(third.status, 200);
    await until(async () => (await call('/health')).body.ready);
    const fourth = await call('/prompt', { content: 'interrupt', promptId: 'prompt-5', taskId: 'task' });
    assert.equal(fourth.status, 200);
    assert.equal((await call('/interrupt', { turnId: fourth.body.turnId })).status, 200);
    await until(async () => (await call('/health')).body.ready);
    assert.equal((await call('/prompt', { content: 'stream-secret', promptId: 'prompt-6', taskId: 'task' })).status, 200);
    await until(async () => (await call('/health')).body.ready);
    assert.equal((await call('/prompt', { content: 'unicode', promptId: 'prompt-7', taskId: 'task' })).status, 200);
    await until(async () => (await call('/health')).body.ready);
    assert.equal((await call('/prompt', { content: 'tool-fail', promptId: 'prompt-8', taskId: 'task' })).status, 200);
    await until(async () => (await call('/health')).body.ready);
    assert.equal((await call('/prompt', { content: 'unmatched', promptId: 'prompt-9', taskId: 'task' })).status, 200);
    assert.equal((await call('/prompt', { content: 'must-stay-busy', promptId: 'prompt-10', taskId: 'task' })).status, 409);
    await until(async () => (await call('/health')).body.ready);
    const page = (await call('/events?after=0')).body;
    assert.equal(page.gap, false);
    assert.ok(page.events.some(e => e.type === 'question.answered'));
    assert.ok(page.events.some(e => e.type === 'agent.error' && e.payload.code === 'unsupported_pending_request'));
    assert.ok(!page.events.some(e => e.type.startsWith('approval.')));
    assert.ok(page.events.some(e => e.type === 'turn.interrupted'));
    assert.ok(page.events.some(e => e.type === 'tool.failed' && e.payload.itemId === 'tool-1'));
    assert.ok(page.events.some(e => e.type === 'assistant.message' && e.promptId === 'prompt-8' && e.payload.text === 'after failed tool'));
    assert.ok(!JSON.stringify(page).includes('subagent private output'));
    assert.ok(page.events.some(e => e.type === 'assistant.message' && e.promptId === 'prompt-9' && e.payload.text === 'correct turn'));
    assert.ok(!page.events.some(e => e.promptId === 'prompt-9' && e.payload.result === 'wrong turn'));
    assert.ok(page.events.some(e => e.type === 'prompt.acknowledged' && e.promptId === 'prompt-3'));
    assert.ok(!page.events.some(e => e.type === 'assistant.message.delta'));
    assert.ok(page.events.some(e => e.type === 'assistant.message' && e.promptId === 'prompt-7' && e.payload.text.includes('omitted')));
    assert.ok(page.events.every(e => Object.values(e.payload).every(x => Buffer.byteLength(x, 'utf8') <= 2048)));
    assert.ok(!JSON.stringify(page).includes('hidden'));
  } finally { adapter.close(); }
});

test('SDK child cannot inherit sidecar control credentials or expose a Bash approval', async () => {
  let options;
  const adapter = createAdapter({ query: args => { options = args.options; return fakeQuery(args); },
    cwd: '/tmp', token: 'private-control-token', sdkOptions: { env: {
      BRIDGECTL_CLAUDE_SDK_TOKEN: 'private-control-token', BRIDGECTL_CLAUDE_SDK_PORT: '12345',
      ANTHROPIC_API_KEY: 'test-provider-credential' } } });
  try {
    assert.equal(options.env.BRIDGECTL_CLAUDE_SDK_TOKEN, undefined);
    assert.equal(options.env.BRIDGECTL_CLAUDE_SDK_PORT, undefined);
    assert.equal(options.env.ANTHROPIC_API_KEY, 'test-provider-credential');
    assert.equal(options.canUseTool && (await options.canUseTool('Bash', { command: 'pwd' }, { signal: new AbortController().signal })).behavior, 'deny');
  } finally { adapter.close(); }
});

test('request body preserves Unicode split across HTTP chunks', async () => {
  const source = Buffer.from(JSON.stringify({ content: 'a😀b' }));
  const emoji = source.indexOf(Buffer.from('😀'));
  const chunks = [source.subarray(0, emoji + 1), source.subarray(emoji + 1, emoji + 3), source.subarray(emoji + 3)];
  assert.deepEqual(await readBody(Readable.from(chunks)), { content: 'a😀b' });
});

test('valid Go-escaped prompt body crosses 32 KiB without rejection', async () => {
  const adapter = createAdapter({ query: fakeQuery, cwd: '/tmp', token: 'test' });
  await new Promise(resolve => adapter.server.listen(0, '127.0.0.1', resolve));
  try {
    const body = `{"content":"${'\\u003c'.repeat(6000)}","promptId":"large","taskId":"task"}`;
    const response = await fetch(`http://127.0.0.1:${adapter.server.address().port}/prompt`, { method: 'POST', headers: { authorization: 'Bearer test', 'content-type': 'application/json' }, body });
    assert.equal(response.status, 200);
  } finally { adapter.close(); }
});

test('ended SDK stream settles active turn and disables control', async () => {
  function endingQuery({ prompt }) {
    const stream = (async function* () {
      yield { type: 'system', subtype: 'init', session_id: 'sdk' };
      for await (const user of prompt) {
        yield { type: 'assistant', message: { content: [{ type: 'text', text: user.message.content }] } };
        return; // No provider result frame.
      }
    })();
    stream.interrupt = async () => {};
    stream.close = () => {};
    return stream;
  }
  const adapter = createAdapter({ query: endingQuery, cwd: '/tmp', token: 'test' });
  await new Promise(resolve => adapter.server.listen(0, '127.0.0.1', resolve));
  const base = `http://127.0.0.1:${adapter.server.address().port}`;
  const get = async path => (await (await fetch(base + path, { headers: { authorization: 'Bearer test' } })).json());
  try {
    const response = await fetch(base + '/prompt', { method: 'POST', headers: { authorization: 'Bearer test', 'content-type': 'application/json' }, body: JSON.stringify({ content: 'hello', promptId: 'p', taskId: 't' }) });
    assert.equal(response.status, 200);
    let health;
    for (let i = 0; i < 100; i++) {
      health = await get('/health');
      if (health.failed) break;
      await new Promise(resolve => setTimeout(resolve, 10));
    }
    assert.equal(health.failed, true);
    assert.equal(health.activeTurnId, '');
    const page = await get('/events?after=0');
    assert.ok(page.events.some(e => e.type === 'turn.failed' && e.source === 'observation' && e.payload.code === 'sdk_stream_ended'));
    assert.ok(page.events.some(e => e.type === 'agent.error'));
  } finally { adapter.close(); }
});
