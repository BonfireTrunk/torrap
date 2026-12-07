// SPDX-License-Identifier: AGPL-3.0-or-later
// torrap UI: vanilla JS, no dependencies. All URLs are relative so the UI works under any mount point.
'use strict';

const $ = (id) => document.getElementById(id);
const MAX_ITEMS = 1000;
const state = { items: [], byId: new Map(), sel: null, tab: 'overview', filter: '', paused: false, queue: [], sort: {}, gen: 0, inflight: null };
// Number of path segments in the UI prefix (set by the server), used to find the echo server's mount point.
const DEPTH = Math.max(1, parseInt(document.querySelector('meta[name="torrap-depth"]')?.content, 10) || 1);

// ---------- helpers ----------
function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === 'class') el.className = v;
    else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else el.setAttribute(k, v === true ? '' : v);
  }
  for (const kid of kids.flat()) if (kid != null) el.append(kid);
  return el;
}
const sq = (s) => `'${String(s).replaceAll("'", `'\\''`)}'`;
const fmtBytes = (n) => n < 1024 ? `${n} B` : n < 1048576 ? `${(n / 1024).toFixed(1)} KiB` : `${(n / 1048576).toFixed(1)} MiB`;
const base = () => new URL('../'.repeat(DEPTH), location.href); // mount point of the echo server (above the UI prefix)
const b64bytes = (b64) => Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
const bodyBytes = (r) => r.body_base64 ? b64bytes(r.body_base64) : new TextEncoder().encode(r.body || '');
// Request target exactly as received (raw path + query). r.url is scheme://host + target; slicing avoids
// new URL(), which throws on odd but accepted Host headers and decodes the path.
const full = (r) => {
  const pre = `${r.scheme}://${r.host}`;
  return typeof r.url === 'string' && r.url.startsWith(pre) ? r.url.slice(pre.length) : r.path;
};

function ago(iso) {
  const s = Math.max(0, Math.round((Date.now() - new Date(iso)) / 1000));
  if (s < 5) return 'just now';
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return `${Math.floor(s / 86400)}d ago`;
}

let toastTimer;
function toast(msg) {
  const t = $('toast');
  t.textContent = msg; t.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { t.hidden = true; }, 1800);
}
async function copy(text, what = 'Copied') {
  try { await navigator.clipboard.writeText(text); }
  catch {
    const ta = h('textarea'); ta.style.position = 'fixed'; ta.style.opacity = '0'; ta.value = text;
    document.body.append(ta); ta.select(); document.execCommand('copy'); ta.remove();
  }
  toast(what);
}

// ---------- request derivations ----------
function curlOf(r) {
  const skip = new Set(['content-length', 'host', 'connection', 'accept-encoding']);
  const parts = ['curl'];
  if (r.method === 'HEAD') parts.push('-I'); else if (r.method !== 'GET') parts.push('-X', r.method);
  parts.push(sq(r.url));
  for (const k of Object.keys(r.headers || {}).sort())
    if (!skip.has(k.toLowerCase())) for (const v of r.headers[k]) parts.push('-H', sq(`${k}: ${v}`));
  if (r.body_base64) return `printf %s ${sq(r.body_base64)} | base64 -d | ${parts.join(' ')} --data-binary @-`;
  if (r.body) parts.push('--data-raw', sq(r.body));
  return parts.join(' ');
}
function rawOf(r) {
  const lines = [`${r.method} ${full(r)} ${r.proto}`, `Host: ${r.host}`];
  for (const k of Object.keys(r.headers || {}).sort()) for (const v of r.headers[k]) lines.push(`${k}: ${v}`);
  let out = lines.join('\r\n') + '\r\n\r\n';
  if (r.body) out += r.body; else if (r.body_base64) out += `[binary ${r.body_size} bytes]`;
  return out;
}
function haystack(r) {
  if (r._hay) return r._hay;
  const hv = Object.entries(r.headers || {}).map(([k, v]) => `${k}: ${v.join(', ')}`).join('\n');
  return (r._hay = `${r.method} ${r.path} ${r.url}\n${hv}\n${r.body || ''}`.toLowerCase());
}
const matches = (r) => !state.filter || haystack(r).includes(state.filter);
const mcls = (m) => ['GET', 'POST', 'PUT', 'PATCH', 'DELETE'].includes(m) ? `m-${m}` : 'm-other';

