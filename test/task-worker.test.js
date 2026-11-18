import test from 'node:test';
import assert from 'node:assert/strict';
import {mkdtemp, mkdir, readFile, writeFile, rm} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {EventEmitter, once} from 'node:events';
import {createHash} from 'node:crypto';
import {execFileSync} from 'node:child_process';
import {stoppedSummary, scopeQuestion, serveControl} from '../src/task-worker.js';
import {DatabaseSync} from 'node:sqlite';
import {workspace, cliOutput, contextTokens, spawnWithInputFile, workerRules, contextLimit, nativeSessionExists, brokerConnect, boundedTail, codexMcpArgs, mcpToolCalls, toolArguments, opencodeConfig, codexSessionModel, creditExhausted} from '../src/task-worker.js';

test('Turn text keeps its end within the byte bound', () => {
  assert.equal(boundedTail('short'), 'short');
  const text = 'ä'.repeat(5000) + 'conclusion';
  const tail = boundedTail(text);
  assert.ok(Buffer.byteLength(tail) <= 8000);
  assert.ok(tail.startsWith('…ä') && tail.endsWith('conclusion'));
});

test('stopped transcripts preserve the stop notice within the UTF-8 API bound', () => {
  const text = stoppedSummary('ä'.repeat(5000) + 'end');
  assert.ok(Buffer.byteLength(text) <= 8000);
  assert.ok(text.startsWith('Turn stopped on user request.'));
  assert.ok(text.endsWith('end'));
  assert.equal(stoppedSummary('No final report'), 'Turn stopped on user request.');
});

test('Worker rules lead with the Agent role and keep repository docs out of the assignment', () => {
  const saved = {...process.env};
  Object.assign(process.env, {TASK_NAME: 'triage', TASK_NAMESPACE: 'agents', AGENT_NAME: 'krtek',
    AGENT_INSTRUCTIONS: 'You administer the cluster.', AGENT_RESOURCE_PREFIX: 'krtek-'});
  try {
    const rules = workerRules();
    assert.match(rules, /^You are krtek, working on Task agents\/triage\. You administer the cluster\./);
    assert.match(rules, /reference material, not tasks/);
    assert.match(rules, /krtek-\*/);
  } finally { process.env = saved; }
});

test('Native session recovery sees retained state', async () => {
  const root = await mkdtemp(join(tmpdir(), 'agent-task-worker-'));
  try {
    await mkdir(join(root, 'home', '.claude', 'projects', 'repo'), {recursive: true});
    await writeFile(join(root, 'home', '.claude', 'projects', 'repo', 'session-1.jsonl'), '');
    assert.equal(await nativeSessionExists(root, 'claude', 'session-1'), true);
    assert.equal(await nativeSessionExists(root, 'claude', 'missing'), false);
  } finally { await rm(root, {recursive: true, force: true}); }
});

test('Context ceiling defaults per backend and accepts an override', () => {
  const saved = process.env.AGENT_CONTEXT_TOKENS;
  try {
    delete process.env.AGENT_CONTEXT_TOKENS;
    assert.equal(contextLimit('opencode'), 65536);
    assert.equal(contextLimit('claude'), 200000);
    process.env.AGENT_CONTEXT_TOKENS = '150000';
    assert.equal(contextLimit('claude'), 150000);
    process.env.AGENT_CONTEXT_TOKENS = '10';
    assert.equal(contextLimit('opencode'), 65536);
  } finally { if (saved === undefined) delete process.env.AGENT_CONTEXT_TOKENS; else process.env.AGENT_CONTEXT_TOKENS = saved; }
});

