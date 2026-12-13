import { createServer } from 'node:http';
import { createHash, randomUUID } from 'node:crypto';
import { createRequire } from 'node:module';
import { resolve } from 'node:path';

// Up to 32 public answers of 16 KiB each can expand sixfold under Go's JSON
// HTML escaping. Keep this bounded while accepting every valid API payload.
const maxBody = 4 * 1024 * 1024;
const maxEvents = 256;

function json(res, code, body) {
  const data = JSON.stringify(body);
  res.writeHead(code, { 'content-type': 'application/json', 'content-length': Buffer.byteLength(data), 'cache-control': 'no-store' });
  res.end(data);
}

export async function readBody(req) {
  const chunks = [];
  let size = 0;
  for await (const chunk of req) {
    size += chunk.length;
    if (size > maxBody) throw new Error('request_too_large');
    chunks.push(chunk);
  }
  return JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}');
}

function boundedText(value) {
  if (typeof value !== 'string') return '';
  return Buffer.byteLength(value, 'utf8') <= 2048 ? value : '[text omitted: exceeds 2048 UTF-8 bytes]';
}

function digest(value) { return createHash('sha256').update(JSON.stringify(value)).digest('hex'); }

export function createAdapter({ query, cwd, token, permissionMode = 'default', sdkOptions = {} }) {
  // Claude otherwise carries a successful Bash `cd` into later tool calls.
  // Bind every remote approval to this fixed project directory and require
  // the supported CLI setting that resets Bash there after each command.
  const projectCwd = resolve(cwd);
  // Streaming input is lazy: the SDK may not emit init until the first user
  // message. The sidecar is ready to accept that message once its queue exists.
  let ready = true;
  let failed = false;
  let sessionId = '';
  let current = null;
  let pending = null;
  let sequence = 0;
  let oldest = 1;
  const events = [];
  const queue = [];
  let wake = null;

  function emit(type, source = 'provider', payload = {}, correlation = current) {
    const event = { sequence: ++sequence, type, source, taskId: correlation?.taskId || '', promptId: correlation?.promptId || '',
      turnId: correlation?.turnId || '', requestId: pending?.id || '', payload };
    events.push(event);
    if (events.length > maxEvents) { events.shift(); oldest++; }
  }
  function ensureTurnStarted() {
    if (current && !current.started) { current.started = true; emit('prompt.acknowledged'); emit('turn.started'); }
  }
  function matchesCurrent(message) {
    if (!current) return false;
    if (Array.isArray(message.user_message_uuids)) return message.user_message_uuids.includes(current.promptId);
    return message.user_message_uuid === current.promptId;
  }
  function belongsToCurrentReply(message) {
    if (!current || message.parent_tool_use_id) return false;
    if (message.user_message_uuid || Array.isArray(message.user_message_uuids)) {
      if (!matchesCurrent(message)) return false;
      current.attributed = true;
      return true;
    }
    return current.attributed;
  }
  async function* messages() {
    while (true) {
      if (queue.length) {
        const next = queue.shift();
        if (next === null) return;
        yield { type: 'user', message: { role: 'user', content: next.content }, parent_tool_use_id: null, uuid: next.promptId };
      } else {
        await new Promise(resolve => { wake = resolve; });
        wake = null;
      }
    }
  }
  function push(value) { queue.push(value); wake?.(); }

  async function canUseTool(toolName, input, options) {
    if (!current || pending) return { behavior: 'deny', message: 'No uniquely controlled turn' };
    ensureTurnStarted();
    const isQuestion = toolName === 'AskUserQuestion';
    const questions = isQuestion && Array.isArray(input.questions) ? input.questions : [];
    const inputJSON = JSON.stringify(input);
    const supported = isQuestion ? questions.length === 1 && typeof questions[0].question === 'string' : toolName === 'Bash' && typeof input.command === 'string' && inputJSON.length <= 16384 && input.command.length <= 16384;
    if (!supported) {
      emit('agent.error', 'bridgectl', { code: 'unsupported_pending_request', toolName });
      return { behavior: 'deny', message: 'This exact request cannot be controlled remotely' };
    }
    const request = { id: randomUUID(), revision: 1, type: isQuestion ? 'input' : 'approval', sessionId, taskId: current.taskId,
      promptId: current.promptId, turnId: current.turnId, createdAt: new Date().toISOString(), toolName,
      question: isQuestion && supported ? questions[0].question : '',
      choices: isQuestion && supported ? (questions[0].options || []).map(o => o.label).filter(x => typeof x === 'string') : [],
      multipleChoice: isQuestion && supported ? questions[0].multiSelect === true : false,
      freeTextSupported: isQuestion && supported,
      command: !isQuestion && supported ? input.command : '', workingDirectory: projectCwd,
      permissionScope: !isQuestion ? inputJSON.slice(0, 16384) : '',
      justification: !isQuestion && typeof input.description === 'string' ? input.description : '',
      availableDecisions: !isQuestion && supported ? ['approve_once', 'reject'] : [] };
    request.digest = digest({ toolName, input, turnId: current.turnId, workingDirectory: projectCwd });
    pending = request;
    emit(isQuestion ? 'question.requested' : 'approval.requested', 'provider', { toolName }, current);
    try {
      const choice = await new Promise((resolve, reject) => {
        request.resolve = resolve;
        options.signal?.addEventListener('abort', () => reject(new Error('request_cancelled')), { once: true });
      });
      if (isQuestion) {
        emit('question.answered', 'bridgectl', {}, current);
        return { behavior: 'allow', updatedInput: { ...input, answers: { [questions[0].question]: request.multipleChoice ? choice.answers : choice.answers[0] } } };
      }
      emit(choice.decision === 'approve_once' ? 'approval.approved' : 'approval.rejected', 'bridgectl', {}, current);
      return choice.decision === 'approve_once' ? { behavior: 'allow', updatedInput: input } : { behavior: 'deny', message: 'Remote controller rejected this exact request' };
    } catch {
      emit(isQuestion ? 'question.expired' : 'approval.expired', 'provider', {}, current);
      return { behavior: 'deny', message: 'Request was cancelled' };
    } finally { pending = null; }
  }

  const sdk = query({ prompt: messages(), options: { ...sdkOptions, cwd: projectCwd,
    env: { ...process.env, ...sdkOptions.env, CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR: '1' },
    permissionMode: sdkOptions.permissionMode || permissionMode,
    model: process.env.BRIDGECTL_CLAUDE_SDK_MODEL || sdkOptions.model || undefined, canUseTool, includePartialMessages: true,
    settingSources: sdkOptions.settingSources || ['user', 'project', 'local'] } });
  emit('session.ready', 'bridgectl');
  (async () => {
    try {
      for await (const message of sdk) {
        if (message.type === 'system' && message.subtype === 'init') {
          sessionId = message.session_id || '';
          if (!current) { ready = true; emit('session.ready'); }
        } else if (message.type === 'assistant' && belongsToCurrentReply(message)) {
          ensureTurnStarted();
          const text = (message.message?.content || []).filter(block => block.type === 'text' && typeof block.text === 'string').map(block => block.text).join('');
          if (text) emit('assistant.message', 'provider', { text: boundedText(text) });
          for (const block of message.message?.content || []) {
            if (block.type === 'tool_use') {
              if (block.id) current.toolUses.add(block.id);
              emit('tool.started', 'provider', { kind: String(block.name || ''), itemId: String(block.id || '') });
            }
          }
        } else if (message.type === 'user' && current && !message.parent_tool_use_id &&
          (!message.user_message_uuid || matchesCurrent(message))) {
          for (const block of message.message?.content || []) {
            if (block.type === 'tool_result' && current.toolUses.delete(block.tool_use_id))
              emit(block.is_error ? 'tool.failed' : 'tool.completed', 'provider', { itemId: String(block.tool_use_id || '') });
          }
        } else if (message.type === 'stream_event' && belongsToCurrentReply(message)) {
          // Text deltas can split credentials across frames. Persist only the
          // complete assistant message after the durable redactor sees it whole.
          ensureTurnStarted();
        } else if (message.type === 'result' && matchesCurrent(message)) {
          ensureTurnStarted();
          const turn = current;
          const outcome = ['aborted_streaming', 'aborted_tools'].includes(message.terminal_reason)
            ? 'turn.interrupted' : message.subtype === 'success' && !message.is_error ? 'turn.completed' : 'turn.failed';
          const result = boundedText(message.result);
          emit(outcome, 'provider', { subtype: String(message.subtype || ''), terminalReason: String(message.terminal_reason || ''), result }, turn);
          current = null;
          ready = true;
          emit('session.ready');
        }
      }
      failStream('sdk_stream_ended');
    } catch {
      failStream('sdk_stream_failed');
    }
  })();

  function failStream(code) {
    if (current) emit('turn.failed', 'observation', { code }, current);
    current = null;
    pending = null;
    failed = true;
    ready = false;
    emit('agent.error', 'observation', { code });
    emit('session.disconnected', 'bridgectl');
    try { sdk.close(); } catch {}
    // Give the Go poller time to persist terminal events before the managed
    // process exits and Supervisor records process termination.
    setTimeout(() => { if (server.listening) server.close(); }, 5000).unref();
  }

  const server = createServer(async (req, res) => {
    if (req.headers.authorization !== `Bearer ${token}`) return json(res, 401, { code: 'unauthorized' });
    try {
      const url = new URL(req.url, 'http://127.0.0.1');
      if (req.method === 'GET' && url.pathname === '/health') return json(res, 200, { ready, failed, sessionId, activeTurnId: current?.turnId || '' });
      if (req.method === 'GET' && url.pathname === '/events') {
        const after = Number(url.searchParams.get('after') || 0);
        if (!Number.isSafeInteger(after) || after < 0) return json(res, 400, { code: 'invalid_cursor' });
        return json(res, 200, { events: events.filter(e => e.sequence > after).slice(0, 64), oldest, last: sequence, gap: after < oldest - 1 || after > sequence });
      }
      if (req.method === 'GET' && url.pathname === '/pending') return json(res, 200, { request: pending ? Object.fromEntries(Object.entries(pending).filter(([k]) => k !== 'resolve')) : null });
      if (req.method !== 'POST') return json(res, 404, { code: 'not_found' });
      const input = await readBody(req);
      if (url.pathname === '/prompt') {
        if (!ready || current || pending) return json(res, 409, { code: 'busy' });
        if (typeof input.content !== 'string' || !input.content.trim() || input.content.length > 16384 || typeof input.promptId !== 'string' || typeof input.taskId !== 'string') return json(res, 400, { code: 'invalid_prompt' });
        current = { turnId: randomUUID(), promptId: input.promptId, taskId: input.taskId, started: false, attributed: false, toolUses: new Set() };
        ready = false;
        push(input);
        emit('prompt.delivered', 'bridgectl');
        return json(res, 200, { turnId: current.turnId, providerAcknowledged: false });
      }
      if (url.pathname === '/answer' || url.pathname === '/decision') {
        if (!pending || pending.id !== input.requestId || pending.revision !== input.revision || pending.digest !== input.digest) return json(res, 409, { code: 'stale_request' });
        if (url.pathname === '/answer') {
          if (pending.type !== 'input' || !Array.isArray(input.answers) || input.answers.length < 1 || (!pending.multipleChoice && input.answers.length !== 1) || input.answers.some(x => typeof x !== 'string' || !x.trim() || x.length > 16384 || (!pending.freeTextSupported && !pending.choices.includes(x)))) return json(res, 400, { code: 'invalid_answer' });
          pending.resolve({ answers: input.answers });
        } else {
          if (pending.type !== 'approval' || !pending.availableDecisions.includes(input.decision)) return json(res, 400, { code: 'unsupported_decision' });
          pending.resolve({ decision: input.decision });
        }
        return json(res, 200, { delivered: true, providerAcknowledged: false });
      }
      if (url.pathname === '/interrupt') {
        if (!current || current.turnId !== input.turnId) return json(res, 409, { code: 'stale_turn' });
        const turn = current;
        await sdk.interrupt();
        return json(res, 200, { providerAccepted: true, turnId: turn.turnId });
      }
      return json(res, 404, { code: 'not_found' });
    } catch (error) { return json(res, 400, { code: 'bad_request', message: String(error?.message || error).slice(0, 256) }); }
  });
  return { server, close() { push(null); sdk.close(); server.close(); }, inspect() { return { ready, pending, events }; } };
}