// ---------- list ----------
function rowEl(r, fresh) {
  const li = h('li', { class: 'row' + (fresh ? ' new' : ''), role: 'option', 'data-id': r.id, 'aria-selected': String(r.id === state.sel),
    onclick: () => select(r.id) },
    h('span', { class: `badge ${mcls(r.method)}` }, r.method),
    h('span', { class: 'r-path', title: full(r) }, full(r)),
    h('span', { class: 'r-time', 'data-t': r.time }, ago(r.time)),
    h('span', { class: 'r-meta' }, h('span', {}, r.client_ip), h('span', {}, r.body_size ? fmtBytes(r.body_size) : 'no body'),
      r.tls ? h('span', {}, 'TLS') : null, r.body_truncated ? h('span', {}, 'truncated') : null, r.body_incomplete ? h('span', {}, 'incomplete') : null));
  return li;
}
function renderList() {
  const list = $('list');
  list.replaceChildren(...state.items.filter(matches).map((r) => rowEl(r, false)));
  updateEmpty();
}
function updateEmpty() {
  $('empty').hidden = state.items.length > 0;
  $('count').textContent = state.items.length;
  if (state.items.length === 0) {
    const cmd = `curl -X POST ${base().href}hello -d '{"hi":1}' -H 'content-type: application/json'`;
    $('emptyCmd').textContent = cmd;
  }
}
function add(r, fresh = true) {
  if (state.byId.has(r.id)) return;
  state.items.unshift(r); state.byId.set(r.id, r);
  const list = $('list');
  if (state.items.length > MAX_ITEMS) {
    const old = state.items.pop(); state.byId.delete(old.id);
    list.querySelector(`[data-id="${CSS.escape(old.id)}"]`)?.remove();
    if (state.sel === old.id) { state.sel = null; renderDetail(); }
  }
  if (matches(r)) list.prepend(rowEl(r, fresh));
  while (list.children.length > MAX_ITEMS) list.lastChild.remove();
  updateEmpty();
  if (!state.sel) select(r.id, false);
}
function setItems(arr) {
  arr = arr.slice(0, MAX_ITEMS);
  state.items = arr; state.byId = new Map(arr.map((r) => [r.id, r]));
  if (state.sel && !state.byId.has(state.sel)) state.sel = null;
  if (!state.sel && arr.length) state.sel = arr[0].id;
  renderList(); renderDetail();
}

// ---------- detail ----------
function select(id, scroll = true) {
  state.sel = id;
  for (const li of $('list').children) {
    const on = li.dataset.id === id;
    li.setAttribute('aria-selected', String(on));
    if (on && scroll) li.scrollIntoView({ block: 'nearest' });
  }
  renderDetail();
}
const cur = () => state.byId.get(state.sel);

function table(rows, cols, key) {
  const st = state.sort[key] || { col: -1, dir: 1 };
  const data = rows.slice();
  if (st.col >= 0) data.sort((a, b) => String(a[st.col]).localeCompare(String(b[st.col])) * st.dir);
  const ths = cols.map((c, i) => h('th', { scope: 'col', tabindex: 0, role: 'button', 'aria-label': `Sort by ${c}`,
    onclick: () => { state.sort[key] = { col: i, dir: st.col === i ? -st.dir : 1 }; renderPanel(); },
    onkeydown: (e) => { if (e.key === 'Enter') e.target.click(); } },
    c + (st.col === i ? (st.dir > 0 ? ' \u25B2' : ' \u25BC') : '')));
  return h('table', {}, h('thead', {}, h('tr', {}, ths)),
    h('tbody', {}, data.map((r) => h('tr', {}, r.map((c) => h('td', {}, c))))));
}

function highlightJSON(text) {
  const frag = document.createDocumentFragment();
  const re = /("(?:\\.|[^"\\])*")(\s*:)?|\b(true|false)\b|\bnull\b|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/g;
  let last = 0, m;
  const span = (c, t) => h('span', { class: c }, t);
  while ((m = re.exec(text))) {
    if (m.index > last) frag.append(text.slice(last, m.index));
    if (m[1]) { frag.append(span(m[2] ? 't-k' : 't-s', m[1])); if (m[2]) frag.append(m[2]); }
    else if (m[3]) frag.append(span('t-b', m[0]));
    else if (m[0] === 'null') frag.append(span('t-z', m[0]));
    else frag.append(span('t-n', m[0]));
    last = re.lastIndex;
  }
  frag.append(text.slice(last));
  return frag;
}
function hexdump(bytes) {
  const out = [];
  for (let i = 0; i < Math.min(bytes.length, 512); i += 16) {
    const chunk = bytes.slice(i, i + 16);
    const hex = [...chunk].map((b) => b.toString(16).padStart(2, '0')).join(' ').padEnd(47);
    const asc = [...chunk].map((b) => (b >= 32 && b < 127 ? String.fromCharCode(b) : '.')).join('');
    out.push(`${i.toString(16).padStart(8, '0')}  ${hex}  ${asc}`);
  }
  return out.join('\n');
}

