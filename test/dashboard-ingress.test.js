import {test} from 'node:test';
import assert from 'node:assert/strict';
import {execFile} from 'node:child_process';
import {promisify} from 'node:util';
import {readFile} from 'node:fs/promises';
import {fileURLToPath} from 'node:url';

const exec = promisify(execFile);
const root = fileURLToPath(new URL('../', import.meta.url));

test('every dashboard script has an exact public Ingress route', async t => {
  let stdout;
  try {
    ({stdout} = await exec('helm', ['template', 'agent-operator', 'chart', '--namespace', 'harness', '--set', 'operator.apiResource=https://operator.example/api', '--set', 'builder.registryHost=registry.example', '--show-only', 'templates/operator-deployment.yaml'], {cwd: root}));
  } catch (error) {
    if (error.code === 'ENOENT') return t.skip('Helm is not installed');
    throw error;
  }
  const page = await readFile(new URL('../operator/internal/api/public/index.html', import.meta.url), 'utf8');
  const scripts = [...page.matchAll(/<script\s+src="(\/[^"<>]+)"/g)].map(match => match[1]);
  assert.ok(scripts.length > 0);
  for (const script of scripts) {
    const escaped = script.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
    assert.match(stdout, new RegExp(`path: ${escaped}\\s+pathType: Exact`), `Missing exact Ingress route for ${script}`);
  }
  assert.doesNotMatch(stdout, /path: \/\s+pathType: Prefix/, 'Static assets must not expose the entire API port');
});
