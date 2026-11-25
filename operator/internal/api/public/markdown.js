import {marked} from 'marked';
import DOMPurify from 'dompurify';
import hljs from 'highlight.js/lib/core';
import bash from 'highlight.js/lib/languages/bash';
import css from 'highlight.js/lib/languages/css';
import diff from 'highlight.js/lib/languages/diff';
import dockerfile from 'highlight.js/lib/languages/dockerfile';
import go from 'highlight.js/lib/languages/go';
import ini from 'highlight.js/lib/languages/ini';
import javascript from 'highlight.js/lib/languages/javascript';
import json from 'highlight.js/lib/languages/json';
import makefile from 'highlight.js/lib/languages/makefile';
import python from 'highlight.js/lib/languages/python';
import sql from 'highlight.js/lib/languages/sql';
import typescript from 'highlight.js/lib/languages/typescript';
import xml from 'highlight.js/lib/languages/xml';
import yaml from 'highlight.js/lib/languages/yaml';

for (const [name, language] of Object.entries({bash, css, diff, dockerfile, go, ini, javascript, json,
  makefile, python, sql, typescript, xml, yaml})) hljs.registerLanguage(name, language);

// File extensions and names the tool views highlight.
const languages = {sh: 'bash', bash: 'bash', css: 'css', diff: 'diff', patch: 'diff', dockerfile: 'dockerfile',
  go: 'go', ini: 'ini', toml: 'ini', env: 'ini', js: 'javascript', mjs: 'javascript', cjs: 'javascript',
  jsx: 'javascript', json: 'json', makefile: 'makefile', mk: 'makefile', py: 'python', sql: 'sql',
  ts: 'typescript', tsx: 'typescript', html: 'xml', xml: 'xml', svg: 'xml', yaml: 'yaml', yml: 'yaml'};

window.agentCodeLanguage = path => {
  const name = String(path || '').split('/').pop().toLowerCase();
  if (name === 'dockerfile' || name.endsWith('.dockerfile')) return 'dockerfile';
  if (name === 'makefile') return 'makefile';
  return languages[name.includes('.') ? name.split('.').pop() : ''] || '';
};

// Highlighted code as text inside sanitized spans; unknown languages stay plain.
window.renderAgentCode = (code, language) => {
  const pre = document.createElement('pre'); pre.className = 'code-view';
  const element = document.createElement('code');
  if (language && hljs.getLanguage(language)) {
    element.className = `hljs language-${language}`;
    element.innerHTML = DOMPurify.sanitize(hljs.highlight(String(code), {language, ignoreIllegals: true}).value,
      {ALLOWED_TAGS: ['span'], ALLOWED_ATTR: ['class']});
  } else element.textContent = String(code);
  pre.append(element);
  return pre;
};

window.renderAgentMarkdown = content => {
  const body = document.createElement('div');
  body.className = 'markdown';
  body.innerHTML = DOMPurify.sanitize(marked.parse(content || '', {gfm: true}), {
    ALLOWED_TAGS: ['p', 'br', 'hr', 'strong', 'em', 'del', 'blockquote', 'ul', 'ol',
      'li', 'pre', 'code', 'a', 'h1', 'h2', 'h3', 'h4', 'h5', 'h6', 'table',
      'thead', 'tbody', 'tr', 'th', 'td'],
    ALLOWED_ATTR: ['href', 'title', 'start', 'align'],
    ALLOW_DATA_ATTR: false,
    ALLOW_ARIA_ATTR: false,
  });
  for (const link of body.querySelectorAll('a[href]')) {
    // Model text can hold unparseable links such as https://<host>/; keep
    // their text and drop the link instead of failing the whole transcript.
    const protocol = URL.canParse(link.href) ? new URL(link.href).protocol : '';
    if (!['http:', 'https:'].includes(protocol)) {
      link.removeAttribute('href');
      continue;
    }
    link.target = '_blank';
    link.rel = 'noopener noreferrer';
  }
  return body;
};