if (process.env.BRIDGECTL_CLAUDE_SDK_PORT) {
  const root = process.env.BRIDGECTL_CLAUDE_SDK_MODULE_ROOT;
  const token = process.env.BRIDGECTL_CLAUDE_SDK_TOKEN;
  const port = Number(process.env.BRIDGECTL_CLAUDE_SDK_PORT);
  const cwd = process.env.BRIDGECTL_CLAUDE_SDK_CWD;
  if (!root || !token || !Number.isInteger(port) || !cwd || (!process.env.ANTHROPIC_API_KEY && !process.env.CLAUDE_CODE_USE_BEDROCK && !process.env.CLAUDE_CODE_USE_VERTEX)) {
    process.stderr.write('Claude SDK adapter requires an SDK module root and API-billed authentication\n');
    process.exit(2);
  }
  const require = createRequire(resolve(root, 'package.json'));
  const { query } = await import(require.resolve('@anthropic-ai/claude-agent-sdk'));
  const sdkOptions = JSON.parse(process.env.BRIDGECTL_CLAUDE_SDK_OPTIONS || '{}');
  const adapter = createAdapter({ query, cwd, token, permissionMode: process.env.BRIDGECTL_CLAUDE_PERMISSION_MODE || 'default', sdkOptions });
  adapter.server.listen(port, '127.0.0.1');
  process.on('SIGTERM', () => adapter.close());
}
