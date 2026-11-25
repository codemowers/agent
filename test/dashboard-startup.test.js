import {test} from 'node:test';
import assert from 'node:assert/strict';
import {execFile} from 'node:child_process';
import {promisify} from 'node:util';
import {mkdir, mkdtemp, readFile, rm, writeFile} from 'node:fs/promises';
import {join} from 'node:path';
import {fileURLToPath, pathToFileURL} from 'node:url';

const exec = promisify(execFile);
const root = fileURLToPath(new URL('../', import.meta.url));
const publicDir = join(root, 'operator/internal/api/public');

test('dashboard startup processes Tasks after rendering webhook and device setup', async t => {
  try { await exec('google-chrome', ['--version']); }
  catch (error) {
    if (error.code === 'ENOENT') return t.skip('headless Chrome is not installed');
    throw error;
  }
  await mkdir(join(root, '.tmp'), {recursive: true});
  const dir = await mkdtemp(join(root, '.tmp/dashboard-startup-'));
  t.after(() => rm(dir, {recursive: true, force: true}));
  let page = await readFile(join(publicDir, 'index.html'), 'utf8');
  page = page.replace(/src="\/([^"<>]+\.js)"/g, (_, name) => `src="${pathToFileURL(join(publicDir, name)).href}"`);
  const start = page.lastIndexOf('initializeAuth().then(');
  const end = page.indexOf('</script>', start);
  assert.ok(start > 0 && end > start);
  const fixture = `
    (async () => {
      localStorage.setItem('agent-operator-active-agent', 'matmlazi|agents');
      oidc = {webhookEnabled: true, devicesEnabled: true};
      const fixtureAgent = {name: 'matmlazi', namespace: 'agents', canPrompt: true, canSuspend: true, forges: []};
      const fixtureTasks = ['pastebin-replica-test', 'existing-task'].map(name => ({name, namespace: 'agents', agentName: 'matmlazi', phase: 'Waiting'}));
      apiFetch = async path => ({ok: true, json: async () => path === '/api/agents' ? [fixtureAgent] : path === '/api/tasks' ? fixtureTasks : {models: []}});
      await load();
      const loaded = tasks.length, rendered = document.querySelectorAll('#taskList .task-item').length;
      if (loaded !== 2 || rendered !== 2) throw new Error('Tasks loaded=' + loaded + ', rendered=' + rendered + ', error=' + document.getElementById('authStatus').textContent);
      if (document.getElementById('activeAgentSelect').value !== 'matmlazi|agents') throw new Error('Selected Agent changed');
      if (!document.getElementById('agentWebhookSetup').textContent.includes('Gitea webhook setup')) throw new Error('Webhook setup did not render');
      if (!document.getElementById('agentWebhookSetup').textContent.includes('Device agent setup')) throw new Error('Device setup did not render');
      renderDetail({...fixtureTasks[0], completed: true, lastTurn: {metrics: {contextTokens: 34550, contextLimit: 157286, modelContext: 262144}}});
      const stats = document.querySelector('.turn-stats').textContent;
      if (!stats.includes('Compaction threshold ' + (157286).toLocaleString() + ' tokens')) throw new Error('Saved compaction threshold disappeared after the turn');
      if (!stats.includes((262144).toLocaleString())) throw new Error('Saved model capacity disappeared after the turn');
      turnTabs.set('agents/pastebin-replica-test', 'context');
      contextViews.set('agents/pastebin-replica-test/', {revision: 1, data: {model: 'example', at: '2026-11-25T10:00:00Z', system: [{type: 'text', text: 'System instructions'}], tools: [], messages: [{role: 'user', content: [{type: 'text', text: 'Previous execution summary:\\nSaved decisions <img src=x onerror=alert(1)>'}]}, {role: 'user', content: [{type: 'tool_result', tool_use_id: 'read', content: 'Inspected file contents'}]}]}});
      renderDetail({...fixtureTasks[0], completed: true});
      if (![...document.querySelectorAll('.chat-tabs button')].some(button => button.textContent === 'Context')) throw new Error('Context tab is missing');
      const contextText = document.querySelector('.chat-history').textContent;
      if (!contextText.includes('Compaction summary') || !contextText.includes('Inspected file contents')) throw new Error('Context did not render its summary and tool output');
      if (document.querySelector('.chat-history img')) throw new Error('Context text became executable HTML');
      if (!document.getElementById('promptInput') || document.getElementById('promptInput').disabled) throw new Error('Completed Task cannot accept chat');
      if (document.querySelector('.btn-send').disabled) throw new Error('Completed Task Send is disabled');
      sidebarToggle.click();
      if (mobileSidebar.matches) {
        if (!document.body.classList.contains('sidebar-open') || !document.getElementById('detail').inert) throw new Error('Mobile drawer did not open');
        document.getElementById('sidebarClose').click();
        if (document.body.classList.contains('sidebar-open') || document.getElementById('detail').inert) throw new Error('Mobile drawer did not close');
      } else {
        if (!document.body.classList.contains('sidebar-collapsed')) throw new Error('Task menu did not collapse');
        if (getComputedStyle(document.querySelector('.task-label')).display !== 'none') throw new Error('Collapsed task labels remain visible');
        if (document.querySelector('.task-item').getAttribute('aria-label') === null) throw new Error('Task bubbles have no accessible name');
        sidebarToggle.click();
        if (document.body.classList.contains('sidebar-collapsed')) throw new Error('Task menu did not expand');
      }
      document.body.dataset.startup = 'passed';
    })().catch(error => { document.body.dataset.startupFailure = error.message; });
  `;
  const file = join(dir, 'index.html');
  await writeFile(file, page.slice(0, start) + fixture + page.slice(end));
  for (const width of [1280, 600]) {
    const {stdout} = await exec('google-chrome', ['--headless', '--no-sandbox', '--disable-gpu', '--disable-background-networking', '--no-first-run', '--no-default-browser-check', `--window-size=${width},900`, `--user-data-dir=${join(dir, `profile-${width}`)}`, '--virtual-time-budget=2000', '--dump-dom', pathToFileURL(file).href], {maxBuffer: 2 << 20, timeout: 20000});
    const body = stdout.match(/<body[^>]*>/)?.[0] || 'missing body';
    assert.match(body, /data-startup="passed"/, body);
    assert.doesNotMatch(body, /data-startup-failure=/, body);
  }
});
