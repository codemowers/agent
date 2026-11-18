import test from 'node:test';
import assert from 'node:assert/strict';
import {openCodeView} from '../src/opencode-live.js';
import agentLive from '../src/opencode-live-plugin.js';

const message = (id, role, sessionID = 'main') => ({type: 'message.updated', properties: {info: {id, role, sessionID}}});
const part = (id, type, text = '', sessionID = 'main', messageID = 'assistant') => ({
  type: 'message.part.updated', properties: {part: {id, type, text, sessionID, messageID}}});
const delta = (partID, text, sessionID = 'main', messageID = 'assistant') => ({type: 'message.part.delta',
  properties: {sessionID, messageID, partID, field: 'text', delta: text}});

test('native hook forwards partial assistant events without user text or tool results', async () => {
  const lines = [];
  const hook = await agentLive({}, {write: line => lines.push(JSON.parse(line))});
  {
    await hook.event({event: message('user', 'user')});
    await hook.event({event: part('private', 'text', 'user secret', 'main', 'user')});
    await hook.event({event: message('assistant', 'assistant')});
    await hook.event({event: part('text', 'text')});
    await hook.event({event: delta('text', 'Partial')});
    await hook.event({event: {type: 'message.part.updated', properties: {part: {
      id: 'tool', type: 'tool', sessionID: 'main', messageID: 'assistant', tool: 'query_logs',
      state: {status: 'completed', input: {namespace: 'demo'}, output: 'private result'},
    }}}});
  }
  const serialized = JSON.stringify(lines);
  assert.ok(serialized.includes('Partial'));
  assert.ok(!serialized.includes('user secret'));
  assert.ok(!serialized.includes('private result'));
  assert.equal(lines.at(-1).event.properties.part.state.status, 'completed');
});

test('main assistant text and thinking are visible before their parts complete', () => {
  const view = openCodeView('main');
  view.update(message('assistant', 'assistant'));
  view.update(part('think', 'reasoning'));
  assert.equal(view.update(delta('think', 'Investigating')).thinking, 'Investigating');
  view.update(part('text', 'text'));
  const partial = view.update(delta('text', 'Found '));
  assert.equal(partial.text, 'Found ');
  assert.equal(partial.thinking, 'Investigating');
  assert.equal(view.update(delta('text', 'the cause')).text, 'Found the cause');
  assert.equal(view.complete({id: 'text', type: 'text', text: 'Found the cause.', sessionID: 'main'}).text, 'Found the cause.');
});

test('user prompts, child sessions and non-text deltas never enter the main display', () => {
  const view = openCodeView();
  assert.equal(view.update({type: 'session.created', properties: {info: {id: 'child', parentID: 'parent'}}}), undefined);
  assert.equal(view.update({type: 'session.created', properties: {info: {id: 'main'}}}).sessionID, 'main');
  view.update(message('user', 'user'));
  assert.equal(view.update(part('input', 'text', 'private prompt', 'main', 'user')), undefined);
  view.update(message('child-message', 'assistant', 'child'));
  assert.equal(view.update(part('child-part', 'reasoning', 'child reasoning', 'child', 'child-message')), undefined);
  assert.equal(view.update(delta('child-part', 'more', 'child', 'child-message')), undefined);
  view.update(message('assistant', 'assistant'));
  view.update(part('text', 'text'));
  assert.equal(view.update({...delta('text', 'secret'), properties: {...delta('text', 'secret').properties, field: 'output'}}), undefined);
  assert.equal(view.update(delta('text', 'visible')).text, 'visible');
});

test('tool activity is main-session scoped and streamed text stays byte bounded', () => {
  const view = openCodeView('main');
  view.update(message('assistant', 'assistant'));
  const tool = {id: 'tool', type: 'tool', sessionID: 'main', messageID: 'assistant', tool: 'driftmower_query_logs', state: {status: 'running', input: {namespace: 'demo'}}};
  assert.equal(view.update({type: 'message.part.updated', properties: {part: tool}}).tool, tool);
  view.update(part('text', 'text'));
  const text = view.update(delta('text', 'ä'.repeat(6000) + 'end')).text;
  assert.ok(Buffer.byteLength(text) <= 8000);
  assert.ok(text.endsWith('end'));
});