function bodyPanel(r) {
  const els = [];
  if (r.body_truncated) els.push(h('div', { class: 'note' }, `Body truncated at ${fmtBytes(r.body_size)}.`));
  if (r.body_incomplete) els.push(h('div', { class: 'note' }, `Body incomplete: reading it failed after ${fmtBytes(r.body_size)} (client disconnect or read timeout).`));
  const notes = els.length;
  if (r.form) {
    const f = r.form;
    const rows = Object.entries(f.fields || {}).flatMap(([k, vs]) => vs.map((v) => [k, v]));
    if (rows.length) els.push(h('div', { class: 'sub' }, 'Form fields'), table(rows, ['Field', 'Value'], 'form'));
    if (f.files?.length) els.push(h('div', { class: 'sub' }, 'Files'),
      table(f.files.map((x) => [x.field, x.filename, fmtBytes(x.size), x.content_type || '']), ['Field', 'Filename', 'Size', 'Type'], 'files'));
  }
  if (r.json !== undefined && r.json !== null) {
    els.push(h('div', { class: 'sub' }, 'JSON'), h('pre', { class: 'body' }, highlightJSON(JSON.stringify(r.json, null, 2))));
  } else if (r.body) {
    els.push(h('div', { class: 'sub' }, 'Text'), h('pre', { class: 'body' }, r.body));
  } else if (r.body_base64) {
    const bytes = b64bytes(r.body_base64);
    els.push(h('div', { class: 'sub' }, `Binary, ${fmtBytes(bytes.length)} (first 512 bytes)`), h('pre', { class: 'body' }, hexdump(bytes)),
      h('button', { class: 'btn', onclick: () => {
        const a = h('a', { href: URL.createObjectURL(new Blob([bytes])), download: `torrap-${r.id}.bin` });
        a.click(); setTimeout(() => URL.revokeObjectURL(a.href), 1000);
      } }, 'Download'), ' ', h('button', { class: 'btn', onclick: () => copy(r.body_base64, 'Base64 copied') }, 'Copy base64'));
  }
  if (els.length === notes) els.push(h('p', { class: 'r-time' }, 'No body.'));
  return els;
}

function renderPanel() {
  const r = cur(), p = $('panel');
  if (!r) return;
  let kids;
  switch (state.tab) {
    case 'headers': {
      const rows = Object.entries(r.headers || {}).flatMap(([k, vs]) => vs.map((v) => [k, v]));
      kids = [h('div', { class: 'tbar' }, h('button', { class: 'btn', onclick: () => copy(rows.map(([k, v]) => `${k}: ${v}`).join('\n'), 'Headers copied') }, 'Copy headers')),
        table(rows, ['Name', 'Value'], 'headers')];
      break;
    }
    case 'query': {
      const rows = Object.entries(r.query || {}).flatMap(([k, vs]) => vs.map((v) => [k, v]));
      kids = rows.length ? [table(rows, ['Key', 'Value'], 'query')] : [h('p', { class: 'r-time' }, 'No query parameters.')];
      break;
    }
    case 'body': kids = bodyPanel(r); break;
    case 'raw': kids = [h('div', { class: 'tbar' }, h('button', { class: 'btn', onclick: () => copy(rawOf(r), 'Raw copied') }, 'Copy raw')),
      h('pre', { class: 'body' }, rawOf(r))]; break;
    default: {
      const dl = h('dl', { class: 'kv' });
      const add = (k, v) => { if (v !== '' && v != null) dl.append(h('dt', {}, k), h('dd', {}, String(v))); };
      add('Method', r.method); add('URL', r.url); add('Client IP', r.client_ip);
      add('Forwarded for', r.forwarded_for); add('Remote addr', r.remote_addr);
      add('Time', `${new Date(r.time).toLocaleString()} (${ago(r.time)})`);
      add('Protocol', r.proto); add('Host', r.host);
      add('Body size', `${fmtBytes(r.body_size)}${r.body_truncated ? ' (truncated)' : ''}${r.body_incomplete ? ' (incomplete)' : ''}`);
      add('Content-Length', r.content_length); add('ID', r.id);
      if (r.tls) { add('TLS version', r.tls.version); add('TLS cipher', r.tls.cipher_suite); add('TLS server name', r.tls.server_name); add('ALPN', r.tls.negotiated_protocol); }
      else add('TLS', 'no');
      kids = [dl];
    }
  }
  p.replaceChildren(...kids);
}
function renderDetail() {
  const r = cur();
  $('noSel').hidden = !!r; $('sel').hidden = !r;
  if (!r) return;
  const m = $('dMethod'); m.textContent = r.method; m.className = `badge ${mcls(r.method)}`;
  $('dPath').textContent = full(r);
  for (const b of $('tabs').children) b.setAttribute('aria-selected', String(b.dataset.tab === state.tab));
  renderPanel();
}
function setTab(t) { state.tab = t; renderDetail(); }

