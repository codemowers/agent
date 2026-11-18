import test from 'node:test';
import assert from 'node:assert/strict';
import {mkdtemp, mkdir, writeFile, rm} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {reportPrompt} from '../src/task-worker.js';

test('prompt inspection returns the exact saved prompt and rejects traversal or credential redirects', async () => {
  const root = await mkdtemp(join(tmpdir(), 'agent-inspect-'));
  const previous = process.env.AGENT_OPERATOR_MCP_TOKEN_FILE;
  process.env.AGENT_OPERATOR_MCP_TOKEN_FILE = '/bound/operator/token';
  const message = {messageId: 'a'.repeat(32), turnId: '12345678-1234-1234-1234-123456789abc',
    callbackUrl: `http://[fd10::1]:8083/internal/prompt/${'a'.repeat(32)}`};
  let sent;
  const send = async (server, options) => { sent = {server, options}; return new Response(null, {status: 204}); };
  try {
    await mkdir(join(root, 'executions'));
    const prompt = 'Follow these instructions\n\nExact unicode: ä\n';
    await writeFile(join(root, 'executions', message.turnId + '.prompt.txt'), prompt);
    await reportPrompt(root, message, send);
    assert.equal(sent.options.body.toString(), prompt);
    assert.equal(sent.options.headers['Content-Length'], String(Buffer.byteLength(prompt)));
    assert.equal(sent.server.tokenFile, '/bound/operator/token');
    assert.equal(sent.options.redirect, 'error');
    for (const change of [{turnId: '../../credentials'}, {callbackUrl: 'https://evil.example/token'},
      {callbackUrl: 'http://127.0.0.1:8083/mcp'}, {messageId: '../request'}]) {
      await assert.rejects(reportPrompt(root, {...message, ...change}, send));
    }
    await reportPrompt(root, {...message, turnId: '00000000-0000-0000-0000-000000000000'}, send);
    assert.equal(sent.options.headers['X-Agent-Prompt-Status'], 'missing');
    assert.equal(sent.options.body.length, 0);
  } finally {
    if (previous === undefined) delete process.env.AGENT_OPERATOR_MCP_TOKEN_FILE;
    else process.env.AGENT_OPERATOR_MCP_TOKEN_FILE = previous;
    await rm(root, {recursive: true, force: true});
  }
});