test('Worker logs in to RabbitMQ with its rotating ServiceAccount token', async () => {
  const root = await mkdtemp(join(tmpdir(), 'agent-broker-token-'));
  const saved = {...process.env};
  const tokenFile = join(root, 'token');
  process.env.AMQP_URL = 'amqp://broker.ns.svc:5672/%2F';
  process.env.AGENT_RABBITMQ_TOKEN_FILE = tokenFile;
  try {
    await writeFile(tokenFile, 'first.jwt\n');
    let connected;
    const secrets = [];
    const connection = Object.assign(new EventEmitter(), {updateSecret: async secret => { secrets.push(secret.toString()); }});
    await brokerConnect(async url => { connected = url; return connection; }, 10);
    assert.equal(connected, 'amqp://:first.jwt@broker.ns.svc:5672/%2F');
    await writeFile(tokenFile, 'second.jwt\n');
    await new Promise(resolve => setTimeout(resolve, 40));
    connection.emit('close');
    assert.equal(secrets.at(-1), 'second.jwt');
  } finally {
    process.env = saved;
    await rm(root, {recursive: true, force: true});
  }
});

test('Codex MCP overrides use bare server names', () => {
  assert.deepEqual(codexMcpArgs({agent_operator: {url: 'http://127.0.0.1:1234/mcp'}}),
    ['-c', 'mcp_servers.agent_operator.url="http://127.0.0.1:1234/mcp"']);
});

test('MCP calls are tracked from both CLIs with masked, bounded arguments', () => {
  const claude = mcpToolCalls('claude');
  assert.equal(claude.update({type: 'assistant', message: {content: [
    {type: 'tool_use', id: 't1', name: 'mcp__driftmower__query_logs', input: {namespace: 'agents', token: 'x'}},
    {type: 'tool_use', id: 't2', name: 'Bash', input: {command: 'ls'}}]}}), true);
  claude.update({type: 'assistant', parent_tool_use_id: 't9', message: {content: [{type: 'tool_use', id: 't3', name: 'mcp__devices__device_shell', input: {}}]}});
  claude.update({type: 'user', message: {content: [{type: 'tool_result', tool_use_id: 't1', is_error: true}]}});
  assert.deepEqual(claude.list(), [{server: 'driftmower', tool: 'query_logs', args: '{"namespace":"agents","token":"***"}', status: 'failed'}]);
  const codex = mcpToolCalls('codex');
  codex.update({type: 'item.started', item: {id: 'i1', type: 'mcp_tool_call', server: 'agent_operator', tool: 'set_task_title', arguments: {title: 'Watch'}, status: 'in_progress'}});
  codex.update({type: 'item.completed', item: {id: 'i1', type: 'mcp_tool_call', server: 'agent_operator', tool: 'set_task_title', arguments: {title: 'Watch'}, status: 'completed'}});
  assert.deepEqual(codex.list(), [{server: 'agent_operator', tool: 'set_task_title', args: '{"title":"Watch"}', status: 'done'}]);
  const opencode = mcpToolCalls('opencode', ['agent', 'agent_operator']);
  assert.equal(opencode.update({type: 'tool_use', part: {type: 'tool', tool: 'bash', callID: 'c0', state: {status: 'completed', input: {command: 'ls'}}}}), false);
  opencode.update({type: 'tool_use', part: {type: 'tool', tool: 'agent_operator_set_task_title', callID: 'c1', state: {status: 'completed', input: {title: 'Watch'}}}});
  assert.deepEqual(opencode.list(), [{server: 'agent_operator', tool: 'set_task_title', args: '{"title":"Watch"}', status: 'done'}]);
  assert.equal(toolArguments({text: 'x'.repeat(600)}).length, 500);
});

test('OpenCode gets the model server and MCPs without the key', () => {
  const config = opencodeConfig({agent_operator: {type: 'http', url: 'http://127.0.0.1:1234/mcp'}}, 'gemma.gguf', 'http://llama:8080/v1');
  assert.equal(config.model, 'agent/gemma.gguf');
  assert.deepEqual(config.provider.agent.options, {baseURL: 'http://llama:8080/v1', apiKey: '{env:AGENT_MODEL_API_KEY}',
    headerTimeout: 10800000, chunkTimeout: 3600000});
  assert.deepEqual(config.mcp, {agent_operator: {type: 'remote', url: 'http://127.0.0.1:1234/mcp', enabled: true, timeout: 600000}});
  assert.deepEqual(config.provider.agent.models['gemma.gguf'].limit, {context: 65536, output: 8192});
});