async function replay() {
  const r = cur(); if (!r) return;
  const skip = new Set(['host', 'content-length', 'connection', 'cookie']);
  const headers = new Headers();
  for (const [k, vs] of Object.entries(r.headers || {})) if (!skip.has(k.toLowerCase())) for (const v of vs) { try { headers.append(k, v); } catch { /* forbidden header */ } }
  const init = { method: r.method, headers, credentials: 'omit' };
  if (!['GET', 'HEAD'].includes(r.method) && (r.body || r.body_base64)) init.body = r.body_base64 ? bodyBytes(r) : r.body;
  // A leading '.' keeps the target a path under the mount point even for captured paths like '//host/...'
  // or '/http://...'; targets that are not paths (e.g. OPTIONS '*') replay against the mount point itself.
  const f = full(r);
  const target = new URL(f.startsWith('/') ? '.' + f : './', base());
  if (target.origin !== location.origin) { toast('Replay refused: target is not this server'); return; }
  // The server routes on the decoded path, and URL parsing resolves '..' segments, so a captured
  // '/x/../_torrap/api/requests' or '/%5Ftorrap/api/requests' would otherwise leave the mount point or
  // reach the UI API. The check runs on the decoded path, and dot segments left after decoding are refused.
  const dec = (p) => { try { return decodeURIComponent(p); } catch { return null; } };
  const path = dec(target.pathname), mount = dec(base().pathname), ui = dec(new URL('./', location.href).pathname);
  if (path == null || !path.startsWith(mount) || path.startsWith(ui) || path.split('/').some((s) => s === '.' || s === '..')) {
    toast('Replay refused: path leaves the echo server'); return;
  }
  init.redirect = 'manual'; // a redirect would lead to a target this check never saw
  try {
    const res = await fetch(target, init);
    if (res.type === 'opaqueredirect') { toast('Replayed: stopped at a redirect'); return; }
    toast(`Replayed: ${res.status} ${res.statusText}`);
  } catch (e) { toast(`Replay failed: ${e.message}`); }
}

// ---------- live connection ----------
let es, backoff = 1000, retryTimer, cdTimer;
function setConn(cls, text) { $('dot').className = `dot ${cls}`; $('connText').textContent = text; }
function incoming(r) {
  state.inflight?.push(r);
  if (state.paused) { state.queue.push(r); $('pause').textContent = `Resume (${state.queue.length})`; }
  else add(r);
}
// load replaces the list with a server snapshot. Events that arrive over SSE while the snapshot is in
// flight are kept, and a snapshot that straddles a "clear" is discarded.
async function load() {
  const gen = state.gen, seen = (state.inflight = []);
  let arr;
  try {
    const res = await fetch('api/requests', { cache: 'no-store' });
    if (!res.ok) throw new Error(res.statusText);
    arr = (await res.json()) || [];
  } finally { if (state.inflight === seen) state.inflight = null; }
  if (gen !== state.gen) return;
  const ids = new Set(arr.map((r) => r.id));
  state.queue = state.queue.filter((r) => !ids.has(r.id));
  const missed = state.paused ? [] : seen.filter((r) => !ids.has(r.id)).reverse();
  setItems([...missed, ...arr]);
  if (state.paused) $('pause').textContent = state.queue.length ? `Resume (${state.queue.length})` : 'Resume';
}
function cleared() { state.gen++; state.queue = []; setItems([]); if (state.paused) $('pause').textContent = 'Resume'; }
function connect() {
  clearTimeout(retryTimer); clearInterval(cdTimer);
  es?.close();
  es = new EventSource('api/stream');
  es.onopen = () => { backoff = 1000; setConn('on', 'live'); load().catch(() => {}); };
  es.addEventListener('request', (e) => { try { incoming(JSON.parse(e.data)); } catch { /* ignore */ } });
  es.addEventListener('clear', cleared);
  es.onerror = () => {
    es.close();
    let left = Math.round(backoff / 1000);
    setConn('off', `disconnected, retry in ${left}s`);
    cdTimer = setInterval(() => { left = Math.max(0, left - 1); setConn('off', `disconnected, retry in ${left}s`); }, 1000);
    retryTimer = setTimeout(connect, backoff);
    backoff = Math.min(backoff * 2, 15000);
  };
}
function setPaused(p) {
  state.paused = p;
  $('pause').setAttribute('aria-pressed', String(p));
  if (!p) { const q = state.queue; state.queue = []; q.forEach((r) => add(r)); }
  $('pause').textContent = p ? 'Resume' : 'Pause';
  setConn(es && es.readyState === 1 ? (p ? '' : 'on') : 'off', p ? 'paused' : (es && es.readyState === 1 ? 'live' : 'connecting'));
}

