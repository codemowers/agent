import {test} from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {runInNewContext} from 'node:vm';

const source = readFileSync(new URL('../operator/internal/api/public/index.html', import.meta.url), 'utf8');
const functions = source.slice(source.indexOf('function currentTurn('), source.indexOf('function renderTurnStats('));

test('dashboard reserves Working for a live model request in the current Pod', () => {
  const turnTexts = new Map();
  const {taskBusy} = runInNewContext(`${functions}\n({taskBusy});`, {turnTexts});
  const task = {namespace: 'team', name: 'task', workerPod: 'worker', workerPodUid: 'pod-uid', phase: 'Pending'};
  assert.equal(taskBusy(task), 'Starting Pod…');
  task.phase = 'Running';
  assert.equal(taskBusy(task), 'Starting runtime…');
  for (const [activity, label] of [['starting_runtime', 'Starting runtime…'], ['working', 'Working'], ['tools', 'Running tools'], ['processing', 'Processing response'], ['compacting', 'Compacting context']]) {
    turnTexts.set('team/task', {turn: 'pod-uid', activity});
    assert.equal(taskBusy(task), label);
  }
  turnTexts.set('team/task', {turn: 'pod-uid', activity: 'working', connected: false});
  assert.equal(taskBusy(task), 'Reconnecting to runtime…');
  turnTexts.set('team/task', {turn: 'pod-uid', activity: 'working', done: true});
  assert.equal(taskBusy(task), 'Finishing turn…');
  turnTexts.set('team/task', {turn: 'old-pod', activity: 'working'});
  assert.equal(taskBusy(task), 'Starting runtime…');
  task.phase = 'Waiting';
  assert.equal(taskBusy(task), '');
  task.phase = 'Pending'; task.suspended = true;
  assert.equal(taskBusy(task), 'Stopping Pod…');
});

test('completed build replaces a stale live Starting deploy snapshot with its saved failure and logs', () => {
  const turnTexts = new Map(), taskHistories = new Map();
  const {buildView, taskBusy} = runInNewContext(`${functions}\n({buildView, taskBusy});`, {turnTexts, taskHistories});
  const task = {namespace: 'team', name: 'task', workerPod: 'worker', workerPodUid: 'pod-uid', phase: 'Running', lastBuild: {state: 'blocked', error: 'PVC needs a StorageClass'}};
  turnTexts.set('team/task', {turn: 'pod-uid', buildState: 'running', build: ['Starting deploy…']});
  taskHistories.set('team/task', {chat: {entries: [
    {event: {type: 'build', turn_id: 'old-pod', text: 'Old successful build'}},
    {event: {type: 'build', turn_id: 'pod-uid', text: 'Admission denied PVC'}},
  ]}});
  assert.equal(buildView(task).state, 'running');
  assert.equal(buildView(task).error, '');
  task.lastTurn = {completedAt: '2026-11-18T17:22:39Z'};
  assert.equal(buildView(task).state, 'blocked');
  assert.equal(buildView(task).error, 'PVC needs a StorageClass');
  assert.equal(buildView(task).text, 'Admission denied PVC');
  assert.equal(taskBusy(task), 'Finishing turn…');
  task.phase = 'Waiting';
  assert.equal(buildView(task).state, 'blocked');
  assert.equal(taskBusy(task), '');
  task.phase = 'Running'; task.workerPodUid = 'new-pod'; task.lastTurn = {};
  assert.equal(buildView(task).state, 'blocked');
  assert.equal(buildView(task).text, 'Admission denied PVC');
});
