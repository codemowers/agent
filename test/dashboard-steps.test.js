import {test} from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {runInNewContext} from 'node:vm';

const source = readFileSync(new URL('../operator/internal/api/public/index.html', import.meta.url), 'utf8');
const slice = (from, to) => source.slice(source.indexOf(from), source.indexOf(to));
const history = slice('function orderedActivities(', '// Expanded thinking');
const tools = slice('function toolArguments(', 'function toolDetail(');

test('history marks each model call and compaction as a step with its usage', () => {
  const taskHistories = new Map([['team/task', {chat: {entries: [
    {event: {type: 'activity', state: 'working', turn_id: 't', at: '2026-11-19T06:00:00Z'}},
    {event: {type: 'usage', turn_id: 't', at: '2026-11-19T06:00:30Z', metrics: {outputTokens: 120}}},
    {event: {type: 'thinking', turn_id: 't', text: 'Plan'}},
    {event: {type: 'tool', turn_id: 't', id: 'a', name: 'bash', state: 'running', arguments: {command: 'ls'}}},
    {event: {type: 'tool', turn_id: 't', id: 'a', name: 'bash', state: 'done', arguments: {command: 'ls'}}},
    {event: {type: 'activity', state: 'compacting', turn_id: 't'}},
    {event: {type: 'system', turn_id: 't', text: 'Session compacted'}},
  ]}}]]);
  const {orderedActivities} = runInNewContext(`${history}\n({orderedActivities});`, {taskHistories, currentTurn: () => null});
  const items = orderedActivities({namespace: 'team', name: 'task', objective: 'x'});
  assert.equal(items.map(item => item.type).join(','), 'step,thinking,tool,step,system');
  assert.equal(items[0].metrics.outputTokens, 120);
  assert.equal(items[0].endedAt, '2026-11-19T06:00:30Z');
  assert.equal(items[2].state, 'done');
  assert.equal(items[3].compaction, true);
});

test('tool rows summarize structured, live and cut-off arguments', () => {
  const {toolArguments, toolSummary} = runInNewContext(`${tools}\n({toolArguments, toolSummary});`);
  const live = toolArguments('{"command":"cd /repo\\nnpm test"}');
  assert.equal(toolSummary('bash', live), 'cd /repo');
  assert.equal(toolSummary('write_file', toolArguments({path: 'src/app.js', content: 'x'})), 'src/app.js');
  assert.equal(toolSummary('read_file', toolArguments({path: '/workspace/repo/operator/worker/main.go'})), 'main.go · /workspace/repo/operator/worker/main.go');
  assert.equal(toolSummary('server__read_file', toolArguments({filename: 'README.md'})), 'README.md');
  // Logs written before structured arguments hold a cut-off JSON string.
  const old = toolArguments('{"command":"cd /tmp && npm pi');
  assert.equal(old.value, '{"command":"cd /tmp && npm pi');
  assert.equal(toolSummary('mcp__x', toolArguments({name: 'filedrop', limit: 5, nested: {a: 1}})), 'name=filedrop limit=5');
});

test('long one-line shell commands break only where bash accepts a newline', () => {
  const fn = source.slice(source.indexOf('function formatShell('), source.indexOf('function toolDetail('));
  const {formatShell} = runInNewContext(`${fn}\n({formatShell});`);
  assert.equal(formatShell('cd /workspace/repo && npm ci --no-audit 2>&1 | tail -20; git status --short || echo "no git repository here"'),
    'cd /workspace/repo &&\n  npm ci --no-audit 2>&1 |\n  tail -20;\ngit status --short ||\n  echo "no git repository here"');
  // Operators inside quotes, substitutions and groups stay put.
  assert.equal(formatShell('echo "a && b; c | d" && TOKEN=$(curl -s https://x.example | jq -r .t) && (cd /tmp; ls) | wc -l'),
    'echo "a && b; c | d" &&\n  TOKEN=$(curl -s https://x.example | jq -r .t) &&\n  (cd /tmp; ls) |\n  wc -l');
  for (const unsafe of [
    'cat <<EOF > a.txt && echo done && echo more and more text to pass the length check',
    'ls && echo hi # a comment with && inside that would change meaning when split here',
    'case "$x" in a) echo a;; b) echo b;; esac && echo after the case statement is finished',
    'short && cmd',
  ]) assert.equal(formatShell(unsafe), unsafe);
});

test('a new Task shows its objective once while it is still pending', () => {
  const {orderedActivities} = runInNewContext(`${history}\n({orderedActivities});`, {taskHistories: new Map(), currentTurn: () => null});
  const items = orderedActivities({namespace: 'team', name: 'task', objective: 'Triage alerts', createdAt: '2026-11-19T09:12:00Z',
    pendingInputs: [{id: 'objective', actor: 'Objective', text: 'Triage alerts', at: '2026-11-19T09:12:01Z'}]});
  assert.equal(items.length, 1);
  assert.equal(items[0].text, 'Triage alerts');
});