test('OpenCode sessions are found in its database', async () => {
  const root = await mkdtemp(join(tmpdir(), 'agent-opencode-'));
  try {
    assert.equal(await nativeSessionExists(root, 'opencode', 'ses_1'), false);
    const dir = join(root, 'home', '.local', 'share', 'opencode');
    await mkdir(dir, {recursive: true});
    const db = new DatabaseSync(join(dir, 'opencode.db'));
    db.exec('CREATE TABLE session (id TEXT PRIMARY KEY)');
    db.prepare('INSERT INTO session (id) VALUES (?)').run('ses_1');
    db.close();
    assert.equal(await nativeSessionExists(root, 'opencode', 'ses_1'), true);
    assert.equal(await nativeSessionExists(root, 'opencode', 'ses_2'), false);
  } finally {
    await rm(root, {recursive: true, force: true});
  }
});

test('Codex reports the model of its latest turn from the session file', async () => {
  const root = await mkdtemp(join(tmpdir(), 'agent-codex-'));
  try {
    const dir = join(root, 'home', '.codex', 'sessions', '2026', '10', '24');
    await mkdir(dir, {recursive: true});
    await writeFile(join(dir, 'rollout-2026-10-24T10-00-00-thread-1.jsonl'), [
      {type: 'session_meta', payload: {id: 'thread-1'}},
      {type: 'turn_context', payload: {model: 'gpt-old'}},
      {type: 'turn_context', payload: {model: 'gpt-new'}},
    ].map(entry => JSON.stringify(entry)).join('\n') + '\n');
    assert.equal(await codexSessionModel(root, 'thread-1'), 'gpt-new');
    assert.equal(await codexSessionModel(root, 'missing'), '');
    assert.equal(await codexSessionModel(root, '../x'), '');
  } finally {
    await rm(root, {recursive: true, force: true});
  }
});

test('Provider credit failures exclude transient limits and connectivity errors', () => {
  for (const message of ['Credit balance is too low', 'insufficient_quota', 'insufficient credits', 'billing_hard_limit_reached', 'You exceeded your current quota']) assert.equal(creditExhausted(message), true, message);
  for (const message of ['rate_limit_error', 'Too many requests', 'Connection timed out', 'overloaded_error', 'invalid_api_key']) assert.equal(creditExhausted(message), false, message);
});


test('Native CLI stdin preserves a queued prompt larger than the OS argument limit', async () => {
  const root = await mkdtemp(join(tmpdir(), 'agent-large-prompt-'));
  try {
    const prompt = 'Queued alert: ä\n'.repeat(50000);
    const input = join(root, 'prompt.txt');
    await writeFile(input, prompt, {mode: 0o600});
    const child = spawnWithInputFile(process.execPath, ['--input-type=module', '-e',
      "import {readFileSync} from 'node:fs'; import {createHash} from 'node:crypto'; process.stdout.write(createHash('sha256').update(readFileSync(0)).digest('hex'));"], input, {cwd: root});
    const output = [];
    child.stdout.on('data', chunk => output.push(chunk));
    const [code] = await once(child, 'close');
    assert.equal(code, 0);
    assert.equal(Buffer.concat(output).toString(), createHash('sha256').update(prompt).digest('hex'));
  } finally { await rm(root, {recursive: true, force: true}); }
});