// ---------- theme ----------
function applyTheme(t) { if (t) document.documentElement.dataset.theme = t; else delete document.documentElement.dataset.theme; }
function toggleTheme() {
  const dark = document.documentElement.dataset.theme
    ? document.documentElement.dataset.theme === 'dark' : !matchMedia('(prefers-color-scheme: light)').matches;
  const next = dark ? 'light' : 'dark';
  try { localStorage.setItem('torrap-theme', next); } catch { /* storage unavailable */ }
  applyTheme(next);
}
try { applyTheme(localStorage.getItem('torrap-theme')); } catch { /* storage unavailable */ }

// ---------- wiring ----------
$('filter').addEventListener('input', (e) => { state.filter = e.target.value.trim().toLowerCase(); renderList(); });
$('pause').addEventListener('click', () => setPaused(!state.paused));
$('clear').addEventListener('click', async () => {
  try {
    const res = await fetch('api/requests', { method: 'DELETE' });
    if (!res.ok) throw new Error(`${res.status} ${res.statusText}`);
    cleared();
  } catch (e) { toast(`Clear failed: ${e.message}`); }
});
$('theme').addEventListener('click', toggleTheme);
$('help').addEventListener('click', () => $('helpDlg').showModal());
$('aCurl').addEventListener('click', () => cur() && copy(curlOf(cur()), 'curl copied'));
$('aJson').addEventListener('click', () => cur() && copy(JSON.stringify(cur(), (k, v) => (k === '_hay' ? undefined : v), 2), 'JSON copied'));
$('aReplay').addEventListener('click', replay);
$('emptyCopy').addEventListener('click', () => copy($('emptyCmd').textContent, 'Command copied'));
$('tabs').addEventListener('click', (e) => { const t = e.target.closest('[data-tab]'); if (t) setTab(t.dataset.tab); });

function move(d) {
  const rows = [...$('list').children]; if (!rows.length) return;
  const i = rows.findIndex((li) => li.dataset.id === state.sel);
  select(rows[Math.min(rows.length - 1, Math.max(0, i + d))].dataset.id);
}
document.addEventListener('keydown', (e) => {
  if (e.ctrlKey || e.metaKey || e.altKey) return;
  const typing = /^(INPUT|TEXTAREA|SELECT)$/.test(e.target.tagName);
  if (e.key === 'Escape') {
    if (typing || state.filter) { $('filter').value = ''; state.filter = ''; $('filter').blur(); renderList(); }
    return;
  }
  if (typing || $('helpDlg').open) return;
  const tabs = ['overview', 'headers', 'query', 'body', 'raw'];
  if (e.key === 'j' || e.key === 'ArrowDown') { e.preventDefault(); move(1); }
  else if (e.key === 'k' || e.key === 'ArrowUp') { e.preventDefault(); move(-1); }
  else if (e.key === '/') { e.preventDefault(); $('filter').focus(); }
  else if (e.key === 'c' && cur()) copy(curlOf(cur()), 'curl copied');
  else if (e.key === 'p') setPaused(!state.paused);
  else if (e.key === '?') $('helpDlg').showModal();
  else if (/^[1-5]$/.test(e.key)) setTab(tabs[+e.key - 1]);
});

setInterval(() => { for (const el of document.querySelectorAll('.r-time[data-t]')) el.textContent = ago(el.dataset.t); }, 1000);

updateEmpty();
load().catch(() => {}).finally(connect);
