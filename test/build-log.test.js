import {test} from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {runInNewContext} from 'node:vm';

const source = readFileSync(new URL('../operator/internal/api/public/build-log.js', import.meta.url), 'utf8');
const parse = text => JSON.parse(JSON.stringify(runInNewContext(`${source}\nansiLogSegments(input);`, {window: {}, input: text})));

test('Kaniko color and reset codes become colored spans without losing log text', () => {
  const parts = parse('\x1b[36mINFO\x1b[0m compiling\n\x1b[1;31mERROR\x1b[22;39m plain');
  assert.equal(parts.map(part => part.text).join(''), 'INFO compiling\nERROR plain');
  assert.equal(parts[0].style.color, '#56b6c2');
  assert.deepEqual(parts[1].style, {});
  assert.equal(parts[2].style.fontWeight, '700');
  assert.equal(parts[2].style.color, '#e06c75');
  assert.deepEqual(parts[3].style, {});
});

test('extended colors work while terminal commands and OSC links are discarded', () => {
  const parts = parse('\x1b[38;5;196mred\x1b[48;2;10;20;30m background\x1b[0m\x1b]8;;https://example.test\x07link\x1b]8;;\x07\x1b[2J<img onerror=alert(1)>');
  assert.equal(parts[0].style.color, 'rgb(255, 0, 0)');
  assert.equal(parts[1].style.backgroundColor, 'rgb(10, 20, 30)');
  assert.equal(parts.map(part => part.text).join(''), 'red backgroundlink<img onerror=alert(1)>');
  assert.deepEqual(parts.at(-1).style, {});
});