test('Stop finishes CLI observation promptly even when the subprocess cannot be signaled', async () => {
  const root = await mkdtemp(join(tmpdir(), 'agent-stop-'));
  let child, output;
  try {
    const input = join(root, 'prompt.txt'); await writeFile(input, 'Prompt');
    child = spawnWithInputFile(process.execPath, ['-e', "console.log('partial answer');setInterval(()=>{},1000)"], input, {cwd: root});
    const controller = new AbortController(); output = cliOutput(child, controller.signal);
    const received = [];
    for await (const line of output.lines) { received.push(line); controller.abort(); }
    assert.deepEqual(received, ['partial answer']);
    assert.equal(await output.exitCode(), 0);
    assert.equal(child.exitCode, null, 'cancellation must not depend on subprocess exit');
  } finally {
    output?.close();
    if (child?.exitCode === null) { child.kill('SIGKILL'); await once(child, 'close'); }
    await rm(root, {recursive: true, force: true});
  }
});


test('Context size includes separate cached input without double-counting Codex cache', () => {
  assert.equal(contextTokens('opencode', {input_tokens: 100, cache_read_input_tokens: 200, cache_creation_input_tokens: 50}), 350);
  assert.equal(contextTokens('claude', {input_tokens: 100, cache_read_input_tokens: 200}), 300);
  assert.equal(contextTokens('codex', {input_tokens: 300, cached_input_tokens: 200}), 300);
  assert.equal(contextTokens('opencode', {}), undefined);
  assert.equal(contextTokens('opencode', {input_tokens: 0}), 0);
});


test('Fresh workspace setup starts an empty repository without a configured one', async () => {
  const root = await mkdtemp(join(tmpdir(), 'agent-workspace-'));
  const saved = {...process.env};
  try {
    process.env.HOME = join(root, 'home');
    process.env.AGENT_NAME = 'developer';
    delete process.env.AGENT_REPOSITORY;
    const calls = [];
    const command = async (name, args) => { calls.push(args[0]); execFileSync(name, args, {env: process.env, stdio: 'pipe'}); };
    const repo = await workspace(root, 'test-task', command);
    assert.ok(!calls.includes('clone'));
    assert.match(await readFile(join(repo, '.git', 'HEAD'), 'utf8'), /task\/test-task/);
    assert.ok((await readFile(join(root, 'home', '.gitconfig'), 'utf8')).includes('[user]'));
    calls.length = 0;
    await workspace(root, 'test-task', command);
    assert.ok(!calls.includes('init'));
  } finally {
    for (const key of Object.keys(process.env)) if (!(key in saved)) delete process.env[key];
    Object.assign(process.env, saved);
    await rm(root, {recursive: true, force: true});
  }
});

test('vague objectives request scope, including editable MCP context', () => {
  for (const body of ['Test', 'Goal:\nTest\n\nAvailable MCP servers:\n- browser: browser tools', '']) {
    assert.match(scopeQuestion({type: 'objective', body}), /What should I test or change/);
  }
  assert.equal(scopeQuestion({type: 'objective', body: 'Test login using the browser and report failures'}), '');
  assert.equal(scopeQuestion({type: 'chat', body: 'Test'}), '');
});

test('a slow MCP probe cannot block Stop on the control queue', async () => {
  const controller = new AbortController(); let stopped = false, ready = false, acked = 0;
  const messages = [{type: 'mcp_probe', podUid: 'pod', messageId: 'a'.repeat(32)}, {type: 'stop', podUid: 'pod', receivedAt: 42}];
  const channel = {assertQueue: async () => {}, get: async () => ({content: Buffer.from(JSON.stringify(messages.shift()))}),
    ack: () => { acked++; }, deleteQueue: async () => {}, close: async () => {}};
  await serveControl({createChannel: async () => channel}, 'task', 'pod', controller.signal,
    value => { stopped = value; controller.abort(); }, '/unused', () => { ready = true; },
    {probe: () => new Promise(() => {}), prompt: async () => {}});
  assert.equal(ready, true); assert.equal(stopped, 42); assert.equal(acked, 2);
});
