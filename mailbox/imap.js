import {readFile} from 'node:fs/promises';
import {ImapFlow} from 'imapflow';
import {createSentArchiveServer} from './sent-archive.js';
import {createMailListServer} from './list.js';

const env = process.env;
const required = name => {
  if (!env[name]) throw new Error(`${name} is required`);
  return env[name];
};
const namespace = required('AGENT_NAMESPACE');
const mailbox = required('MAILBOX_NAME');
const mailboxUID = required('MAILBOX_UID');
const folder = env.IMAP_FOLDER || 'INBOX';
export function parseHeaders(raw) {
  if (!Buffer.isBuffer(raw) || raw.length > 60 * 1024) return {};
  const headers = {};
  let current;
  for (const line of raw.toString('latin1').split(/\r?\n/)) {
    if (line === '') break;
    if (/^[ \t]/.test(line)) {
      if (current) {
        headers[current][headers[current].length - 1] += ` ${line.trim()}`;
        if (headers[current].at(-1).length > 4096) return {};
      }
      continue;
    }
    const colon = line.indexOf(':');
    if (colon < 1) { current = undefined; continue; }
    const name = line.slice(0, colon).toLowerCase();
    if (!/^[a-z0-9-]{1,80}$/.test(name)) { current = undefined; continue; }
    current = name;
    (headers[name] ||= []).push(line.slice(colon + 1).trim());
    if (Object.keys(headers).length > 128 || headers[name].length > 4 || headers[name].at(-1).length > 4096) return {};
  }
  return headers;
}

export function envelopeFor(uidValidity, uid, headers, checkpoint = false, threadId = '') {
  const event = {version: 1, namespace, mailbox, mailboxUID, folder,
    uidValidity: Number(uidValidity), uid: Number(uid), headers, checkpoint,
    threadId: typeof threadId === 'string' && threadId.length <= 256 ? threadId : ''};
  return event;
}

async function publish(uidValidity, uid, headers, checkpoint = false, threadId = '') {
  let event = envelopeFor(uidValidity, uid, headers, checkpoint, threadId);
  if (Buffer.byteLength(JSON.stringify(event)) > 64 * 1024) event = envelopeFor(uidValidity, uid, {}, checkpoint);
  const token = (await readFile(required('AGENT_INTAKE_TOKEN_FILE'), 'utf8')).trim();
  const url = `${required('AGENT_INTAKE_URL').replace(/\/$/, '')}/internal/v1/namespaces/${encodeURIComponent(namespace)}/mailboxes/${encodeURIComponent(mailbox)}/events`;
  const response = await fetch(url, {method: 'POST', redirect: 'error', signal: AbortSignal.timeout(30000), headers: {
    authorization: `Bearer ${token}`, 'content-type': 'application/json', 'user-agent': 'codemowers-agent (+https://github.com/codemowers/agent)'}, body: JSON.stringify(event)});
  await response.body?.cancel();
  if (response.status !== 202) throw new Error(`mail intake HTTP ${response.status}`);
}

async function run() {
  const port = Number(env.IMAP_PORT || 993);
  const tls = env.IMAP_TLS || 'auto';
  const useTLS = tls !== 'disabled';
  const secure = tls === 'implicit' || tls === 'auto' && port === 993;
  const client = new ImapFlow({host: required('IMAP_HOST'), port, secure,
    doSTARTTLS: useTLS && !secure, auth: {user: required('IMAP_USERNAME'), pass: required('IMAP_PASSWORD')},
    logger: false, maxIdleTime: 240000, connectionTimeout: 15000, socketTimeout: 300000});
  let lastUID = Number(env.MAIL_CURSOR_LAST_UID || 0);
  let previousValidity = Number(env.MAIL_CURSOR_UIDVALIDITY || 0);
  let draining = false;
  let again = false;
  client.on('error', error => console.error(JSON.stringify({event: 'imap_error', code: error.code || 'UNKNOWN'})));
  const drain = async () => {
    if (draining) { again = true; return; }
    draining = true;
    try {
      do {
        again = false;
        const lock = await client.getMailboxLock(folder, {readOnly: true});
        try {
          const status = await client.status(folder, {uidNext: true, uidValidity: true});
          const validity = Number(status.uidValidity);
          if (!Number.isSafeInteger(validity) || validity < 1 || !Number.isSafeInteger(status.uidNext)) throw new Error('invalid IMAP status');
          if (previousValidity === 0) {
            lastUID = status.uidNext - 1;
            await publish(validity, lastUID, {}, true);
          }
          else if (validity !== previousValidity) lastUID = 0;
          previousValidity = validity;
          while (lastUID < status.uidNext - 1) {
            const end = Math.min(lastUID + 100, status.uidNext - 1);
            const messages = await client.fetchAll(`${lastUID + 1}:${end}`, {uid: true, headers: true, threadId: true}, {uid: true});
            for (const item of messages.sort((a, b) => a.uid - b.uid)) {
              await publish(validity, item.uid, parseHeaders(item.headers), false, item.threadId);
              lastUID = item.uid;
            }
            // UIDs can have gaps after deletion. A confirmed scan may advance
            // past them; the operator cursor still advances per delivered UID.
            lastUID = end;
          }
        } finally { lock.release(); }
      } while (again);
    } finally { draining = false; }
  };
  try {
    await client.connect();
    await client.mailboxOpen(folder, {readOnly: true});
    client.on('exists', event => {
      if (event.path === folder) void drain().catch(error => { console.error(JSON.stringify({event: 'imap_drain_failed', code: error.code || 'UNKNOWN'})); client.close(); });
    });
    await drain();
    console.log(JSON.stringify({event: 'imap_connected', mailbox, folder}));
    await new Promise(resolve => {
      client.once('close', resolve);
    });
  } finally {
    try { client.close(); } catch { /* connection may already be closed */ }
  }
}

if (process.argv[1]?.endsWith('/mailbox/imap.js')) {
  const listing = createMailListServer({host: required('IMAP_HOST'), port: Number(env.IMAP_PORT || 993),
    tls: env.IMAP_TLS || 'auto', username: required('IMAP_USERNAME'), password: required('IMAP_PASSWORD')});
  listing.listen(8082, '127.0.0.1');
  if (env.IMAP_ARCHIVE_ENABLED === 'true') {
    const archive = createSentArchiveServer({host: required('IMAP_HOST'), port: Number(env.IMAP_PORT || 993),
      tls: env.IMAP_TLS || 'auto', username: required('IMAP_USERNAME'), password: required('IMAP_PASSWORD'),
      folder: env.IMAP_SENT_FOLDER || ''});
    archive.listen(8081, '127.0.0.1');
  }
  for (;;) {
    try { await run(); } catch (error) { console.error(JSON.stringify({event: 'mailbox_retry', code: error.code || 'UNKNOWN'})); }
    await new Promise(resolve => setTimeout(resolve, 5000));
  }
}
